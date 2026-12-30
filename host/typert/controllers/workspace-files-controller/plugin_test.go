package workspacefilescontroller_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/fs"
	sandboxpolicy "go-harness/core/sandbox-policy"
	"go-harness/core/session"
	sessionpersistence "go-harness/core/session-persistence"
	"go-harness/core/storage"
	workspacefilescontroller "go-harness/host/typert/controllers/workspace-files-controller"
	gateway "go-harness/host/typert/gateway"
)

// newHarness boots a fresh cordis context with the workspace-files-
// controller mounted, plus the dependencies it reads at Apply time:
// fs.Local, session.Store, session-persistence.Store, sandboxPolicy.
func newHarness(t *testing.T) (*gateway.Gateway, string) {
	t.Helper()
	root := t.TempDir()
	// Workspace tree:
	//   README.md
	//   notes/todo.txt
	//   images/pixel.png
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# hello\nline two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes", "todo.txt"), []byte("a\nb\nc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 1x1 transparent PNG bytes.
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=")
	if err := os.WriteFile(filepath.Join(root, "images", "pixel.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatal(err)
	}
	st := storage.NewStore(t.TempDir())
	if _, err := ctx.Provide("storage", st, nil); err != nil {
		t.Fatal(err)
	}
	pst := sessionpersistence.NewStore(ctx, t.TempDir())
	if _, err := ctx.Provide("sessionPersistence", pst, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("fs", fs.NewLocal(root), nil); err != nil {
		t.Fatal(err)
	}
	policy := sandboxpolicy.NewPolicy(ctx, store)
	policy.SetWorkspaceRoot(root)
	if _, err := ctx.Provide("sandboxPolicy", policy, nil); err != nil {
		t.Fatal(err)
	}
	// Build a gateway directly (we don't need the http transport for
	// the unit test — the controller just calls RegisterTyped which
	// populates the in-process methods map).
	gw := gateway.NewForTest(ctx)
	if _, err := ctx.Provide("typertGateway", gw, nil); err != nil {
		t.Fatal(err)
	}
	// Mount workspace-files-controller through the loader so the
	// plugin's Apply runs against the fully wired context.
	plugin, ok := loader.Resolve(workspacefilescontroller.LoaderName)
	if !ok {
		t.Fatal("workspace-files-controller not registered with loader")
	}
	if err := plugin.Apply(ctx, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	// Drop a session with header cwd = root so resolveScope hits the
	// live branch first.
	sess := session.FromLog(session.Header{Version: 0, ID: "sess-test", CreatedAt: 1, Cwd: root}, nil)
	store.Restore(sess)
	// sandboxPolicy.WorkspaceRoot already pointed at root.

	t.Cleanup(func() { _ = ctx.Dispose() })
	return gw, root
}

// call invokes one unary workspaceFiles.* RPC by JSON-encoding the
// request body the same way the HTTP transport does (top-level
// fields) and returns the parsed value or error envelope.
func call(t *testing.T, gw *gateway.Gateway, method string, body any) (json.RawMessage, *gateway.RpcError) {
	t.Helper()
	raw, _ := json.Marshal(body)
	h, ok := gw.LookupHandler(method)
	if !ok {
		t.Fatalf("no handler for %s", method)
	}
	val, rpcErr := h(nil, raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	// The handler returns a typed struct (WorkspaceFileStat /
	// WorkspaceFileText / etc.); re-marshal it so the assertions
	// below can decode against the wire shape.
	return gateway.EncodeValue(val), nil
}

func TestStat_OK(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "workspaceFiles.stat", map[string]any{
		"workspaceFileScopeId": "sess-test",
		"path":                 "README.md",
	})
	if rpcErr != nil {
		t.Fatalf("stat: %+v", rpcErr)
	}
	var out WorkspaceFileStatWire
	if err := json.Unmarshal(val, &out); err != nil {
		t.Fatalf("decode: %v body=%s", err, val)
	}
	if !strings.HasSuffix(out.AbsolutePath, "README.md") {
		t.Fatalf("absolutePath = %q", out.AbsolutePath)
	}
	if out.Version == "" {
		t.Fatalf("version empty")
	}
	if out.Bytes == nil || *out.Bytes == 0 {
		t.Fatalf("bytes = %+v", out.Bytes)
	}
}

func TestStat_NotFound(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "workspaceFiles.stat", map[string]any{
		"workspaceFileScopeId": "sess-test",
		"path":                 "missing.md",
	})
	if rpcErr == nil || rpcErr.Code != "workspace-file/not-found" {
		t.Fatalf("expected workspace-file/not-found, got %+v", rpcErr)
	}
}

func TestStat_NotRegularFile(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "workspaceFiles.stat", map[string]any{
		"workspaceFileScopeId": "sess-test",
		"path":                 "notes",
	})
	if rpcErr == nil || rpcErr.Code != "workspace-file/not-regular-file" {
		t.Fatalf("expected workspace-file/not-regular-file, got %+v", rpcErr)
	}
}

func TestRead_FirstPage(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "workspaceFiles.read", map[string]any{
		"workspaceFileScopeId": "sess-test",
		"path":                 "README.md",
	})
	if rpcErr != nil {
		t.Fatalf("read: %+v", rpcErr)
	}
	var out WorkspaceFileTextWire
	if err := json.Unmarshal(val, &out); err != nil {
		t.Fatalf("decode: %v body=%s", err, val)
	}
	if out.Offset != 1 {
		t.Fatalf("offset = %d, want 1", out.Offset)
	}
	if !strings.Contains(out.Text, "hello") || !strings.Contains(out.Text, "line two") {
		t.Fatalf("text = %q", out.Text)
	}
	if out.Lines < 1 {
		t.Fatalf("lines = %d", out.Lines)
	}
}

func TestRead_WithRange(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "workspaceFiles.read", map[string]any{
		"workspaceFileScopeId": "sess-test",
		"path":                 "notes/todo.txt",
		"range":                map[string]any{"offset": 2, "limit": 1},
	})
	if rpcErr != nil {
		t.Fatalf("read: %+v", rpcErr)
	}
	var out WorkspaceFileTextWire
	_ = json.Unmarshal(val, &out)
	if !strings.Contains(out.Text, "b\n") || strings.Contains(out.Text, "a\n") {
		t.Fatalf("range text = %q", out.Text)
	}
	if out.Lines != 1 {
		t.Fatalf("lines = %d, want 1", out.Lines)
	}
}

func TestReadAll_Base64(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "workspaceFiles.readAll", map[string]any{
		"workspaceFileScopeId": "sess-test",
		"path":                 "images/pixel.png",
	})
	if rpcErr != nil {
		t.Fatalf("readAll: %+v", rpcErr)
	}
	var out WorkspaceFileBytesWire
	_ = json.Unmarshal(val, &out)
	if !out.Eof || out.Offset != 0 {
		t.Fatalf("readAll meta = %+v", out)
	}
	raw, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		t.Fatalf("base64: %v", err)
	}
	if len(raw) < 8 || string(raw[:8]) != "\x89PNG\r\n\x1a\n" {
		t.Fatalf("bytes not a PNG: %x", raw[:8])
	}
}

func TestList_OK(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "workspaceFiles.list", map[string]any{
		"workspaceFileScopeId": "sess-test",
		"path":                 ".",
	})
	if rpcErr != nil {
		t.Fatalf("list: %+v", rpcErr)
	}
	var out WorkspaceDirectoryListingWire
	_ = json.Unmarshal(val, &out)
	if len(out.Entries) == 0 {
		t.Fatalf("entries empty")
	}
	want := map[string]bool{"README.md": false, "notes": false, "images": false}
	for _, e := range out.Entries {
		if _, ok := want[e.Name]; ok {
			want[e.Name] = true
		}
	}
	for n, seen := range want {
		if !seen {
			t.Fatalf("missing entry %q in %+v", n, out.Entries)
		}
	}
}

func TestList_OutsideWorkspace(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "workspaceFiles.list", map[string]any{
		"workspaceFileScopeId": "sess-test",
		"path":                 "../",
	})
	if rpcErr == nil || rpcErr.Code != "workspace-file/outside-workspace" {
		t.Fatalf("expected outside-workspace, got %+v", rpcErr)
	}
}

// --- wire types for assertion (mirror dsh src/types.ts) -------------------

type WorkspaceFileStatWire struct {
	AbsolutePath string `json:"absolutePath"`
	Version      string `json:"version"`
	Bytes        *int64 `json:"bytes,omitempty"`
}

type WorkspaceFileTextWire struct {
	WorkspaceFileStatWire
	Offset int    `json:"offset"`
	Text   string `json:"text"`
	Lines  int    `json:"lines"`
	Eof    bool   `json:"eof"`
}

type WorkspaceFileBytesWire struct {
	WorkspaceFileStatWire
	Offset int    `json:"offset"`
	Data   string `json:"data"`
	Eof    bool   `json:"eof"`
}

type WorkspaceDirectoryListingWire struct {
	Path      string                  `json:"path"`
	Entries   []WorkspaceDirEntryWire `json:"entries"`
	Truncated bool                    `json:"truncated"`
}

type WorkspaceDirEntryWire struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Size *int64 `json:"size,omitempty"`
}

// TestChanges_Stream_ReadyThenChange drives the workspaceFiles/changes
// stream handler in-process: opens the stream, asserts the baseline
// {kind:"ready"} frame lands, then emits fs/observed for a target
// inside the workspace root and asserts the {kind:"change"} frame
// arrives with the absolute path + version.
//
// This is the regression test for the dev-harness live-verification
// step that backed commit 1999e30 — confirms the cordis.On listener
// + containment filter + per-call disposal actually fire.
// dsh 0.1.7 workspaceFiles.changes(scope, path): a bare `ready` frame, then
// a `change` frame for the watched target itself whenever it — or, for a
// directory, anything under it — is observed. The frame is the bare
// WorkspaceFileWatchFrame; the gateway adds the item envelope (the old
// handler wrapped it a second time and the client never saw `kind`).
func TestChanges_Stream_ReadyThenChange(t *testing.T) {
	gw, root, ctx := streamHarnessWithCtx(t)
	h, ok := gw.LookupStream("workspaceFiles/changes")
	if !ok {
		t.Fatal("workspaceFiles/changes stream not registered")
	}
	payload, _ := json.Marshal(map[string]any{"args": map[string]any{"workspaceFileScopeId": "sess-test", "path": "notes"}})
	abort := make(chan struct{})
	frames := make(chan any, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h(payload, abort, func(v any) error { frames <- v; return nil })
	}()
	defer func() {
		close(abort)
		<-done
	}()
	next := func() workspacefilescontroller.WorkspaceFileWatchFrame {
		t.Helper()
		select {
		case fr := <-frames:
			f, ok := fr.(workspacefilescontroller.WorkspaceFileWatchFrame)
			if !ok {
				t.Fatalf("frame type %T, want a bare WorkspaceFileWatchFrame", fr)
			}
			return f
		case <-time.After(2 * time.Second):
			t.Fatal("timeout waiting for a frame")
		}
		return workspacefilescontroller.WorkspaceFileWatchFrame{}
	}
	if f := next(); f.Kind != "ready" {
		t.Fatalf("first frame = %+v, want ready", f)
	}
	emit := func(rel string) {
		cordis.Emit(ctx, fs.Observed, fs.ObservedPayload{
			Target:      fs.FsTarget{TargetKey: filepath.Join(root, rel), DisplayPath: rel},
			Observation: fs.FsObservation{Kind: fs.ObservationPresent, Version: "1:1"},
		})
	}
	// Outside the watched directory: nothing.
	emit("README.md")
	// Inside it: a change for the watched directory itself.
	emit(filepath.Join("notes", "todo.txt"))
	f := next()
	if f.Kind != "change" || f.Change == nil || f.Change.AbsolutePath != filepath.Join(root, "notes") || f.Change.Version == "" {
		t.Fatalf("change frame = %+v (change %+v), want the notes directory with its version", f, f.Change)
	}
	select {
	case extra := <-frames:
		t.Fatalf("unexpected extra frame %+v", extra)
	default:
	}
}

// streamHarnessWithCtx is newHarness but returns the cordis ctx
// (needed by the changes-stream test to emit fs/observed).
func streamHarnessWithCtx(t *testing.T) (*gateway.Gateway, string, *cordis.Context) {
	t.Helper()
	root := t.TempDir()
	// Same fixture as newHarness.
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes", "todo.txt"), []byte("a\nb\nc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=")
	if err := os.WriteFile(filepath.Join(root, "images", "pixel.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatal(err)
	}
	st := storage.NewStore(t.TempDir())
	if _, err := ctx.Provide("storage", st, nil); err != nil {
		t.Fatal(err)
	}
	pst := sessionpersistence.NewStore(ctx, t.TempDir())
	if _, err := ctx.Provide("sessionPersistence", pst, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("fs", fs.NewLocal(root), nil); err != nil {
		t.Fatal(err)
	}
	policy := sandboxpolicy.NewPolicy(ctx, store)
	policy.SetWorkspaceRoot(root)
	if _, err := ctx.Provide("sandboxPolicy", policy, nil); err != nil {
		t.Fatal(err)
	}
	gw := gateway.NewForTest(ctx)
	if _, err := ctx.Provide("typertGateway", gw, nil); err != nil {
		t.Fatal(err)
	}
	plugin, ok := loader.Resolve(workspacefilescontroller.LoaderName)
	if !ok {
		t.Fatal("workspace-files-controller not registered with loader")
	}
	if err := plugin.Apply(ctx, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	sess := session.FromLog(session.Header{Version: 0, ID: "sess-test", CreatedAt: 1, Cwd: root}, nil)
	store.Restore(sess)

	t.Cleanup(func() { _ = ctx.Dispose() })
	return gw, root, ctx
}

var _ = fmt.Sprintf

// readBytesRaw calls workspaceFiles.readBytes with the dsh 0.1.7 envelope
// {args: {workspaceFileScopeId, path, options}} and returns the binary
// result.
func readBytesRaw(t *testing.T, gw *gateway.Gateway, path string, options map[string]any) (gateway.BinaryResult, *gateway.RpcError) {
	t.Helper()
	args := map[string]any{"workspaceFileScopeId": "sess-test", "path": path}
	if options != nil {
		args["options"] = options
	}
	raw, _ := json.Marshal(map[string]any{"args": args})
	h, _ := gw.LookupHandler("workspaceFiles.readBytes")
	val, rpcErr := h(nil, raw)
	if rpcErr != nil {
		return gateway.BinaryResult{}, rpcErr
	}
	br, ok := val.(gateway.BinaryResult)
	if !ok {
		t.Fatalf("readBytes returned %T, want gateway.BinaryResult", val)
	}
	return br, nil
}

// dsh 0.1.7 readBytes: bytes ride a multipart attachment at `data` (value
// null), a range reads {offset, length}, no range reads the whole file.
func TestReadBytes_BinaryWholeAndRange(t *testing.T) {
	gw, root := newHarness(t)
	png, _ := os.ReadFile(filepath.Join(root, "images", "pixel.png"))

	whole, rpcErr := readBytesRaw(t, gw, "images/pixel.png", map[string]any{})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(whole.Attachments) != 1 || whole.Attachments[0].Path[0] != "data" || string(whole.Attachments[0].Bytes) != string(png) {
		t.Fatalf("whole-file attachment = %+v", whole.Attachments)
	}
	var meta map[string]any
	_ = json.Unmarshal(gateway.EncodeValue(whole.Value), &meta)
	if meta["data"] != nil || meta["offset"] != float64(0) || meta["eof"] != true {
		t.Fatalf("whole-file metadata = %v", meta)
	}

	part, rpcErr := readBytesRaw(t, gw, "README.md", map[string]any{"range": map[string]any{"offset": 2, "length": 5}})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if got := string(part.Attachments[0].Bytes); got != "hello" {
		t.Fatalf("range bytes = %q, want the requested 5-byte window", got)
	}
	_ = json.Unmarshal(gateway.EncodeValue(part.Value), &meta)
	if meta["offset"] != float64(2) || meta["eof"] != false {
		t.Fatalf("range metadata = %v", meta)
	}
}

func TestReadBytes_BaseFileAndRejections(t *testing.T) {
	gw, _ := newHarness(t)
	rel, rpcErr := readBytesRaw(t, gw, "../README.md", map[string]any{"baseFile": "notes/todo.txt"})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !strings.HasPrefix(string(rel.Attachments[0].Bytes), "# hello") {
		t.Fatalf("baseFile-relative read = %q", rel.Attachments[0].Bytes)
	}
	for _, p := range []string{"/etc/passwd", "file:x", ""} {
		if _, rpcErr := readBytesRaw(t, gw, p, map[string]any{"baseFile": "notes/todo.txt"}); rpcErr == nil {
			t.Fatalf("relative path %q accepted with baseFile", p)
		}
	}
	if _, rpcErr := readBytesRaw(t, gw, "README.md", map[string]any{"range": map[string]any{"length": 1 << 40}}); rpcErr == nil || rpcErr.Code != "workspace-file/too-large" {
		t.Fatalf("over-cap length err = %+v", rpcErr)
	}
	if _, rpcErr := readBytesRaw(t, gw, "README.md", map[string]any{"range": map[string]any{"length": 0}}); rpcErr == nil {
		t.Fatal("zero length accepted")
	}
}
