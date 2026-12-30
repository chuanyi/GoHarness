// Package loader turns configuration entries into a mounted plugin tree.
//
// Go cannot load arbitrary code at runtime the way the JS loader imports
// modules, so plugin names referenced from cordis.yml resolve through a
// compile-time registry instead: plugin packages call Register from init().
// Everything else follows the upstream design (docs/01-loader-design.md):
// entries form a tree, an id-based diff reconciles configuration changes
// (config changes restart the fiber in place; name changes swap
// transactionally — dsh hardening patch #8), unknown names are logged and
// skipped, and runtime state writes back into the config file (self-dispose
// → disabled, Fiber.Update → config) via atomic writes.
//
// M4 scope: registry, entry model, Load/LoadFile, Reconcile, YAML parsing
// (both group shapes), include + patches, and the write-back loop. File
// watching and the supervisor arrive in M5.
package loader

import (
	"cmp"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"time"

	"gocordis/cordis"
)

// Registry maps plugin names (cordis.yml `name` values) to plugins.
type Registry struct {
	mu      sync.RWMutex
	plugins map[string]*cordis.Plugin
}

// NewRegistry creates an empty registry.
func NewRegistry() *Registry {
	return &Registry{plugins: map[string]*cordis.Plugin{}}
}

// Default is the process-wide registry used by Register/Resolve.
var Default = NewRegistry()

// Register records a plugin under name; the plugin package standard usage is
// a call from init(). If the plugin has no display name, the registry key
// becomes its name. A duplicate registration overwrites the previous one
// with a warning (the analogue of re-importing a module in JS).
func Register(name string, p *cordis.Plugin) { Default.Register(name, p) }

// Resolve looks a plugin name up in the default registry.
func Resolve(name string) (*cordis.Plugin, bool) { return Default.Resolve(name) }

// Register is the method form of Register.
func (r *Registry) Register(name string, p *cordis.Plugin) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.plugins[name]; dup {
		slog.Warn("plugin already registered, overwriting", "name", name)
	}
	if p.Name == "" {
		p.Name = name
	}
	r.plugins[name] = p
}

// Resolve is the method form of Resolve.
func (r *Registry) Resolve(name string) (*cordis.Plugin, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.plugins[name]
	return p, ok
}

// Entry is a single cordis.yml entry. Two group shapes are accepted when
// parsing (see ParseEntries); group children also marshal back under
// `entries:`. An entry may include an external config file (Include) with
// runtime patches applied over it.
type Entry struct {
	ID       string         `yaml:"id,omitempty"`       // stable identity for reconciliation
	Name     string         `yaml:"name,omitempty"`     // registry key
	Group    bool           `yaml:"group,omitempty"`    // mount children instead of a plugin
	Disabled bool           `yaml:"disabled,omitempty"` // keep the entry, skip mounting
	Inject   []string       `yaml:"inject,omitempty"`   // entry-level dependency declarations
	Config   map[string]any `yaml:"config,omitempty"`   // plugin config (ignored for groups)
	Entries  []Entry        `yaml:"entries,omitempty"`  // group children
	Include  string         `yaml:"include,omitempty"`  // external config file with more entries
	Patches  []Patch        `yaml:"patches,omitempty"`  // runtime patches over included entries
}

// Patch is one runtime mutation over the entries of an include (the
// upstream include patch options).
type Patch struct {
	ID       string         `yaml:"id,omitempty"`       // target entry id; empty with Insert appends
	Name     string         `yaml:"name,omitempty"`     // replace the plugin
	Config   map[string]any `yaml:"config,omitempty"`   // replace the config
	Disabled *bool          `yaml:"disabled,omitempty"` // toggle the entry
	Insert   []Entry        `yaml:"insert,omitempty"`   // insert new entries
}

type mounted struct {
	entry     Entry
	fiber     *cordis.Fiber
	children  []*mounted
	disposing bool // loader-initiated teardown in progress (no write-back)
}

// Loader mounts entries onto a context, reconciles configuration changes,
// and writes runtime state back into the config file.
type Loader struct {
	registry *Registry
	root     *cordis.Context

	mu      sync.Mutex
	mounted map[string]*mounted // by entry ID
	anonSeq int                 // generated IDs for entries without one

	// Persistence: the authoritative entry tree (write-backs land here) and
	// the file it came from. path is empty when entries came from code.
	path    string
	dir     string
	entries []Entry

	// Fiber index for the write-back loop, and the record currently being
	// mounted (a self-dispose during Apply must find its record).
	fibers   map[*cordis.Fiber]*mounted
	mounting *mounted
}

// New creates a loader bound to a root context and the default registry.
func New(ctx *cordis.Context) *Loader {
	return NewWithRegistry(ctx, Default)
}

// NewWithRegistry is New with an explicit registry (for tests and nesting).
// It subscribes to the framework's write-back events: a fiber disposing
// itself marks its entry disabled, and a Fiber.Update writes the config
// back — both persisted via atomic writes.
func NewWithRegistry(ctx *cordis.Context, registry *Registry) *Loader {
	l := &Loader{
		registry: registry,
		root:     ctx,
		mounted:  map[string]*mounted{},
		fibers:   map[*cordis.Fiber]*mounted{},
	}
	_, _ = ctx.OnRaw("internal/plugin", func(args ...any) {
		f := args[0].(*cordis.Fiber)
		if f.State() != cordis.Disposed {
			return // mount publication; disposal is below
		}
		m := l.recordFor(f)
		if m == nil || m.disposing {
			return
		}
		// Self-disable write-back (upstream: fiber.dispose() → disabled).
		m.entry.Disabled = true
		delete(l.fibers, f)
		l.updateEntries(m.entry)
		if err := l.persist(); err != nil {
			slog.Warn("failed to persist self-disable", "id", m.entry.ID, "error", err)
		}
	})
	_, _ = cordis.OnWaterfall(ctx, cordis.InternalUpdate, func(req *cordis.UpdateRequest, next func() (struct{}, error)) (struct{}, error) {
		res, err := next()
		if err != nil || req.NoSave {
			return res, err
		}
		if m := l.recordFor(req.Fiber); m != nil {
			m.entry.Config = configMap(req.Config)
			l.updateEntries(m.entry)
			if err := l.persist(); err != nil {
				slog.Warn("failed to persist config update", "id", m.entry.ID, "error", err)
			}
		}
		return res, nil
	})
	return l
}

// recordFor finds the mounted record owning a fiber; the fiber index is
// populated after mounting completes, so a self-dispose during Apply finds
// its record via the in-flight mount marker instead.
func (l *Loader) recordFor(f *cordis.Fiber) *mounted {
	if m, ok := l.fibers[f]; ok {
		return m
	}
	return l.mounting
}

func configMap(config any) map[string]any {
	if m, ok := config.(map[string]any); ok {
		return m
	}
	return map[string]any{"value": config}
}

// normalize assigns a fresh generated ID to every entry that lacks one
// (recursively), so such entries are always treated as remove + add on the
// next reconcile — the upstream behavior, where reading the config file
// generates a new id each time.
func (l *Loader) normalize(entries []Entry) []Entry {
	for i := range entries {
		if entries[i].ID == "" {
			l.anonSeq++
			entries[i].ID = fmt.Sprintf("<anon:%d>", l.anonSeq)
		}
		entries[i].Entries = l.normalize(entries[i].Entries)
	}
	return entries
}

// Load performs a full load: unmounts everything previously mounted, then
// mounts the given entries. Groups are data-only in Go — the loader recurses
// into them directly instead of mounting a wrapper plugin (JS needs the
// wrapper because every entry must be a plugin; the Go loader has no such
// constraint).
func (l *Loader) Load(entries []Entry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	entries = l.normalize(entries)
	l.entries = entries
	for _, m := range l.mounted {
		l.unmountRecord(m)
	}
	l.mounted = map[string]*mounted{}
	l.mountAll(l.root, entries)
	// Boot profiler: mark the snapshot complete so host.bootProfile
	// can distinguish "in-progress" from "finished". No-op when no
	// recorder is installed.
	if rec := currentRecorder(); rec != nil {
		if r, ok := rec.(*DefaultRecorder); ok {
			r.MarkFinished()
		}
	}
	return nil
}

// LoadFile reads a cordis.yml file and performs a full load from it.
// Write-backs persist back to this file via atomic writes.
func (l *Loader) LoadFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	entries, err := ParseEntries(data)
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.path = path
	l.dir = filepath.Dir(path)
	l.mu.Unlock()
	return l.Load(entries)
}

// persist writes the authoritative entry tree back to the config file
// (atomic temp file + rename). No-op when the entries came from code.
func (l *Loader) persist() error {
	if l.path == "" {
		return nil
	}
	data, err := yamlMarshalEntries(l.entries)
	if err != nil {
		return err
	}
	return atomicWriteFile(l.path, data)
}

// updateEntries records a write-back into the authoritative entry tree.
func (l *Loader) updateEntries(next Entry) bool {
	return updateEntriesIn(l.entries, next.ID, next)
}

func updateEntriesIn(entries []Entry, id string, next Entry) bool {
	for i := range entries {
		if entries[i].ID == id {
			entries[i] = next
			return true
		}
		if entries[i].Group {
			if updateEntriesIn(entries[i].Entries, id, next) {
				return true
			}
		}
	}
	return false
}

// Reconcile diffs the new configuration against the mounted tree by entry
// ID (upstream loader semantics, docs/01-loader-design.md §4.2):
//
//   - entries present in both trees keep their identity;
//   - config changes restart the fiber in place via Fiber.Update (the old
//     config is restored when the update is rejected);
//   - name changes swap transactionally: the candidate mounts first, and
//     the old plugin is restored when the candidate fails (patch #8);
//   - disabled toggles unmount/mount without deleting the entry;
//   - entries without an ID get a fresh generated ID on every read, so they
//     are always removed and re-added.
func (l *Loader) Reconcile(next []Entry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	next = l.normalize(next)
	l.entries = next

	nextIndex := make(map[string]Entry, len(next))
	for _, e := range next {
		nextIndex[e.ID] = e
	}

	// Drop entries that disappeared.
	for id, m := range l.mounted {
		if _, ok := nextIndex[id]; !ok {
			l.unmountRecord(m)
			delete(l.mounted, id)
		}
	}

	// Reconcile entries in configuration order.
	for _, e := range next {
		old, ok := l.mounted[e.ID]
		if !ok {
			l.mountEntry(l.root, e)
			continue
		}
		if old.entry.Disabled != e.Disabled {
			old.entry.Disabled = e.Disabled // record the toggle on the kept entry
			if e.Disabled {
				l.unmountRecord(old)
			} else {
				l.mountEntry(l.root, e)
			}
			continue
		}
		if e.Group {
			if old.entry.Group != e.Group {
				l.unmountRecord(old)
				delete(l.mounted, e.ID)
				l.mountEntry(l.root, e)
				continue
			}
			l.reconcileChildren(old, e)
			continue
		}
		if old.entry.Group != e.Group {
			l.unmountRecord(old)
			delete(l.mounted, e.ID)
			l.mountEntry(l.root, e)
			continue
		}
		if old.entry.Name != e.Name {
			l.swapPlugin(old, e)
			continue
		}
		if !slices.Equal(old.entry.Inject, e.Inject) {
			l.unmountRecord(old)
			delete(l.mounted, e.ID)
			l.mountEntry(l.root, e)
			continue
		}
		if !configEqual(old.entry.Config, e.Config) {
			// Identity-preserving restart; rejected updates keep the old
			// config (patch #8: restore the previous config on failure).
			if err := old.fiber.Update(e.Config); err != nil {
				slog.Warn("config update rejected, keeping the old config", "id", e.ID, "error", err)
				updateEntriesIn(l.entries, e.ID, old.entry)
				continue
			}
			old.entry.Config = e.Config
			continue
		}
		// No change.
	}
	return nil
}

// swapPlugin performs a transactional plugin swap for a name change
// (upstream hardening patch #8): resolve the candidate first — so an
// unknown name never tears the old plugin down — then unmount the old, mount the candidate, and restore the old plugin — with
// its config — when the candidate fails to apply.
func (l *Loader) swapPlugin(old *mounted, next Entry) {
	prepared, err := l.resolveEntry(next)
	if err != nil {
		slog.Error("candidate plugin unavailable, keeping the old plugin", "id", next.ID, "name", next.Name, "error", err)
		updateEntriesIn(l.entries, next.ID, old.entry)
		return
	}
	prev := old.entry
	l.unmountRecord(old)
	candidate := &mounted{entry: next}
	l.mounted[next.ID] = candidate
	candidate.fiber = l.mountPlugin(l.root, next, candidate, prepared)
	if candidate.fiber != nil && candidate.fiber.Err() != nil {
		slog.Error("candidate plugin failed, restoring the old plugin", "id", next.ID, "error", candidate.fiber.Err())
		l.unmountRecord(candidate)
		delete(l.mounted, next.ID)
		restored := &mounted{entry: prev}
		l.mounted[next.ID] = restored
		restored.fiber = l.mountPlugin(l.root, prev, restored, nil)
		updateEntriesIn(l.entries, next.ID, prev)
	}
}

func (l *Loader) mountAll(ctx *cordis.Context, entries []Entry) {
	for _, e := range entries {
		l.mountEntry(ctx, e)
	}
}

func (l *Loader) mountEntry(parent *cordis.Context, e Entry) {
	l.mountEntryPrepared(parent, e, nil)
}

// mountEntryPrepared is mountEntry with a pre-resolved plugin (the
// transactional swap resolves before unmounting the old version).
func (l *Loader) mountEntryPrepared(parent *cordis.Context, e Entry, prepared *cordis.Plugin) {
	m := &mounted{entry: e}
	if e.Disabled {
		l.mounted[e.ID] = m
		return
	}
	if e.Include != "" {
		for _, child := range l.mountInclude(e) {
			m.children = append(m.children, l.mountChild(parent, child))
		}
	} else if e.Group {
		for _, child := range e.Entries {
			m.children = append(m.children, l.mountChild(parent, child))
		}
	} else {
		m.fiber = l.mountPlugin(parent, e, m, prepared)
	}
	l.mounted[e.ID] = m
}

// mountInclude reads an external config file and applies the entry's
// patches over it (the upstream include semantics: patches re-apply over
// the file content).
func (l *Loader) mountInclude(e Entry) []Entry {
	data, err := os.ReadFile(filepath.Join(l.dir, e.Include))
	if err != nil {
		slog.Error("failed to read include", "id", e.ID, "path", e.Include, "error", err)
		return nil
	}
	children, err := ParseEntries(data)
	if err != nil {
		slog.Error("failed to parse include", "id", e.ID, "path", e.Include, "error", err)
		return nil
	}
	return applyPatches(l.normalize(children), e.Patches)
}

// applyPatches merges runtime patches into the included entries. A patch
// matches by ID; an unmatched patch with Insert appends its entries, an
// unmatched patch without Insert is logged and dropped.
func applyPatches(entries []Entry, patches []Patch) []Entry {
	for _, p := range patches {
		applied := false
		for i := range entries {
			if entries[i].ID != p.ID {
				continue
			}
			if p.Name != "" {
				entries[i].Name = p.Name
			}
			if p.Config != nil {
				entries[i].Config = p.Config
			}
			if p.Disabled != nil {
				entries[i].Disabled = *p.Disabled
			}
			applied = true
			break
		}
		if applied {
			continue
		}
		if len(p.Insert) > 0 {
			entries = append(entries, p.Insert...)
			continue
		}
		slog.Warn("patch target not found", "id", p.ID)
	}
	return entries
}

// mountChild creates a mounted subtree for one group child.
func (l *Loader) mountChild(parent *cordis.Context, child Entry) *mounted {
	cm := &mounted{entry: child}
	if child.Disabled {
		return cm
	}
	if child.Include != "" {
		for _, grandchild := range l.mountInclude(child) {
			cm.children = append(cm.children, l.mountChild(parent, grandchild))
		}
	} else if child.Group {
		for _, grandchild := range child.Entries {
			cm.children = append(cm.children, l.mountChild(parent, grandchild))
		}
	} else {
		cm.fiber = l.mountPlugin(parent, child, cm, nil)
	}
	return cm
}

// resolveEntry prepares an entry's plugin from the registry. Resolving
// before any teardown is what makes the swap transactional (patch #8:
// import before disposal).
func (l *Loader) resolveEntry(e Entry) (*cordis.Plugin, error) {
	p, ok := l.registry.Resolve(e.Name)
	if !ok {
		return nil, fmt.Errorf("unknown plugin %q", e.Name)
	}
	// Entry-level Inject declarations merge into the plugin (the upstream
	// loader merges entry metadata into the mounted plugin).
	if len(e.Inject) > 0 {
		merged := *p
		merged.Inject = append(append([]string(nil), p.Inject...), e.Inject...)
		p = &merged
	}
	return p, nil
}

func (l *Loader) mountPlugin(parent *cordis.Context, e Entry, m *mounted, prepared *cordis.Plugin) *cordis.Fiber {
	if prepared == nil {
		p, err := l.resolveEntry(e)
		if err != nil {
			// Upstream contract: an unresolvable entry logs and is skipped;
			// the process keeps running.
			slog.Error("cannot resolve plugin, skipping entry", "name", e.Name, "id", e.ID, "error", err)
			return nil
		}
		prepared = p
	}
	// The in-flight mount marker lets the write-back listener attribute a
	// self-dispose during Apply to this record.
	l.mounting = m
	// Boot-time memory profiler (loader.SetRecorder → no-op when nil):
	// MemStats before/after parent.Plugin gives the heap delta this
	// specific plugin Apply consumed (zero-cost when not installed).
	var before, after runtime.MemStats
	rec := currentRecorder()
	if rec != nil {
		runtime.ReadMemStats(&before)
	}
	started := time.Now()
	fiber, err := parent.Plugin(prepared, e.Config)
	if rec != nil {
		runtime.ReadMemStats(&after)
		recordPluginApply(e.Name, e.ID, started, &before, &after, err)
	}
	l.mounting = nil
	if err != nil {
		slog.Error("failed to mount plugin", "name", e.Name, "id", e.ID, "error", err)
		return nil
	}
	if fiber.State() != cordis.Disposed {
		l.fibers[fiber] = m
	}
	return fiber
}

// reconcileChildren diffs one group's children: unchanged children keep
// their identity, changed or removed ones unmount, new ones mount.
func (l *Loader) reconcileChildren(m *mounted, next Entry) {
	for _, cm := range m.children {
		ne, ok := findChild(next.Entries, cm.entry.ID)
		if !ok || !sameEntry(cm.entry, ne) {
			l.unmountRecord(cm)
		}
	}
	rebuilt := make([]*mounted, 0, len(next.Entries))
	for _, e := range next.Entries {
		cm := (*mounted)(nil)
		if e.ID != "" {
			for _, old := range m.children {
				if old.entry.ID == e.ID && sameEntry(old.entry, e) {
					cm = old
					break
				}
			}
		}
		if cm == nil {
			cm = l.mountChild(l.root, e)
		}
		rebuilt = append(rebuilt, cm)
	}
	m.children = rebuilt
}

func findChild(entries []Entry, id string) (Entry, bool) {
	for _, e := range entries {
		if e.ID == id {
			return e, true
		}
	}
	return Entry{}, false
}

func sameEntry(a, b Entry) bool {
	return a.Name == b.Name && a.Group == b.Group && a.Disabled == b.Disabled &&
		slices.Equal(a.Inject, b.Inject) && configEqual(a.Config, b.Config) &&
		a.Include == b.Include
}

func configEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		w, ok := b[k]
		if !ok || !reflect.DeepEqual(v, w) {
			return false
		}
	}
	return true
}

// Remount tears an entry down and mounts it again (used by the watcher when
// an included file changes — include content is read at mount time).
func (l *Loader) Remount(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	m, ok := l.mounted[id]
	if !ok {
		return nil
	}
	l.unmountRecord(m)
	delete(l.mounted, id)
	l.mountEntry(l.root, m.entry)
	return nil
}

// unmountRecord tears a mounted subtree down; fiber disposal is idempotent.
// The disposing flag suppresses the self-disable write-back.
func (l *Loader) unmountRecord(m *mounted) {
	m.disposing = true
	defer func() { m.disposing = false }()
	for _, cm := range m.children {
		l.unmountRecord(cm)
	}
	m.children = nil
	if m.fiber != nil {
		delete(l.fibers, m.fiber)
		if err := m.fiber.Dispose(); err != nil {
			slog.Warn("dispose failed during reconcile", "id", m.entry.ID, "error", err)
		}
		m.fiber = nil
	}
}

// Entries returns a read-only snapshot of the mounted entries (the
// authoritative entry tree after the last load/reconcile), sorted by ID.
// Consumers read it for inventory surfaces — never mutate the result.
func (l *Loader) Entries() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Entry, 0, len(l.mounted))
	for _, m := range l.mounted {
		out = append(out, m.entry)
	}
	slices.SortFunc(out, func(a, b Entry) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// Fiber returns the live root Fiber mounted for the given entry ID, or nil
// if no entry by that ID is mounted, or the entry is a group / include /
// disabled and therefore never produced a root Fiber.
//
// The returned Fiber reflects the loader's live state: subsequent mounts,
// configuration updates, or disposals may change its State. Callers wanting
// a stable snapshot must call State() under their own synchronization.
//
// This is the read path for the pluginInventory RPC's fiberPhase field; the
// Entry itself never carries a fiber (the fiber lives on the unexported
// mounted record).
func (l *Loader) Fiber(id string) *cordis.Fiber {
	l.mu.Lock()
	defer l.mu.Unlock()
	m, ok := l.mounted[id]
	if !ok {
		return nil
	}
	return m.fiber
}
