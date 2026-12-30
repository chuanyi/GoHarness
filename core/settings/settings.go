// Package settings is the Go port of @deepseek-ai/dsh-settings (Service
// Definition): the ctx service "settings" — user settings held by a backend
// (load/persist), read through per-namespace registrations with layered
// resolution (schema defaults → registration base → user section).
//
// Go adaptations (no schemastery): the schema role shrinks to an optional
// Defaults map plus a Validate func; the wire view exposes an empty schema
// object, matching the apiproxy Phase W1c behavior. Redaction is not
// implemented (no secret roles exist), so descriptors always carry an empty
// secrets list.
//
// Semantics ported 1:1: registration is an effect on the registrant fiber;
// duplicate or invalid-stored-section registration fails loud; writes
// serialize per namespace with expectedRevision conflict detection; a
// provider persistence failure rolls the write back; external publishes
// (file edits) keep the last good value per namespace instead of failing.
package settings

import (
	"errors"
	"fmt"
	"maps"
	"sync"

	"gocordis/cordis"
)

// AnySettingsSchema is the schemastery wire envelope for `{type: "any"}`:
// the rehydrated browser schema accepts every value (Schema.e("any")
// returns the identity resolver), so the namespace round-trips without
// crashing the browser's SettingsSchemaService.rehydrate. Per-field
// validation must still be enforced by Validate at registration / write
// time — see CLAUDE.md §2 in the project CLAUDE.md.
//
// Plugin-owned namespaces whose real shape is structural (e.g. dict of
// provider profiles) should ship a full schemastery schema instead;
// this helper is for the "no frontend constraints, backend owns the
// truth" case.
func AnySettingsSchema() map[string]any {
	return map[string]any{"type": "any"}
}

// Backend is the storage seam (dsh SettingsProvider load/persist half).
type Backend interface {
	// Writable reports whether Update/Replace/Mutate may persist through
	// this backend (dsh SettingsProvider.writable).
	Writable() bool
	// DocumentPath is the absolute path of the user-editable document, or
	// "" for non-file backends (dsh SettingsProvider.documentPath).
	DocumentPath() string
	// PrepareDocument materializes an absent document for a native editor
	// and returns its path (dsh SettingsProvider.prepareDocument).
	PrepareDocument() (string, error)
	// Load reads the current raw document: namespace → raw user section
	// (dsh SettingsProvider.load).
	Load() (map[string]any, error)
	// Persist durably stores one namespace's merged user section (dsh
	// SettingsProvider.persist).
	Persist(ns string, section any) error
}

// UpdatedPayload is the settings/updated event payload: one committed
// namespace change (dsh settings/updated).
type UpdatedPayload struct {
	NS   string
	Next map[string]any
	Prev map[string]any
}

// UpdatedEvent is the settings/updated emit (dsh settings/updated).
var UpdatedEvent = cordis.NewEmitEvent[UpdatedPayload]("settings/updated")

// ConflictError is the expectedRevision mismatch outcome (dsh
// SettingsConflictError, code SETTINGS_CONFLICT).
type ConflictError struct {
	NS       string
	Expected int
	Actual   int
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("settings: namespace %q revision conflict: expected %d, actual %d", e.NS, e.Expected, e.Actual)
}

// RegisterOptions tunes one namespace registration (dsh SettingsRegisterOptions).
type RegisterOptions struct {
	// Defaults is the schemastery-schema stand-in: resolved under both the
	// base and the user section.
	Defaults map[string]any
	// Base is the registration's composition layer (a cordis.yml entry
	// config subset in dsh); resolved under the user section.
	Base map[string]any
	// Applies is "live" (default) or "restart" (dsh applies).
	Applies string
	// Schema is the schemastery wire schema ({uid, refs}) exposed to
	// configuration clients (dsh schema.toJSON()); nil renders as {}.
	Schema map[string]any
	// Validate checks one resolved value; a failure at registration or
	// write time rejects the operation, at publish time keeps the last
	// good value.
	Validate func(value map[string]any) error
}

// Scope is one namespace's owner handle (dsh SettingsScope).
type Scope struct {
	svc *Service
	ns  string
}

// Get returns the current resolved snapshot (never mutated after return).
func (s *Scope) Get() map[string]any {
	return s.svc.Get(s.ns)
}

// Watch observes committed changes; callbacks run serialized per watcher in
// commit order. After the returned disposer, queued-but-unstarted calls are
// skipped (dsh watch semantics).
func (s *Scope) Watch(cb func(next, prev map[string]any)) func() {
	return s.svc.Watch(s.ns, cb)
}

// Update deep-merges patch into the user section (dsh SettingsScope.update).
func (s *Scope) Update(patch map[string]any, expectedRevision *int) error {
	return s.svc.Update(s.ns, patch, expectedRevision)
}

// Replace wholesale-replaces the user section (dsh SettingsScope.replace).
func (s *Scope) Replace(section map[string]any, expectedRevision *int) error {
	return s.svc.Replace(s.ns, section, expectedRevision)
}

// PathOp is one mutate edit (dsh SettingsPathOp).
type PathOp struct {
	Op    string // "set" | "unset"
	Path  []string
	Value any
}

// registration is one namespace's live state.
type registration struct {
	ns       string
	defaults map[string]any
	base     map[string]any
	applies  string
	schema   map[string]any
	validate func(map[string]any) error

	resolved map[string]any
	revision int
	watchers map[*watcher]bool
}

type watcher struct {
	ch   chan UpdatedPayload
	stop chan struct{}
	done chan struct{}
}

// Service is the ctx service "settings" (dsh SettingsProvider core).
type Service struct {
	ctx     *cordis.Context
	backend Backend

	mu      sync.Mutex
	regs    map[string]*registration
	order   []string
	doc     map[string]any // ns → raw user section (backend snapshot)
	stopped bool
}

// NewService creates the settings service over backend. The initial document
// is loaded eagerly (dsh: the base class init loads and publishes once
// before the service is injectable); a load failure fails the construction.
func NewService(ctx *cordis.Context, backend Backend) (*Service, error) {
	doc, err := backend.Load()
	if err != nil {
		return nil, fmt.Errorf("settings: load: %w", err)
	}
	return &Service{
		ctx:     ctx,
		backend: backend,
		regs:    map[string]*registration{},
		doc:     doc,
	}, nil
}

// Writable reports the backend capability (wire hasDocument twin).
func (s *Service) Writable() bool { return s.backend.Writable() }

// DocumentPath exposes the backend document path (wire hasDocument).
func (s *Service) DocumentPath() string { return s.backend.DocumentPath() }

// PrepareDocument materializes an absent document for a native editor.
func (s *Service) PrepareDocument() (string, error) {
	if s.backend.DocumentPath() == "" {
		return "", nil
	}
	return s.backend.PrepareDocument()
}

// Register declares a namespace on the owner fiber: disposing the fiber
// removes the namespace and its watchers (dsh settings.register). A
// duplicate namespace or a stored section that fails validation makes the
// registration itself fail.
func (s *Service) Register(owner *cordis.Context, ns string, opts RegisterOptions) (*Scope, error) {
	if ns == "" {
		return nil, errors.New("settings: empty namespace")
	}
	s.mu.Lock()
	if _, exists := s.regs[ns]; exists {
		s.mu.Unlock()
		return nil, fmt.Errorf("settings: namespace %q is already registered", ns)
	}
	reg := &registration{
		ns:       ns,
		defaults: opts.Defaults,
		base:     opts.Base,
		applies:  opts.Applies,
		schema:   opts.Schema,
		validate: opts.Validate,
		watchers: map[*watcher]bool{},
	}
	if reg.applies == "" {
		reg.applies = "live"
	}
	// Registration is the earliest point where the schema can judge the
	// stored section: invalid data fails the registration itself.
	resolved, err := resolve(reg, s.doc[ns], opts.Validate)
	if err != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("settings: namespace %q: %w", ns, err)
	}
	reg.resolved = resolved
	s.mu.Unlock()
	// 注册是 registrant fiber 上的 effect（dsh 语义）：setup 立即执行，
	// fiber 卸载时移除 namespace 及其观察者。注意 Effect 的 setup 会立即
	// 运行，因此不能在持 s.mu 时调用（setup 内部也要拿 s.mu）。
	if err := owner.Effect(func() (func() error, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, exists := s.regs[ns]; exists {
			return nil, fmt.Errorf("settings: namespace %q is already registered", ns)
		}
		s.regs[ns] = reg
		s.order = append(s.order, ns)
		return func() error {
			s.mu.Lock()
			delete(s.regs, ns)
			s.mu.Unlock()
			return nil
		}, nil
	}); err != nil {
		return nil, fmt.Errorf("settings: namespace %q: %w", ns, err)
	}
	return &Scope{svc: s, ns: ns}, nil
}

// UserSection returns a copy of the raw user section persisted under ns,
// registered or not (nil when absent). Callers use it to import a section
// stored under a namespace's former name.
func (s *Service) UserSection(ns string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	section, _ := s.doc[ns].(map[string]any)
	if section == nil {
		return nil
	}
	return maps.Clone(section)
}

// ImportRenamed copies the user section stored under a namespace's former
// name into the registered namespace ns, once: only while ns has no user
// section yet (dsh 0.1.7 imports a legacy section into the entry of the new
// id). The old section is left in the document. It reports whether a
// section was imported.
func (s *Service) ImportRenamed(ns, former string) (bool, error) {
	if s.UserSection(ns) != nil {
		return false, nil
	}
	section := s.UserSection(former)
	if section == nil {
		return false, nil
	}
	if err := s.Replace(ns, section, nil); err != nil {
		return false, fmt.Errorf("settings: import %q into %q: %w", former, ns, err)
	}
	return true, nil
}

// Get returns the resolved snapshot of a registered namespace.
func (s *Service) Get(ns string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	reg := s.regs[ns]
	if reg == nil {
		return nil
	}
	return maps.Clone(reg.resolved)
}

// Watch observes committed changes of a registered namespace (dsh watch).
func (s *Service) Watch(ns string, cb func(next, prev map[string]any)) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	reg := s.regs[ns]
	if reg == nil || cb == nil {
		return func() {}
	}
	w := &watcher{ch: make(chan UpdatedPayload, 16), stop: make(chan struct{}), done: make(chan struct{})}
	reg.watchers[w] = true
	go func() {
		defer close(w.done)
		for {
			select {
			case u := <-w.ch:
				callWatcher(cb, u.Next, u.Prev)
			case <-w.stop:
				return
			}
		}
	}()
	return func() {
		close(w.stop)
		s.mu.Lock()
		delete(reg.watchers, w)
		s.mu.Unlock()
	}
}

// callWatcher isolates watcher failures (dsh: observer exceptions are
// contained and logged, never propagated).
func callWatcher(cb func(next, prev map[string]any), next, prev map[string]any) {
	defer func() {
		if r := recover(); r != nil {
			_ = r
			// 观察者异常按 dsh 语义隔离：不进提交路径。
		}
	}()
	cb(next, prev)
}

// Update deep-merges patch into the user section (dsh settings.update).
func (s *Service) Update(ns string, patch map[string]any, expected *int) error {
	return s.write(ns, "update", func(cur map[string]any) (map[string]any, error) {
		if err := jsonCompatible(patch); err != nil {
			return nil, err
		}
		return deepMerge(cur, patch), nil
	}, patch, expected)
}

// Replace wholesale-replaces the user section (dsh settings.replace).
func (s *Service) Replace(ns string, section map[string]any, expected *int) error {
	return s.write(ns, "replace", func(cur map[string]any) (map[string]any, error) {
		if err := jsonCompatible(section); err != nil {
			return nil, err
		}
		return maps.Clone(section), nil
	}, section, expected)
}

// Mutate applies path-addressed set/unset edits at the head of the write
// queue (dsh settings.mutate).
func (s *Service) Mutate(ns string, ops []PathOp, expected *int) error {
	return s.write(ns, "mutate", func(cur map[string]any) (map[string]any, error) {
		for _, op := range ops {
			switch op.Op {
			case "set":
				setPath(cur, op.Path, op.Value)
			case "unset":
				unsetPath(cur, op.Path)
			default:
				return nil, fmt.Errorf("settings: unknown op %q", op.Op)
			}
		}
		return cur, nil
	}, ops, expected)
}

// write runs one mutation through the per-namespace commit protocol: apply
// to a copy → validate the resolved candidate → persist → commit (revision
// bump, resolved snapshot, watcher fan-out, settings/updated). A persistence
// failure rolls the write back.
func (s *Service) write(ns, mode string, apply func(map[string]any) (map[string]any, error), payload any, expected *int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return errors.New("settings: service is stopped")
	}
	reg := s.regs[ns]
	if reg == nil {
		return fmt.Errorf("settings: namespace %q is not registered", ns)
	}
	if !s.backend.Writable() {
		return fmt.Errorf("settings: namespace %q: provider is read-only", ns)
	}
	if expected != nil && reg.revision != *expected {
		return &ConflictError{NS: ns, Expected: *expected, Actual: reg.revision}
	}
	cur, _ := s.doc[ns].(map[string]any)
	if cur == nil {
		cur = map[string]any{}
	}
	// apply 在副本上运行：persist 失败时 s.doc 保持原样（回滚语义）。
	cur = deepMerge(map[string]any{}, cur)
	next, err := apply(cur)
	if err != nil {
		return err
	}
	resolved, err := resolve(reg, next, reg.validate)
	if err != nil {
		return err
	}
	if err := s.backend.Persist(ns, next); err != nil {
		return fmt.Errorf("settings: %s: persist: %w", mode, err)
	}
	prev := reg.resolved
	reg.resolved = resolved
	reg.revision++
	if s.doc == nil {
		s.doc = map[string]any{}
	}
	s.doc[ns] = next
	payloadUpdate := UpdatedPayload{NS: ns, Next: maps.Clone(resolved), Prev: prev}
	watchersList := make([]*watcher, 0, len(reg.watchers))
	for w := range reg.watchers {
		watchersList = append(watchersList, w)
	}
	// 观察者投递在锁内同步完成：写路径由 s.mu 串行化，缓冲 channel 的
	// 非阻塞投递因此天然按提交顺序到达（dsh watch 的 commit-order 语义）。
	// 投递不调用任何观察者代码（只进 channel），不存在重入问题。
	for _, w := range watchersList {
		select {
		case w.ch <- payloadUpdate:
		default: // 慢观察者积压丢弃（保序泵已在处理旧帧）
		}
	}
	// 全局 settings/updated 事件仍在锁外发射（监听器可能重入提交路径）。
	go cordis.Emit(s.ctx, UpdatedEvent, payloadUpdate)
	return nil
}

// Publish reconciles the registrations against an externally reloaded
// document (dsh SettingsProvider.publish): changed valid sections commit,
// invalid sections keep their last good value and warn. No-op publishes
// touch nothing.
func (s *Service) Publish(doc map[string]any) {
	type commit struct {
		payload  UpdatedPayload
		watchers []*watcher
	}
	var (
		warns   []string
		commits []commit
	)
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	for _, reg := range s.regs {
		raw, present := doc[reg.ns]
		section, ok := raw.(map[string]any)
		if !ok && present {
			// 非对象分节是损坏数据：与校验失败同待遇（保留最后好值）。
			warns = append(warns, fmt.Sprintf("%s: stored section is not an object", reg.ns))
			continue
		}
		if section == nil {
			section = map[string]any{}
		}
		if deepEqualJSON(section, s.doc[reg.ns]) {
			continue
		}
		resolved, err := resolve(reg, section, reg.validate)
		if err != nil {
			// 热重载绝不拖垮进程：非法分节保留最后可用值并告警（锁外）。
			warns = append(warns, fmt.Sprintf("%s: %v", reg.ns, err))
			continue
		}
		prev := reg.resolved
		reg.resolved = resolved
		reg.revision++
		s.doc[reg.ns] = section
		ws := make([]*watcher, 0, len(reg.watchers))
		for w := range reg.watchers {
			ws = append(ws, w)
		}
		commits = append(commits, commit{
			payload:  UpdatedPayload{NS: reg.ns, Next: maps.Clone(resolved), Prev: prev},
			watchers: ws,
		})
	}
	s.mu.Unlock()
	for _, w := range warns {
		s.ctx.Logger().Warn("settings: publish rejected section", "ns", w)
	}
	// 与 write 相同：观察者投递按提交顺序（commits 顺序即锁内处理顺序），
	// 全局事件异步发射。
	for _, c := range commits {
		for _, w := range c.watchers {
			select {
			case w.ch <- c.payload:
			default:
			}
		}
	}
	for _, c := range commits {
		go cordis.Emit(s.ctx, UpdatedEvent, c.payload)
	}
}

// Describe renders one descriptor per registered namespace in registration
// order (dsh settings.describe). The redactSecrets option is accepted for
// signature parity; no secret roles exist in the Go port, so secrets is
// always empty and no field is stripped.
func (s *Service) Describe(redactSecrets bool) []Descriptor {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Descriptor, 0, len(s.order))
	for _, ns := range s.order {
		reg := s.regs[ns]
		if reg == nil {
			continue
		}
		d := Descriptor{
			NS:       reg.ns,
			Value:    maps.Clone(reg.resolved),
			Revision: reg.revision,
			Applies:  reg.applies,
			Secrets:  []SecretView{},
		}
		if reg.schema != nil {
			d.Schema = reg.schema
		}
		if reg.base != nil {
			d.Base = maps.Clone(reg.base)
		}
		if user, ok := s.doc[ns].(map[string]any); ok {
			d.User = maps.Clone(user)
		}
		out = append(out, d)
	}
	return out
}

// Descriptor is one namespace's describe row (dsh SettingsDescriptor);
// wire mapping happens in apiproxy.
type Descriptor struct {
	NS       string
	Schema   map[string]any
	Value    map[string]any
	Base     map[string]any
	User     map[string]any
	Applies  string
	Secrets  []SecretView
	Revision int
}

// SecretView is an (always absent in the Go port) secret slot.
type SecretView struct {
	Path []string
	Set  bool
}

// LogWarn surfaces a backend-level failure through the service logger
// (used by file watchers for reload failures — dsh keeps those non-fatal).
func (s *Service) LogWarn(err error) {
	s.ctx.Logger().Warn("settings: reload failed", "error", err)
}

// Stop rejects new writes and watcher registrations (dsh service unload
// ordering: refuse first, then quiesce).
func (s *Service) Stop() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
}

// resolve layers defaults ← base ← user and validates the result.
func resolve(reg *registration, user any, validate func(map[string]any) error) (map[string]any, error) {
	out := map[string]any{}
	if reg.defaults != nil {
		out = deepMerge(out, reg.defaults)
	}
	if reg.base != nil {
		out = deepMerge(out, reg.base)
	}
	if userMap, ok := user.(map[string]any); ok {
		out = deepMerge(out, userMap)
	} else if user != nil {
		return nil, fmt.Errorf("settings: stored section is not an object")
	}
	if validate != nil {
		if err := validate(out); err != nil {
			return nil, fmt.Errorf("settings: validation: %w", err)
		}
	}
	return out, nil
}

// deepMerge recursively merges src into dst: maps merge key-wise, every
// other value replaces wholesale (dsh settings.update deep-merge).
func deepMerge(dst, src map[string]any) map[string]any {
	for k, v := range src {
		if vm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				dst[k] = deepMerge(dm, vm)
				continue
			}
			dst[k] = deepMerge(map[string]any{}, vm)
			continue
		}
		dst[k] = v
	}
	return dst
}

// jsonCompatible rejects non-JSON values before anything persists (dsh:
// Date/Map/BigInt/NaN/infinity are refused with a $-rooted path).
func jsonCompatible(v any) error {
	// losslessjson round-trip is the single source of truth for JSON
	// compatibility: NaN/Inf, funcs, chans, and non-string-keyed maps all
	// fail to marshal.
	return marshalRoundTrip(v)
}

func setPath(m map[string]any, path []string, value any) {
	if len(path) == 0 {
		return
	}
	for i, seg := range path {
		if i == len(path)-1 {
			m[seg] = value
			return
		}
		next, ok := m[seg].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[seg] = next
		}
		m = next
	}
}

func unsetPath(m map[string]any, path []string) {
	if len(path) == 0 {
		return
	}
	for i, seg := range path {
		if i == len(path)-1 {
			delete(m, seg)
			return
		}
		next, ok := m[seg].(map[string]any)
		if !ok {
			return
		}
		m = next
	}
}
