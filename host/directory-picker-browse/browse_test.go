// L1 wire + behavior tests for directory-picker-browse.
//
// Coverage targets (per docs/testing.md §3.3 utility
// threshold = 60%): the test exercises handleList (happy path + hidden
// marker + truncated flag + unreadable code), handleCreateDirectory
// (happy path + exists + invalid segment + non-fully-qualified parent),
// handlePick (graceful null return), the helpers fullyQualified /
// validSegment / ancestryCrumbs / resolveConfig (positive + negative
// branches), and the PluginName / LoaderName pin.
package directorypickerbrowse

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func TestPluginNamesPinned(t *testing.T) {
	if PluginName != "directory-picker-browse" {
		t.Fatalf("PluginName drift: %q", PluginName)
	}
	if LoaderName != PluginName {
		t.Fatalf("LoaderName must equal PluginName: %q vs %q", LoaderName, PluginName)
	}
}

func TestResolveConfig_Default(t *testing.T) {
	c := resolveConfig(nil)
	if c.MaxEntries != defaultMaxEntries {
		t.Fatalf("default MaxEntries: want %d, got %d", defaultMaxEntries, c.MaxEntries)
	}
}

func TestResolveConfig_AcceptsIntFloatAndInt64(t *testing.T) {
	cases := []struct {
		name string
		raw  any
		want int
	}{
		{"int", map[string]any{"maxEntries": 42}, 42},
		{"int64", map[string]any{"maxEntries": int64(99)}, 99},
		{"float64", map[string]any{"maxEntries": float64(7)}, 7},
		{"zero-falls-back", map[string]any{"maxEntries": 0}, defaultMaxEntries},
		{"negative-falls-back", map[string]any{"maxEntries": -5}, defaultMaxEntries},
		{"non-map", "garbage", defaultMaxEntries},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := resolveConfig(tc.raw)
			if c.MaxEntries != tc.want {
				t.Errorf("MaxEntries: want %d, got %d", tc.want, c.MaxEntries)
			}
		})
	}
}

func TestFullyQualified(t *testing.T) {
	type tc struct {
		name string
		path string
		want bool
	}
	var cases []tc
	if runtime.GOOS == "windows" {
		cases = []tc{
			{"drive-rooted", `C:\Users`, true},
			{"drive-rooted-slash", `C:/Users`, true},
			{"unc-share", `\\server\share\dir`, true},
			{"missing-drive", `\Users`, false},
			{"relative", `Users\foo`, false},
			{"unc-no-share", `\\server`, false},
			{"drive-no-slash", `C:Users`, false},
			{"empty", ``, false},
		}
	} else {
		cases = []tc{
			{"abs", `/etc`, true},
			{"home", `/home/user`, true},
			{"relative", `foo/bar`, false},
			{"empty", ``, false},
			{"dot", `./foo`, false},
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := fullyQualified(c.path); got != c.want {
				t.Errorf("fullyQualified(%q): want %v, got %v", c.path, c.want, got)
			}
		})
	}
}

func TestValidSegment(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"alpha", true},
		{"with-dash", true},
		{"with_under", true},
		{"with.dot", true},
		{"123", true},
		{"", false},
		{".", false},
		{"..", false},
		{"a/b", false},
		{"a\\b", false},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			if got := validSegment(tc.in); got != tc.want {
				t.Errorf("validSegment(%q): want %v, got %v", tc.in, tc.want, got)
			}
		})
	}
}

func TestAncestryCrumbs(t *testing.T) {
	// Use a path the current OS understands. On Windows we exercise the
	// C:\ root path; on POSIX we exercise the / root path.
	root, middle, leaf := "/", "a", "c"
	if runtime.GOOS == "windows" {
		root = `C:\`
		middle = "B"
		leaf = "C"
	}
	target := filepath.Join(root, middle, leaf)
	crumbs := ancestryCrumbs(target)
	// Crumbs are ordered leaf → root; the first entry is the leaf
	// itself, the last is the root path label.
	if len(crumbs) == 0 {
		t.Fatal("crumbs must not be empty")
	}
	if crumbs[0].Path != target {
		t.Errorf("first crumb: want %q, got %q", target, crumbs[0].Path)
	}
	if crumbs[len(crumbs)-1].Path != root {
		t.Errorf("root crumb: want %q, got %q", root, crumbs[len(crumbs)-1].Path)
	}
}

func TestAncestryCrumbs_HiddenMarker(t *testing.T) {
	dir := t.TempDir()
	hidden := filepath.Join(dir, ".cache")
	if err := os.Mkdir(hidden, 0o755); err != nil {
		t.Fatal(err)
	}
	crumbs := ancestryCrumbs(hidden)
	found := false
	for _, c := range crumbs {
		if c.Path == hidden {
			found = true
			if !c.Hidden {
				t.Errorf(".cache entry must be hidden: %+v", c)
			}
		}
	}
	if !found {
		t.Errorf("hidden dir not in crumbs: %+v", crumbs)
	}
}

func TestHandleList_DefaultHome(t *testing.T) {
	c := &controller{cfg: Config{MaxEntries: 50}}
	resp, rpcErr := c.handleList(nil, listReq{})
	if rpcErr != nil {
		t.Fatalf("handleList default: unexpected rpcErr: %+v", rpcErr)
	}
	r, ok := resp.(listResponse)
	if !ok {
		t.Fatalf("response type: want listResponse, got %T", resp)
	}
	if r.Path == "" {
		t.Error("response.Path should not be empty")
	}
	if r.Home == "" {
		t.Error("response.Home should not be empty")
	}
}

func TestHandleList_EmptyPathFallsBackToHome(t *testing.T) {
	c := &controller{cfg: Config{MaxEntries: 50}}
	resp, _ := c.handleList(nil, listReq{Path: ""})
	r := resp.(listResponse)
	if r.Home == "" {
		t.Error("response.Home should be populated for empty-path fallback")
	}
}

func TestHandleList_NonFullyQualifiedRejected(t *testing.T) {
	c := &controller{cfg: Config{MaxEntries: 50}}
	_, err := c.handleList(nil, listReq{Path: "relative/path"})
	if err == nil {
		t.Fatal("non-fully-qualified path must reject with rpcErr")
	}
	if err.Code != codeUnreadable {
		t.Errorf("code: want %q, got %q", codeUnreadable, err.Code)
	}
}

func TestHandleList_UnreadableDir(t *testing.T) {
	c := &controller{cfg: Config{MaxEntries: 50}}
	_, err := c.handleList(nil, listReq{Path: "/this/path/does/not/exist/anywhere"})
	if err == nil {
		t.Fatal("missing dir must reject with rpcErr")
	}
	if err.Code != codeUnreadable {
		t.Errorf("code: want %q, got %q", codeUnreadable, err.Code)
	}
}

func TestHandleList_SortsCaseInsensitiveAndFlagsHidden(t *testing.T) {
	dir := t.TempDir()
	visible := []string{"Beta", "alpha", "Gamma"}
	hidden := []string{".dotfile"}
	all := append(append([]string{}, visible...), hidden...)
	for _, n := range all {
		if err := os.Mkdir(filepath.Join(dir, n), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", n, err)
		}
	}
	c := &controller{cfg: Config{MaxEntries: 50}}
	resp, rpcErr := c.handleList(nil, listReq{Path: dir})
	if rpcErr != nil {
		t.Fatalf("handleList: unexpected rpcErr: %+v", rpcErr)
	}
	r := resp.(listResponse)
	gotNames := make([]string, 0, len(r.Entries))
	gotHidden := map[string]bool{}
	for _, e := range r.Entries {
		gotNames = append(gotNames, e.Name)
		gotHidden[e.Name] = e.Hidden
	}
	// Case-insensitive sort: '.' < 'a' < 'b' < 'g' in lowercase.
	wantOrder := []string{".dotfile", "alpha", "Beta", "Gamma"}
	if !reflect.DeepEqual(gotNames, wantOrder) {
		t.Errorf("entry order: want %v, got %v", wantOrder, gotNames)
	}
	if gotHidden[".dotfile"] != true {
		t.Error(".dotfile must be hidden")
	}
	if r.Truncated {
		t.Error("small listing must not be truncated")
	}
}

func TestHandleList_TruncatedWhenMaxExceeded(t *testing.T) {
	dir := t.TempDir()
	// 5 directories, max=3 → truncated=true.
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		if err := os.Mkdir(filepath.Join(dir, n), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	c := &controller{cfg: Config{MaxEntries: 3}}
	resp, _ := c.handleList(nil, listReq{Path: dir})
	r := resp.(listResponse)
	if !r.Truncated {
		t.Error("truncated flag must be set when entries exceed max")
	}
	if len(r.Entries) != 3 {
		t.Errorf("entries: want 3, got %d", len(r.Entries))
	}
}

func TestHandleList_SkipsFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "afile.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &controller{cfg: Config{MaxEntries: 50}}
	resp, _ := c.handleList(nil, listReq{Path: dir})
	r := resp.(listResponse)
	for _, e := range r.Entries {
		if e.Name == "afile.txt" {
			t.Error("regular file must be excluded from entries")
		}
	}
	if len(r.Entries) != 1 || r.Entries[0].Name != "subdir" {
		t.Errorf("entries: want only subdir, got %+v", r.Entries)
	}
}

func TestHandleCreateDirectory_HappyPath(t *testing.T) {
	dir := t.TempDir()
	c := &controller{cfg: Config{MaxEntries: 50}}
	resp, rpcErr := c.handleCreateDirectory(nil, createDirectoryReq{Path: dir, Name: "new"})
	if rpcErr != nil {
		t.Fatalf("createDirectory happy: unexpected rpcErr: %+v", rpcErr)
	}
	r, ok := resp.(createDirectoryResponse)
	if !ok {
		t.Fatalf("response type: want createDirectoryResponse, got %T", resp)
	}
	want := filepath.Join(dir, "new")
	if r.Path != want {
		t.Errorf("response.Path: want %q, got %q", want, r.Path)
	}
	info, err := os.Stat(want)
	if err != nil {
		t.Fatalf("created dir not on disk: %v", err)
	}
	if !info.IsDir() {
		t.Errorf("created path is not a directory: %v", info)
	}
}

func TestHandleCreateDirectory_MissingParentOrName(t *testing.T) {
	c := &controller{cfg: Config{MaxEntries: 50}}
	cases := []createDirectoryReq{
		{Path: "", Name: "x"},
		{Path: "/tmp", Name: ""},
	}
	for _, req := range cases {
		_, err := c.handleCreateDirectory(nil, req)
		if err == nil {
			t.Errorf("req %+v must reject with rpcErr", req)
			continue
		}
		if err.Code != codeCreateFail {
			t.Errorf("code: want %q, got %q", codeCreateFail, err.Code)
		}
	}
}

func TestHandleCreateDirectory_RejectsNonFullyQualifiedParent(t *testing.T) {
	c := &controller{cfg: Config{MaxEntries: 50}}
	_, err := c.handleCreateDirectory(nil, createDirectoryReq{Path: "relative", Name: "child"})
	if err == nil || err.Code != codeCreateFail {
		t.Fatalf("non-fully-qualified parent must reject codeCreateFail; got %+v", err)
	}
}

func TestHandleCreateDirectory_RejectsInvalidSegment(t *testing.T) {
	dir := t.TempDir()
	c := &controller{cfg: Config{MaxEntries: 50}}
	cases := []string{"a/b", "a\\b", "..", "."}
	for _, name := range cases {
		_, err := c.handleCreateDirectory(nil, createDirectoryReq{Path: dir, Name: name})
		if err == nil {
			t.Errorf("invalid segment %q must reject", name)
			continue
		}
		if err.Code != codeCreateFail {
			t.Errorf("code for %q: want %q, got %q", name, codeCreateFail, err.Code)
		}
	}
}

func TestHandleCreateDirectory_AlreadyExists(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "existing"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &controller{cfg: Config{MaxEntries: 50}}
	_, err := c.handleCreateDirectory(nil, createDirectoryReq{Path: dir, Name: "existing"})
	if err == nil {
		t.Fatal("duplicate create must reject with rpcErr")
	}
	if err.Code != codeExists {
		t.Errorf("code: want %q, got %q", codeExists, err.Code)
	}
}

func TestHandlePick_GracefulNull(t *testing.T) {
	c := &controller{cfg: Config{MaxEntries: 50}}
	resp, rpcErr := c.handlePick(nil, pickReq{})
	if rpcErr != nil {
		t.Fatalf("handlePick must not error: %+v", rpcErr)
	}
	if resp != nil {
		t.Errorf("handlePick must return null (nil) for graceful-degrade, got %T %v", resp, resp)
	}
}

func TestUnavailablef_OmitsEmptyPath(t *testing.T) {
	err := unavailablef(codeUnreadable, "", "no path")
	if err == nil {
		t.Fatal("unavailablef must not return nil")
	}
	if err.Code != codeUnreadable {
		t.Errorf("code: want %q, got %q", codeUnreadable, err.Code)
	}
	// Details must be the empty-object form (NOT null) per dsh zod
	// contract: `details` is required and must be an object. When the
	// helper is called with an empty path, it must serialize as `{}`.
	if string(err.Details) != "{}" {
		t.Errorf("details: want {} for empty path, got %q", string(err.Details))
	}
}

func TestUnavailablef_PopulatesDetailsPath(t *testing.T) {
	err := unavailablef(codeCreateFail, "/some/path", "boom")
	if err.Code != codeCreateFail {
		t.Errorf("code: want %q, got %q", codeCreateFail, err.Code)
	}
	want := `{"path":"/some/path"}`
	if string(err.Details) != want {
		t.Errorf("details: want %s, got %s", want, string(err.Details))
	}
}

func TestUserHome_FallbackOnEmptyOrError(t *testing.T) {
	if h := userHome(); h == "" {
		t.Error("userHome returned empty in test env")
	}
}

func TestReadDirBounded_SkipsNonDirectories(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skip.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, truncated, err := readDirBounded(dir, 50)
	if err != nil {
		t.Fatalf("readDirBounded: %v", err)
	}
	if truncated {
		t.Error("small listing must not be truncated")
	}
	for _, e := range entries {
		if e.Name == "skip.txt" {
			t.Error("files must be skipped by readDirBounded")
		}
	}
}
