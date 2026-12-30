// Package credentialslocal is the Go port of
// @deepseek-ai/dsh-credentials-local: a file-backed credentials provider over
// $GOHARNESS_HOME/.credentials.yaml, layered against the environment by how
// much each layer is trusted:
//
//	inherited process environment   (read-only, wins)
//	> $GOHARNESS_HOME/.credentials.yaml   (provider-managed, writable)
//	> <invocation cwd>/.env         (read-only fallback)
//	> $GOHARNESS_HOME/.env          (read-only fallback)
//
// The inherited environment wins because `DEEPSEEK_API_KEY=… go-harness`, a CI
// secret, or a container `-e` is this run's explicit intent; it cannot be
// edited from inside, so it is visibly read-only rather than silently
// shadowing writes. Everything below it loses to the managed store, so a key
// written through settings takes effect immediately even when an older key
// sits in the user's `.env`.
//
// Go adaptations mirror settings-file: the whole document is re-marshaled on
// write (no comment-preserving leaf diff), there is no cross-process writer
// lock (atomic temp+rename guards crash consistency within this process), and
// the external-edit watcher polls through fsnotify on the containing
// directory. The dsh grant-record half of the seam is not ported.
package credentialslocal

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"gocordis/cordis"
	"gocordis/loader"
	"gopkg.in/yaml.v3"

	"go-harness/core/credentials"
	"go-harness/util/atomicfile"
)

// Filename is the credentials document basename inside the harness home.
const Filename = ".credentials.yaml"

// documentVersion is the layout this build reads and writes.
const documentVersion = 1

// homeProvider is the boot "home" service shape (interface avoids a boot
// import cycle).
type homeProvider interface {
	DirPath() string
}

// Provider is the file-backed credentials provider.
type Provider struct {
	ctx  *cordis.Context
	path string

	// inherited is the launch-time process environment snapshot: the
	// read-only layer this process cannot edit. Snapshotted so a value the
	// process sets later (web shell-env, etc.) never counts as inherited.
	inherited map[string]string
	// dotenv is the merged `.env` fallback: project (cwd) entries over user
	// (home) entries, each below the managed file. Read once at launch, like
	// dsh's launch-environment.
	dotenvProject map[string]string
	dotenvUser    map[string]string

	mu   sync.Mutex        // serializes reload + set/unset + write
	refs map[string]string // parsed managed-file snapshot, replaced wholesale on reload
	text string            // raw text of the last read/persisted file ("" while absent)

	stopWatch func()
}

// resolveConfig decodes the loader config map with defaults.
func resolveConfig(home homeProvider, config any) (path string, watch bool, debounce time.Duration) {
	path = filepath.Join(home.DirPath(), Filename)
	watch = true
	debounce = 100 * time.Millisecond
	m, ok := config.(map[string]any)
	if !ok {
		return path, watch, debounce
	}
	if v, ok := m["path"].(string); ok && v != "" {
		if abs, err := filepath.Abs(v); err == nil {
			path = abs
		} else {
			path = v
		}
	}
	if v, ok := m["watch"].(bool); ok {
		watch = v
	}
	if v, ok := m["debounceMs"].(int); ok && v >= 0 {
		debounce = time.Duration(v) * time.Millisecond
	}
	return path, watch, debounce
}

func init() { loader.Register("credentials-local", Plugin()) }

// Plugin mounts the credentials service over the file backend (dsh:
// credentials-local provides CredentialProvider as ctx service "credentials").
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "credentials-local",
		Inject: []string{"home"},
		Apply: func(ctx *cordis.Context, config any) error {
			home, ok := cordis.GetAs[homeProvider](ctx, "home")
			if !ok {
				return fmt.Errorf("credentials-local: home service missing")
			}
			path, watch, debounce := resolveConfig(home, config)

			p := &Provider{
				ctx:           ctx,
				path:          path,
				inherited:     snapshotEnv(),
				dotenvProject: readDotenv(cwdEnvPath()),
				dotenvUser:    readDotenv(filepath.Join(home.DirPath(), ".env")),
				refs:          map[string]string{},
			}
			if err := p.loadInitial(); err != nil {
				return err
			}
			if _, err := ctx.Provide("credentials", credentials.Provider(p), nil); err != nil {
				return err
			}
			if watch {
				stop, err := p.watchDocument(debounce)
				if err != nil {
					return err
				}
				p.stopWatch = stop
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					if p.stopWatch != nil {
						p.stopWatch()
					}
					return nil
				}, nil
			})
		},
	}
}

// NewForTest builds a Provider over an explicit document path, wired to the
// real launch environment and `.env` fallbacks (cwd/.env and the document
// directory's .env), without a cordis context or the "home" service. It runs
// the boot read so an invalid document fails here, exactly like plugin
// activation. Intended for integration tests that exercise the full
// seam → consumer path; production code goes through Plugin().
func NewForTest(path string) (*Provider, error) {
	p := &Provider{
		path:          path,
		inherited:     snapshotEnv(),
		dotenvProject: readDotenv(cwdEnvPath()),
		dotenvUser:    readDotenv(filepath.Join(filepath.Dir(path), ".env")),
		refs:          map[string]string{},
	}
	if err := p.loadInitial(); err != nil {
		return nil, err
	}
	return p, nil
}

// --- credentials.Provider ---------------------------------------------------

// Resolve applies the layering: inherited env > managed file > project .env >
// user .env. An empty value at any layer is absent (dsh seam rule).
func (p *Provider) Resolve(ref credentials.Ref) (credentials.Resolved, bool) {
	name := string(ref)
	if v := p.inherited[name]; v != "" {
		return credentials.Resolved{Value: v, Source: "env"}, true
	}
	p.mu.Lock()
	stored := p.refs[name]
	p.mu.Unlock()
	if stored != "" {
		return credentials.Resolved{Value: stored, Source: "file"}, true
	}
	if v := p.dotenvProject[name]; v != "" {
		return credentials.Resolved{Value: v, Source: "project-env"}, true
	}
	if v := p.dotenvUser[name]; v != "" {
		return credentials.Resolved{Value: v, Source: "user-env"}, true
	}
	return credentials.Resolved{}, false
}

// Describe reports presence/source/writability without the value. Only the
// inherited environment is unwritable — it is the one layer this process
// cannot edit; storing a key replaces a `.env` value as the effective one.
func (p *Provider) Describe(ref credentials.Ref) credentials.Info {
	name := string(ref)
	if p.inherited[name] != "" {
		return credentials.Info{Configured: true, Source: "env", Writable: false}
	}
	p.mu.Lock()
	stored := p.refs[name]
	p.mu.Unlock()
	if stored != "" {
		return credentials.Info{Configured: true, Source: "file", Writable: true}
	}
	if p.dotenvProject[name] != "" {
		return credentials.Info{Configured: true, Source: "project-env", Writable: true}
	}
	if p.dotenvUser[name] != "" {
		return credentials.Info{Configured: true, Source: "user-env", Writable: true}
	}
	return credentials.Info{Configured: false, Writable: true}
}

// Set stores one non-empty value in the managed file, rejecting a value the
// inherited environment would shadow into apparent no-effect.
func (p *Provider) Set(ref credentials.Ref, value string) error {
	if value == "" {
		return fmt.Errorf("credentials-local: an empty value cannot be stored for %q; use Unset", ref)
	}
	return p.write(ref, &value, false)
}

// Unset removes one reference from the managed file.
func (p *Provider) Unset(ref credentials.Ref) error {
	return p.write(ref, nil, false)
}

// write is the serialized read-modify-write over the managed file. value nil
// deletes the key.
func (p *Provider) write(ref credentials.Ref, value *string, create bool) error {
	name := string(ref)
	verb := "set"
	if value == nil {
		verb = "unset"
	}
	if p.inherited[name] != "" {
		return fmt.Errorf(
			"credentials-local: %q is supplied read-only by the launching environment, so %s would be shadowed;"+
				" unset it in the shell you start go-harness from instead", name, verb)
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	// Fold in any on-disk state this process has not observed yet, so the
	// edit below can never resurrect a stale document.
	if err := p.reloadLocked(false); err != nil {
		return err
	}
	if value == nil {
		if _, present := p.refs[name]; !present {
			return nil
		}
	}
	if create && (p.refs[name] != "" || p.dotenvProject[name] != "" || p.dotenvUser[name] != "") {
		return fmt.Errorf("credential already exists")
	}
	next := maps.Clone(p.refs)
	if value == nil {
		delete(next, name)
	} else {
		next[name] = *value
	}
	text, err := marshalDocument(next)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0o700); err != nil {
		return err
	}
	if err := atomicfile.WriteFile(p.path, []byte(text)); err != nil {
		return err
	}
	p.text = text
	p.refs = next
	p.emitUpdated(ref)
	return nil
}

// emitUpdated fans both credentials/reference-updated (the legacy name
// pre-v0.1.5-rc.2 frontend listeners subscribed to) and credentials/
// record-updated (the canonical dsh name added in v0.1.5-rc.2). Tolerates
// a provider constructed outside a cordis context (tests).
func (p *Provider) emitUpdated(ref credentials.Ref) {
	if p.ctx == nil {
		return
	}
	cordis.Emit(p.ctx, credentials.ReferenceUpdated, ref)
	cordis.Emit(p.ctx, credentials.RecordUpdated, ref)
}

// --- document I/O ---------------------------------------------------------

// loadInitial is the boot read: an absent file is an empty store, an invalid
// one fails plugin activation (a credentials document that exists but cannot
// be trusted must never read as "no credentials stored").
func (p *Provider) loadInitial() error {
	if err := assertOwnerOnly(p.path); err != nil {
		return err
	}
	data, err := os.ReadFile(p.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("credentials-local: read %s: %w", p.path, err)
	}
	refs, perr := parseDocument(string(data), p.path)
	if perr != nil {
		return perr
	}
	p.refs = refs
	p.text = string(data)
	return nil
}

// reloadLocked re-reads the document. When emit is true (watcher path) it
// fans credentials/reference-updated for every changed reference; when false
// (pre-write reconcile) it only refreshes the snapshot. An unreadable or
// invalid document returns an error; callers pick their policy.
func (p *Provider) reloadLocked(emit bool) error {
	if err := assertOwnerOnly(p.path); err != nil {
		return err
	}
	data, err := os.ReadFile(p.path)
	var text string
	switch {
	case err == nil:
		text = string(data)
	case os.IsNotExist(err):
		text = ""
	default:
		return fmt.Errorf("credentials-local: read %s: %w", p.path, err)
	}
	if text == p.text {
		return nil
	}
	next := map[string]string{}
	if text != "" {
		next, err = parseDocument(text, p.path)
		if err != nil {
			return err
		}
	}
	changed := changedRefs(p.refs, next)
	p.text = text
	p.refs = next
	if emit {
		for _, name := range changed {
			p.emitUpdated(credentials.Ref(name))
		}
	}
	return nil
}

// changedRefs returns reference names whose stored value differs.
func changedRefs(prev, next map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	for k := range prev {
		seen[k] = true
	}
	for k := range next {
		seen[k] = true
	}
	for k := range seen {
		if prev[k] != next[k] {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// parseDocument admits one credentials document: `version: 1` plus a `refs:`
// mapping of POSIX-identifier names to non-empty string values. Everything
// else is rejected rather than skipped — a silently ignored entry reads as
// "the credential I stored has no effect". An empty document is the empty
// store and needs no version.
func parseDocument(text, filename string) (map[string]string, error) {
	var root map[string]any
	if err := yaml.Unmarshal([]byte(text), &root); err != nil {
		return nil, fmt.Errorf("credentials-local: invalid document at %s: %v", filename, err)
	}
	if len(root) == 0 {
		return map[string]string{}, nil
	}
	if _, ok := root["version"]; !ok {
		return nil, fmt.Errorf(
			"credentials-local: %s has no `version`; add `version: %d` and nest entries under `refs:`",
			filename, documentVersion)
	}
	if !versionEquals(root["version"], documentVersion) {
		return nil, fmt.Errorf("credentials-local: %s declares version %v; this build reads version %d",
			filename, root["version"], documentVersion)
	}
	for key := range root {
		if key != "version" && key != "refs" {
			return nil, fmt.Errorf("credentials-local: unknown top-level key %q in %s", key, filename)
		}
	}
	return parseRefs(root["refs"], filename)
}

func versionEquals(v any, want int) bool {
	switch n := v.(type) {
	case int:
		return n == want
	case int64:
		return int(n) == want
	case float64:
		return n == float64(want)
	default:
		return false
	}
}

// parseRefs admits the `refs` section: POSIX-identifier keys over non-empty
// string values. The key name is quoted in errors, never the value.
func parseRefs(section any, filename string) (map[string]string, error) {
	out := map[string]string{}
	if section == nil {
		return out, nil
	}
	m, ok := section.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("credentials-local: %q in %s must be a mapping", "refs", filename)
	}
	for key, raw := range m {
		if !credentials.IsRefName(key) {
			return nil, fmt.Errorf("credentials-local: ref %q in %s is not a POSIX identifier", key, filename)
		}
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("credentials-local: the value for %q in %s must be a string", key, filename)
		}
		if s == "" {
			return nil, fmt.Errorf("credentials-local: the value for %q in %s is empty; remove the key instead", key, filename)
		}
		out[key] = s
	}
	return out, nil
}

// marshalDocument renders the version-1 layout. A store with no entries still
// carries the version stamp so the next read is unambiguous.
func marshalDocument(refs map[string]string) (string, error) {
	doc := map[string]any{"version": documentVersion}
	if len(refs) > 0 {
		// yaml.v3 marshals map[string]string with sorted keys — stable output.
		doc["refs"] = refs
	}
	raw, err := yaml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("credentials-local: marshal: %w", err)
	}
	return string(raw), nil
}

// atomicWrite persists one file via temp + rename with an explicit mode.
// assertOwnerOnly rejects a credentials document other OS users can read
// (dsh assertOwnerOnly). POSIX only: Windows ACLs are not expressible here,
// so the check is skipped rather than faked.
func assertOwnerOnly(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	if offending := info.Mode().Perm() & 0o077; offending != 0 {
		return fmt.Errorf(
			"credentials-local: %s is readable beyond its owner (mode %o); run \"chmod 600 %s\" before starting again",
			path, info.Mode().Perm(), path)
	}
	return nil
}

// --- environment layers -------------------------------------------------

// snapshotEnv captures the launch-time process environment.
func snapshotEnv() map[string]string {
	out := map[string]string{}
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i > 0 {
			out[kv[:i]] = kv[i+1:]
		}
	}
	return out
}

// cwdEnvPath is `<invocation cwd>/.env`, or "" when the cwd is unavailable.
func cwdEnvPath() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return filepath.Join(cwd, ".env")
}

// readDotenv parses a dotenv file into a name→value map. Missing or
// unreadable files are an empty map. Lines are `KEY=VALUE` (optional
// `export ` prefix, `#` comments, matched surrounding quotes stripped);
// non-POSIX names are dropped rather than erroring — a `.env` is not a
// credentials document.
func readDotenv(path string) map[string]string {
	out := map[string]string{}
	if path == "" {
		return out
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		i := strings.IndexByte(line, '=')
		if i <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:i])
		val := strings.TrimSpace(line[i+1:])
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		if credentials.IsRefName(key) && val != "" {
			out[key] = val
		}
	}
	return out
}

// --- watcher ----------------------------------------------------------

// watchDocument hot-publishes external edits: fsnotify on the containing
// directory (the file is atomically replaced by writes), debounced, feeding
// each settled change through reloadLocked. Returns a stop func.
func (p *Provider) watchDocument(debounce time.Duration) (func(), error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("credentials-local: watcher: %w", err)
	}
	if err := w.Add(filepath.Dir(p.path)); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("credentials-local: watch dir: %w", err)
	}
	stop := make(chan struct{})
	base := filepath.Base(p.path)
	go func() {
		var timer *time.Timer
		var timerC <-chan time.Time
		for {
			select {
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				if filepath.Base(ev.Name) != base {
					continue
				}
				if timer == nil {
					timer = time.NewTimer(debounce)
					timerC = timer.C
				} else {
					timer.Reset(debounce)
				}
			case <-timerC:
				p.mu.Lock()
				if err := p.reloadLocked(true); err != nil {
					p.ctx.Logger().Warn("credentials-local: reload failed; keeping the last good document", "err", err)
				}
				p.mu.Unlock()
				timer = nil
				timerC = nil
			case _, ok := <-w.Errors:
				if !ok {
					return
				}
			case <-stop:
				return
			}
		}
	}()
	return func() {
		close(stop)
		_ = w.Close()
	}, nil
}

// ManagedPath describes local storage without disclosing a credential.
func (p *Provider) ManagedPath() string { return p.path }

// Create prevents a concurrent file refresh from turning an add into a rotation.
func (p *Provider) Create(ref credentials.Ref, value string) error {
	if value == "" {
		return fmt.Errorf("empty credential")
	}
	return p.write(ref, &value, true)
}
