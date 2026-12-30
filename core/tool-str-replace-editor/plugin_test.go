// Phase 2 tests for tool-str-replace-editor. Each test installs a
// fake fsAPI + sandboxPolicy via the test_export helpers, drives
// one of the four commands, and asserts the wire value + error
// shape (dsh parity: error.code field is the dsh verbatim string).
package toolstrreplaceeditor_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go-harness/util/losslessjson"

	toolstrreplaceeditor "go-harness/core/tool-str-replace-editor"
)

// mockFS is the test fake for the fsAPI subset. Single-file in-
// memory store keyed by path; directories are inferred from path
// suffix matching "/".
type mockFS struct {
	files map[string]string
	dirs  map[string][]toolstrreplaceeditor.FsEntryForTest
}

func newMockFS() *mockFS {
	return &mockFS{files: map[string]string{}, dirs: map[string][]toolstrreplaceeditor.FsEntryForTest{}}
}

func (m *mockFS) Stat(p string) (toolstrreplaceeditor.FsStatForTest, error) {
	if _, ok := m.files[p]; ok {
		return toolstrreplaceeditor.FsStatForTest{IsDir: false}, nil
	}
	if _, ok := m.dirs[p]; ok {
		return toolstrreplaceeditor.FsStatForTest{IsDir: true}, nil
	}
	return toolstrreplaceeditor.FsStatForTest{}, errors.New("fs: not found")
}
func (m *mockFS) Read(p string) (string, error) {
	if v, ok := m.files[p]; ok {
		return v, nil
	}
	return "", errors.New("fs: not found")
}
func (m *mockFS) Write(p, content string) error {
	delete(m.dirs, p)
	m.files[p] = content
	return nil
}
func (m *mockFS) List(p string, _ int) ([]toolstrreplaceeditor.FsEntryForTest, error) {
	if e, ok := m.dirs[p]; ok {
		return e, nil
	}
	return nil, errors.New("fs: not found")
}

// TestLoaderAndKeysPinned.
func TestLoaderAndKeysPinned(t *testing.T) {
	if toolstrreplaceeditor.LoaderName != "tool-str-replace-editor" {
		t.Fatalf("LoaderName drift: %q", toolstrreplaceeditor.LoaderName)
	}
	if toolstrreplaceeditor.DefaultMaxOutputChars != 16000 {
		t.Fatalf("DefaultMaxOutputChars drift: %d", toolstrreplaceeditor.DefaultMaxOutputChars)
	}
}

// TestView_FileNumberedLines: view of a file emits one-based line
// numbers with tab separator (dsh parity).
func TestView_FileNumberedLines(t *testing.T) {
	mfs := newMockFS()
	mfs.files["/repo/a.txt"] = "alpha\nbeta\ngamma"
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)

	got, err := toolstrreplaceeditor.RunForTest(
		map[string]any{"command": "view", "path": "/repo/a.txt"},
	)
	if err != nil {
		t.Fatalf("view: %v", err)
	}
	m, _ := got.(map[string]any)
	text, _ := m["text"].(string)
	for _, want := range []string{"1\talpha", "2\tbeta", "3\tgamma"} {
		if !strings.Contains(text, want) {
			t.Fatalf("view text missing %q; got %q", want, text)
		}
	}
}

// TestView_RangeOneBasedSlicing.
func TestView_RangeOneBasedSlicing(t *testing.T) {
	mfs := newMockFS()
	mfs.files["/repo/a.txt"] = "a\nb\nc\nd\ne"
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)

	got, err := toolstrreplaceeditor.RunForTest(map[string]any{
		"command":    "view",
		"path":       "/repo/a.txt",
		"view_range": []any{2, 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	text, _ := got.(map[string]any)["text"].(string)
	if strings.Contains(text, "1\ta") {
		t.Fatalf("view range [2,4] must skip line 1; got %q", text)
	}
	if !strings.Contains(text, "2\tb") || !strings.Contains(text, "4\td") {
		t.Fatalf("view range missing expected lines; got %q", text)
	}
}

// TestView_Directory_TwoLevelListing: dotfiles + node_modules filtered.
func TestView_Directory_TwoLevelListing(t *testing.T) {
	mfs := newMockFS()
	mfs.dirs["/repo"] = []toolstrreplaceeditor.FsEntryForTest{
		{Name: "src", Dir: true},
		{Name: "README.md", Dir: false},
		{Name: ".git", Dir: true},
		{Name: "node_modules", Dir: true},
		{Name: "build", Dir: false},
	}
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)

	got, err := toolstrreplaceeditor.RunForTest(map[string]any{
		"command": "view", "path": "/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	text, _ := got.(map[string]any)["text"].(string)
	for _, must := range []string{"src", "README.md", "build"} {
		if !strings.Contains(text, must) {
			t.Fatalf("directory view missing %q; got %q", must, text)
		}
	}
	for _, banned := range []string{".git", "node_modules"} {
		if strings.Contains(text, banned) {
			t.Fatalf("directory view should filter %q; got %q", banned, text)
		}
	}
}

// TestCreate_WritesNewFile.
func TestCreate_WritesNewFile(t *testing.T) {
	mfs := newMockFS()
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)

	got, err := toolstrreplaceeditor.RunForTest(map[string]any{
		"command":   "create",
		"path":      "/repo/new.md",
		"file_text": "hello\n",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got, ok := got.(map[string]any)["created"].(bool); !ok || !got {
		t.Fatalf("create did not return created=true; got %+v", got)
	}
	if mfs.files["/repo/new.md"] != "hello\n" {
		t.Fatalf("create did not write file content; got %q", mfs.files["/repo/new.md"])
	}
}

// TestStrReplace_UniqueMatch_Succeeds.
func TestStrReplace_UniqueMatch_Succeeds(t *testing.T) {
	mfs := newMockFS()
	mfs.files["/repo/a.txt"] = "alpha\nbeta\ngamma"
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)

	got, err := toolstrreplaceeditor.RunForTest(map[string]any{
		"command": "str_replace",
		"path":    "/repo/a.txt",
		"old_str": "beta",
		"new_str": "BETA",
	})
	if err != nil {
		t.Fatalf("str_replace: %v", err)
	}
	if got, ok := got.(map[string]any)["replaced"].(int); !ok || got != 1 {
		t.Fatalf("replaced = %v, want 1", got)
	}
	if !strings.Contains(mfs.files["/repo/a.txt"], "BETA") || strings.Contains(mfs.files["/repo/a.txt"], "beta") {
		t.Fatalf("replacement did not apply; got %q", mfs.files["/repo/a.txt"])
	}
}

// TestStrReplace_ZeroMatches_NotFoundError.
func TestStrReplace_ZeroMatches_NotFoundError(t *testing.T) {
	mfs := newMockFS()
	mfs.files["/repo/a.txt"] = "alpha"
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)

	_, err := toolstrreplaceeditor.RunForTest(map[string]any{
		"command": "str_replace",
		"path":    "/repo/a.txt",
		"old_str": "absent",
		"new_str": "X",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "FS_EDIT_NOT_FOUND") {
		t.Fatalf("error should carry FS_EDIT_NOT_FOUND code; got %v", err)
	}
}

// TestStrReplace_AmbiguousMatch_ReportsLineNumbers.
func TestStrReplace_AmbiguousMatch_ReportsLineNumbers(t *testing.T) {
	mfs := newMockFS()
	mfs.files["/repo/a.txt"] = "x\nx\nx" // three matches on lines 1, 2, 3
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)

	_, err := toolstrreplaceeditor.RunForTest(map[string]any{
		"command": "str_replace",
		"path":    "/repo/a.txt",
		"old_str": "x",
		"new_str": "X",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "FS_AMBIGUOUS_EDIT") {
		t.Fatalf("error should carry FS_AMBIGUOUS_EDIT; got %v", err)
	}
	for _, want := range []string{"1", "2", "3"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("ambiguous error should list line number %s; got %v", want, err)
		}
	}
}

// TestStrReplace_Deletion_NullNewStr.
func TestStrReplace_Deletion_NullNewStr(t *testing.T) {
	mfs := newMockFS()
	mfs.files["/repo/a.txt"] = "alpha\nbeta\ngamma"
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)

	got, err := toolstrreplaceeditor.RunForTest(map[string]any{
		"command": "str_replace",
		"path":    "/repo/a.txt",
		"old_str": "beta\n",
		// new_str intentionally absent
	})
	if err != nil {
		t.Fatalf("str_replace (deletion): %v", err)
	}
	if mfs.files["/repo/a.txt"] != "alpha\ngamma" {
		t.Fatalf("deletion did not strip the line; got %q", mfs.files["/repo/a.txt"])
	}
	if got, ok := got.(map[string]any)["deletion"].(bool); !ok || !got {
		t.Fatalf("deletion flag should be true; got %+v", got)
	}
}

// TestInsert_AtBoundary: insert at 0 prepends; at len appends.
func TestInsert_AtBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		content  string
		insertAt int
		newStr   string
		want     string
	}{
		{"zero-prepend", "a\nb", 0, "Z\n", "Z\na\nb"},
		{"len-append", "a\nb", 2, "Z\n", "a\nb\nZ"},
		{"middle", "a\nb\nc", 1, "Z\n", "a\nZ\nb\nc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mfs := newMockFS()
			mfs.files["/repo/a.txt"] = tc.content
			toolstrreplaceeditor.SetTestFS(mfs, true)
			defer toolstrreplaceeditor.SetTestFS(nil, false)
			_, err := toolstrreplaceeditor.RunForTest(map[string]any{
				"command":     "insert",
				"path":        "/repo/a.txt",
				"insert_line": tc.insertAt,
				"new_str":     tc.newStr,
			})
			if err != nil {
				t.Fatalf("insert: %v", err)
			}
			if mfs.files["/repo/a.txt"] != tc.want {
				t.Fatalf("insert at %d produced %q; want %q", tc.insertAt, mfs.files["/repo/a.txt"], tc.want)
			}
		})
	}
}

// TestInsert_OutOfRange_Errors.
func TestInsert_OutOfRange_Errors(t *testing.T) {
	mfs := newMockFS()
	mfs.files["/repo/a.txt"] = "a\nb\nc"
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)

	_, err := toolstrreplaceeditor.RunForTest(map[string]any{
		"command":     "insert",
		"path":        "/repo/a.txt",
		"insert_line": 4, // out of range (len=3 → valid max=3)
		"new_str":     "X",
	})
	if err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("expected out-of-range error; got %v", err)
	}
}

// TestMutationPolicy_ReadOnlyDenies: policy set to read-only →
// str_replace / create / insert all fail with FS_SANDBOX_DENIED.
func TestMutationPolicy_ReadOnlyDenies(t *testing.T) {
	for _, cmd := range []string{"create", "str_replace", "insert"} {
		t.Run(cmd, func(t *testing.T) {
			mfs := newMockFS()
			mfs.files["/repo/a.txt"] = "alpha"
			toolstrreplaceeditor.SetTestFS(mfs, true)
			defer toolstrreplaceeditor.SetTestFS(nil, false)
			pol := toolstrreplaceeditor.NewSandboxPolicyForTest("read-only")
			toolstrreplaceeditor.SetTestPolicy(pol, true)
			defer toolstrreplaceeditor.SetTestPolicy(nil, false)
			args := map[string]any{"command": cmd, "path": "/repo/a.txt"}
			switch cmd {
			case "create":
				args["file_text"] = "X"
			case "str_replace":
				args["old_str"] = "alpha"
				args["new_str"] = "X"
			case "insert":
				args["insert_line"] = 0
				args["new_str"] = "X"
			}
			_, err := toolstrreplaceeditor.RunForTest(args)
			if err == nil {
				t.Fatal("expected error under read-only")
			}
			if !strings.Contains(err.Error(), "FS_SANDBOX_DENIED") {
				t.Fatalf("error should carry FS_SANDBOX_DENIED; got %v", err)
			}
		})
	}
}

// TestMutationPolicy_WorkspaceWriteAllows: workspace-write mode
// permits all three mutations.
func TestMutationPolicy_WorkspaceWriteAllows(t *testing.T) {
	mfs := newMockFS()
	mfs.files["/repo/a.txt"] = "alpha"
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)
	pol := toolstrreplaceeditor.NewSandboxPolicyForTest("workspace-write")
	toolstrreplaceeditor.SetTestPolicy(pol, true)
	defer toolstrreplaceeditor.SetTestPolicy(nil, false)

	if _, err := toolstrreplaceeditor.RunForTest(map[string]any{
		"command": "str_replace", "path": "/repo/a.txt",
		"old_str": "alpha", "new_str": "alpha2",
	}); err != nil {
		t.Fatalf("workspace-write should allow str_replace; got %v", err)
	}
	if mfs.files["/repo/a.txt"] != "alpha2" {
		t.Fatalf("str_replace did not apply under workspace-write; got %q", mfs.files["/repo/a.txt"])
	}
}

// TestRender_Text: Render produces a single text block for view's
// text field.
func TestRender_Text(t *testing.T) {
	got, err := toolstrreplaceeditor.RenderForTest(losslessjson.Value(map[string]any{
		"text": "alpha\nbeta",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("Render produced %d blocks; want 1", len(got))
	}
	if got[0].Text != "alpha\nbeta" {
		t.Fatalf("Render text = %q", got[0].Text)
	}
}

// TestRender_Structured: non-text value maps to a one-line
// summary (create/str_replace/insert).
func TestRender_Structured(t *testing.T) {
	cases := []struct {
		name  string
		value map[string]any
		want  string
	}{
		{"created", map[string]any{"path": "/repo/a.txt", "created": true, "bytes": 5}, "created /repo/a.txt (5 bytes)"},
		{"replaced", map[string]any{"path": "/repo/a.txt", "replaced": 1}, "replaced 1 occurrence(s) in /repo/a.txt"},
		{"inserted", map[string]any{"path": "/repo/a.txt", "inserted_at": 2, "inserted": 3}, "inserted 3 line(s) at index 2 in /repo/a.txt"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := toolstrreplaceeditor.RenderForTest(losslessjson.Value(c.value))
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 {
				t.Fatalf("Render produced %d blocks; want 1", len(got))
			}
			if got[0].Text != c.want {
				t.Fatalf("Render text = %q; want %q", got[0].Text, c.want)
			}
		})
	}
}

// TestRunCommand_UnknownCommand: bogus command value fails before
// touching fs.
func TestRunCommand_UnknownCommand(t *testing.T) {
	mfs := newMockFS()
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)
	_, err := toolstrreplaceeditor.RunForTest(map[string]any{
		"command": "bogus", "path": "/repo/a.txt",
	})
	if err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("expected unknown-command error; got %v", err)
	}
}

// TestRunCommand_MissingCommand.
func TestRunCommand_MissingCommand(t *testing.T) {
	mfs := newMockFS()
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)
	_, err := toolstrreplaceeditor.RunForTest(map[string]any{"path": "/repo/a.txt"})
	if err == nil || !strings.Contains(err.Error(), "command is required") {
		t.Fatalf("expected command-required error; got %v", err)
	}
}

// TestRunCommand_MissingPath.
func TestRunCommand_MissingPath(t *testing.T) {
	mfs := newMockFS()
	toolstrreplaceeditor.SetTestFS(mfs, true)
	defer toolstrreplaceeditor.SetTestFS(nil, false)
	_, err := toolstrreplaceeditor.RunForTest(map[string]any{"command": "view"})
	if err == nil || !strings.Contains(err.Error(), "path is required") {
		t.Fatalf("expected path-required error; got %v", err)
	}
}

// TestPlugin_AppliesAndRegisters: cordis wiring end-to-end.
func TestPlugin_AppliesAndRegisters(t *testing.T) {
	if err := toolstrreplaceeditor.ApplyForTest(); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	// (Phase 2 doesn't tear down ApplyForTest cleanly between runs;
	// the live plugin instance is left in place — that's fine for
	// the one-time boot test.)
	_ = context.Background()
}
