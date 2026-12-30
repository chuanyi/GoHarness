// Browse backend: list, createDirectory, and the helpers shared by both
// (path validation, ancestry crumbs). Mirrors dsh dsh-host-directory-
// picker-browse/src/index.ts. See doc.go for the capability contract and
// closed error vocabulary.
package directorypickerbrowse

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	gateway "go-harness/host/typert/gateway"
)

// PluginName is the cordis.yml entry / loader.Register key.
const PluginName = "directory-picker-browse"

// LoaderName alias (mirrors the dsh loader.Register pattern in
// gocordis/loader; LoaderName == PluginName here).
const LoaderName = PluginName

// Wire error codes — MUST stay byte-identical with the dsh remote schema
// (web-frontend/packages/api/workspace-controller/src/directory-picker.ts:
// BROWSE_FAILURE_CODES + RemoteError codes). The browser validates every
// wire error against a closed zod union; a typo here flips the call to
// "remote.X is not a function".
const (
	codeUnreadable  = "directory-picker/unreadable"
	codeExists      = "directory-picker/exists"
	codeCreateFail  = "directory-picker/create-failed"
	codeUnavailable = "directory-picker/unavailable"
)

// defaultMaxEntries is the listing bound when the plugin config does not
// provide one. Matches dsh's default and GitHub's web UI truncation.
const defaultMaxEntries = 1000

// Config is the resolved (post-Validate) config the plugin applies with.
type Config struct {
	MaxEntries int `json:"maxEntries"`
}

func resolveConfig(raw any) Config {
	c := Config{MaxEntries: defaultMaxEntries}
	if raw == nil {
		return c
	}
	if m, ok := raw.(map[string]any); ok {
		if v, ok := m["maxEntries"]; ok {
			switch n := v.(type) {
			case int:
				if n > 0 {
					c.MaxEntries = n
				}
			case int64:
				if n > 0 {
					c.MaxEntries = int(n)
				}
			case float64:
				if n > 0 {
					c.MaxEntries = int(n)
				}
			}
		}
	}
	return c
}

// Plugin is the cordis Plugin.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"typertGateway"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, raw any) error {
	g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
	if !ok {
		return fmt.Errorf("directory-picker-browse: typertGateway service missing")
	}
	conf := resolveConfig(raw)
	c := &controller{cfg: conf}
	registerMethods(g, c)
	return nil
}

// controller is the runtime handler bundle (stateless apart from the
// config); all mutable state lives on the host filesystem itself.
type controller struct {
	cfg Config
}

// RegisterTyped is the same gateway primitive used by other controllers
// (workspace-controller/methods.go). Both dot and slash aliases resolve
// via the gateway's Register().
func registerMethods(g *gateway.Gateway, c *controller) {
	gateway.RegisterTyped[listReq](g, "directoryPicker.list", c.handleList)
	gateway.RegisterTyped[createDirectoryReq](g, "directoryPicker.createDirectory", c.handleCreateDirectory)
	// v0.1.5-rc.2: directoryPicker.pick probes for a native host opener.
	// The browse capability has no opener; the handler returns null so
	// the front-end falls back to the list/createDirectory path.
	gateway.RegisterTyped[pickReq](g, "directoryPicker.pick", c.handlePick)
}

// listReq / createDirectoryReq match the typed-remote payload shapes the
// client emits under {args:{request:{...}}}; the dispatcher also accepts
// top-level fallbacks so legacy callsites stay live.
type listReq struct {
	Path string `json:"path"`
}

type createDirectoryReq struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// handleList is the wire body for directoryPicker.list. Mirrors dsh
// BrowseDirectoryPicker.list: fully-qualified fence, streaming window
// (here simplified to ReadDir + sort), ancestry crumbs, hidden marker.
// Path is optional; absent → list the current user's home directory
// (os.UserHomeDir, never process cwd — the seam contract requires a
// fixed location).
func (c *controller) handleList(_ *cordis.Context, req listReq) (any, *gateway.RpcError) {
	home := userHome()
	abs := strings.TrimSpace(req.Path)
	target := home
	if abs != "" {
		if !fullyQualified(abs) {
			return nil, unavailablef(codeUnreadable, abs, fmt.Sprintf("cannot list %q: not a fully qualified path", abs))
		}
		target = filepath.Clean(abs)
	}
	entries, truncated, err := readDirBounded(target, c.cfg.MaxEntries)
	if err != nil {
		return nil, unavailablef(codeUnreadable, target, fmt.Sprintf("cannot list %s: %s", target, err.Error()))
	}
	return listResponse{
		Path:      target,
		Home:      home,
		Crumbs:    ancestryCrumbs(target),
		Entries:   entries,
		Truncated: truncated,
	}, nil
}

// handleCreateDirectory is the wire body for directoryPicker.createDirectory.
// Validates parent fully qualified + single segment; maps EEXIST to
// directory-picker/exists, other failures to directory-picker/create-failed.
func (c *controller) handleCreateDirectory(_ *cordis.Context, req createDirectoryReq) (any, *gateway.RpcError) {
	parent := strings.TrimSpace(req.Path)
	name := strings.TrimSpace(req.Name)
	if parent == "" || name == "" {
		return nil, unavailablef(codeCreateFail, "", "parent and name are required")
	}
	if !fullyQualified(parent) {
		return nil, unavailablef(codeCreateFail, parent, fmt.Sprintf("cannot create under %q: not a fully qualified parent path", parent))
	}
	if !validSegment(name) {
		return nil, unavailablef(codeCreateFail, filepath.Join(parent, name), fmt.Sprintf("%q is not a single path segment", name))
	}
	target := filepath.Join(parent, name)
	if err := os.Mkdir(target, 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil, unavailablef(codeExists, target, fmt.Sprintf("%s already exists", target))
		}
		return nil, unavailablef(codeCreateFail, target, fmt.Sprintf("cannot create %s: %s", target, err.Error()))
	}
	return createDirectoryResponse{Path: target}, nil
}

// Wire shapes — keep aligned with DirectoryListing /
// DirectoryPickerBrowseCapability from
// web-frontend/packages/host/directory-picker/src/{types.ts,index.ts}.
type listResponse struct {
	Path      string      `json:"path"`
	Home      string      `json:"home"`
	Crumbs    []entryWire `json:"crumbs"`
	Entries   []entryWire `json:"entries"`
	Truncated bool        `json:"truncated"`
}

type createDirectoryResponse struct {
	Path string `json:"path"`
}

// entryWire is one row of a listing (dirent facts the browser needs:
// name, absolute path, hidden marker).
type entryWire struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Hidden bool   `json:"hidden"`
}

// ancestryCrumbs walks from the filesystem root to target inclusive,
// returning one crumb per directory level. Mirrors dsh's
// ancestryCrumbs(target): basename of each level; root crumb labeled by
// its full path (POSIX "/", Windows "C:\").
func ancestryCrumbs(target string) []entryWire {
	out := make([]entryWire, 0, 8)
	cur := filepath.Clean(target)
	for {
		parent := filepath.Dir(cur)
		label := cur
		if parent != cur {
			label = filepath.Base(cur)
		}
		hidden := strings.HasPrefix(filepath.Base(cur), ".")
		out = append(out, entryWire{Name: label, Path: cur, Hidden: hidden})
		if parent == cur {
			return out
		}
		cur = parent
	}
}

// readDirBounded reads one directory level, sorts by name (case-insensitive
// sort to match the localeCompare(d) head ordering dsh uses), trims to
// maxEntries, and returns (entries, truncated). Memory stays bounded to
// maxEntries regardless of children count — extra rows past the head are
// only iterated, not retained.
func readDirBounded(target string, maxEntries int) ([]entryWire, bool, error) {
	f, err := os.Open(target)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, false, err
	}
	sort.Slice(names, func(i, j int) bool {
		return strings.ToLower(names[i]) < strings.ToLower(names[j])
	})
	keep := maxEntries
	if keep < 1 {
		keep = defaultMaxEntries
	}
	entries := make([]entryWire, 0, min(len(names), keep))
	truncated := false
	for i, name := range names {
		if i >= keep {
			truncated = true
			break
		}
		// Probe each candidate to keep directories only — symlink targets
		// followed (so a broken link is dropped silently, mirroring dsh).
		info, err := os.Stat(filepath.Join(target, name))
		if err != nil || !info.IsDir() {
			continue
		}
		entries = append(entries, entryWire{
			Name:   name,
			Path:   filepath.Join(target, name),
			Hidden: strings.HasPrefix(name, "."),
		})
	}
	return entries, truncated, nil
}

// fullyQualified rejects drive-less / incomplete paths on Windows so a
// wire value never silently rebases against the process cwd or the
// current drive. POSIX absolute is always fully qualified.
func fullyQualified(p string) bool {
	if runtime.GOOS == "windows" {
		if !filepath.IsAbs(p) {
			return false
		}
		// Drive-qualified (C:\…) or complete UNC (\\server\share\…).
		if len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
			return true
		}
		if strings.HasPrefix(p, `\\`) && strings.Count(p, `\`) >= 3 {
			// \\server\share\… needs at least two backslashes beyond the
			// UNC prefix.
			rest := strings.TrimPrefix(p, `\\`)
			if strings.Contains(rest, `\`) {
				return true
			}
		}
		return false
	}
	return filepath.IsAbs(p)
}

// validSegment enforces the dsh segment fence: non-blank, not ".", not
// "..", and contains no separator (/ or \ on Windows, / elsewhere).
func validSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.ContainsAny(s, "/\\") {
		return false
	}
	return true
}

// userHome returns UserHomeDir on success, falling back to "/" on error
// (matches dsh BrowseDirectoryPicker.list which defaults to homedir()).
func userHome() string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		if runtime.GOOS == "windows" {
			return `C:\`
		}
		return "/"
	}
	return h
}

// unavailablef builds a wire RpcError with `path` populated in details
// when non-empty (matches the directory-picker/* codes' details contract;
// RemoteError consumers discriminate on `code` + `details.path`).
func unavailablef(code, path, msg string) *gateway.RpcError {
	details := map[string]any{}
	if path != "" {
		details["path"] = path
	}
	return gateway.RpcErr(code, msg, details)
}

// pickReq is the request body for dsh directoryPicker.pick. The upstream
// signature is `pick(signal: AbortSignal)` — no request body. The Go
// adapter accepts an empty body; the abort rides on the call envelope,
// not on this struct.
type pickReq struct{}

// handlePick serves directoryPicker.pick (v0.1.5-rc.2). The dsh browse
// capability has no native host opener; mirror the graceful-degrade path
// and return `null` (a string-or-null union per the dsh schema).
//
// Front-end behavior on null: the @-trigger's directory picker falls
// back to the in-browser browse flow (calls directoryPicker.list +
// directoryPicker.createDirectory instead). When the host module
// ships a native opener (Phase 3+), this handler can return the
// resolved path string instead.
func (c *controller) handlePick(_ *cordis.Context, _ pickReq) (any, *gateway.RpcError) {
	return nil, nil
}

func init() { loader.Register(LoaderName, Plugin()) }
