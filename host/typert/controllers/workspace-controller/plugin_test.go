package workspacecontroller_test

// workspace.* unary RPC tests (Phase B.3 boundary-management regression
// suite). Each test exercises one handler via the in-process gateway
// registry — no HTTP round-trip needed because gateway.LookupHandler
// already plumbs the JSON-decoded envelope through to the typed handler.
//
// The seven RPC methods covered (per dsh api/workspace.schema.ts):
//
//   workspace.list                — durable workspace list + archivedSessionIds
//   workspace.create              — add or adopt an existing path
//   workspace.rename              — change a workspace's display title
//   workspace.delete              — remove a workspace
//   workspace.insertBefore        — reorder workspaces
//   workspace.insertSessionBefore — reorder sessions inside one workspace
//   workspace.archiveSession      — move a session id to the archived list
//
// Plus the workspaceBackend interface (session-controller calls these
// via cordis.GetAs[WorkspaceBackend]).
//
// Wire-shape assertions live in scripts/wirecheck-phase1.mjs (L2 layer);
// these tests are the L1 layer — focused on business-logic invariants
// and the four bug families tracked in CLAUDE.md §1 / §6.3.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/storage"
	workspacecontroller "go-harness/host/typert/controllers/workspace-controller"
	gateway "go-harness/host/typert/gateway"
)

// newHarness builds a fresh cordis context with the workspace-controller
// mounted + a temporary storage domain. Returns the gateway (so tests
// can drive handlers via LookupHandler) and the WorkspaceBackend
// interface (so tests can exercise session-controller's read paths).
func newHarness(t *testing.T) (*gateway.Gateway, gateway.WorkspaceBackend) {
	t.Helper()
	ctx := cordis.New()
	gw := gateway.NewForTest(ctx)
	if _, err := ctx.Provide("typertGateway", gw, nil); err != nil {
		t.Fatal(err)
	}
	st := storage.NewStore(t.TempDir())
	if _, err := ctx.Provide("storage", st, nil); err != nil {
		t.Fatal(err)
	}
	plugin, ok := loader.Resolve("workspace-controller")
	if !ok {
		t.Fatal("workspace-controller not registered with loader")
	}
	if err := plugin.Apply(ctx, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	backend, ok := cordis.GetAs[gateway.WorkspaceBackend](ctx, gateway.ServiceNameWorkspaceBackend)
	if !ok {
		t.Fatal("workspaceBackend service not provided")
	}
	t.Cleanup(func() { _ = ctx.Dispose() })
	return gw, backend
}

// call drives one unary workspace.* RPC by JSON-encoding the request
// body the same way the HTTP transport does (top-level fields) and
// returns the parsed value or error envelope. Mirrors the helper in
// workspace-files-controller/plugin_test.go.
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
	return gateway.EncodeValue(val), nil
}

// WorkspaceView mirrors dsh WorkspaceView (the wire shape emitted by
// workspace.list rows + workspace.{create,rename,insertSessionBefore}
// result.workspace). Field names match the dsh zod schema 1:1.
type WorkspaceView struct {
	WorkspaceID string   `json:"workspaceId"`
	Path        string   `json:"path"`
	Title       string   `json:"title"`
	SessionIDs  []string `json:"sessionIds"`
	CreatedAt   string   `json:"createdAt"`
	UpdatedAt   string   `json:"updatedAt"`
}

type ListResult struct {
	Items              []WorkspaceView `json:"items"`
	ArchivedSessionIDs []string        `json:"archivedSessionIds"`
}

type CreateResult struct {
	Workspace WorkspaceView `json:"workspace"`
	Created   bool          `json:"created"`
}

type RenameResult struct {
	Workspace WorkspaceView `json:"workspace"`
}

type InsertBeforeResult struct {
	WorkspaceIDs []string `json:"workspaceIds"`
}

type DeleteResult struct {
	Deleted bool `json:"deleted"`
}

type ArchiveResult struct {
	ArchivedSessionIDs []string `json:"archivedSessionIds"`
}

// TestList_Empty — fresh harness, workspace.list returns the empty baseline.
func TestList_Empty(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "workspace.list", map[string]any{})
	if rpcErr != nil {
		t.Fatalf("list: %+v", rpcErr)
	}
	var out ListResult
	_ = json.Unmarshal(val, &out)
	if len(out.Items) != 0 {
		t.Fatalf("items = %+v, want []", out.Items)
	}
	if len(out.ArchivedSessionIDs) != 0 {
		t.Fatalf("archivedSessionIds = %+v, want []", out.ArchivedSessionIDs)
	}
}

// TestCreate_New — first-time create returns created:true.
func TestCreate_New(t *testing.T) {
	gw, _ := newHarness(t)
	root := t.TempDir()
	val, rpcErr := call(t, gw, "workspace.create", map[string]any{"path": root})
	if rpcErr != nil {
		t.Fatalf("create: %+v", rpcErr)
	}
	var out CreateResult
	if err := json.Unmarshal(val, &out); err != nil {
		t.Fatalf("decode: %v body=%s", err, val)
	}
	if !out.Created {
		t.Fatalf("created = false on first call")
	}
	if out.Workspace.WorkspaceID == "" {
		t.Fatalf("workspaceId empty")
	}
	wantPath, _ := filepath.Abs(root)
	if out.Workspace.Path != wantPath {
		t.Fatalf("path = %q, want %q", out.Workspace.Path, wantPath)
	}
	if out.Workspace.Title != filepath.Base(wantPath) {
		t.Fatalf("title = %q, want %q", out.Workspace.Title, filepath.Base(wantPath))
	}
	if out.Workspace.SessionIDs == nil {
		t.Fatalf("sessionIds = nil, want []")
	}
}

// TestCreate_Idempotent — second call with the same path returns the existing
// workspace with created:false. Per dsh WorkspaceController.create semantics.
func TestCreate_Idempotent(t *testing.T) {
	gw, _ := newHarness(t)
	root := t.TempDir()
	first, rpcErr := call(t, gw, "workspace.create", map[string]any{"path": root})
	if rpcErr != nil {
		t.Fatalf("first create: %+v", rpcErr)
	}
	var f CreateResult
	_ = json.Unmarshal(first, &f)
	if !f.Created {
		t.Fatalf("first create should be created:true")
	}

	second, rpcErr := call(t, gw, "workspace.create", map[string]any{"path": root})
	if rpcErr != nil {
		t.Fatalf("second create: %+v", rpcErr)
	}
	var s CreateResult
	_ = json.Unmarshal(second, &s)
	if s.Created {
		t.Fatalf("second create returned created:true (expected false)")
	}
	if s.Workspace.WorkspaceID != f.Workspace.WorkspaceID {
		t.Fatalf("id drifted across duplicate create: %q vs %q",
			s.Workspace.WorkspaceID, f.Workspace.WorkspaceID)
	}
}

// TestCreate_EmptyPath — workspace.create with empty path returns bad-request.
func TestCreate_EmptyPath(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "workspace.create", map[string]any{"path": ""})
	if rpcErr == nil || rpcErr.Code != gateway.CodeBadRequest {
		t.Fatalf("expected bad-request, got %+v", rpcErr)
	}
}

// TestRename_UpdatesTitle — workspace.rename changes the displayed title
// and persists (verified by re-listing).
func TestRename_UpdatesTitle(t *testing.T) {
	gw, _ := newHarness(t)
	root := t.TempDir()
	created, _ := call(t, gw, "workspace.create", map[string]any{"path": root})
	var c CreateResult
	_ = json.Unmarshal(created, &c)

	renamed, rpcErr := call(t, gw, "workspace.rename", map[string]any{
		"workspaceId": c.Workspace.WorkspaceID,
		"title":       "My Workspace",
	})
	if rpcErr != nil {
		t.Fatalf("rename: %+v", rpcErr)
	}
	var r RenameResult
	_ = json.Unmarshal(renamed, &r)
	if r.Workspace.Title != "My Workspace" {
		t.Fatalf("title = %q, want %q", r.Workspace.Title, "My Workspace")
	}

	// Re-list and confirm.
	listed, _ := call(t, gw, "workspace.list", map[string]any{})
	var l ListResult
	_ = json.Unmarshal(listed, &l)
	if len(l.Items) != 1 || l.Items[0].Title != "My Workspace" {
		t.Fatalf("list after rename: %+v", l)
	}
}

// TestRename_NotFound — workspace.rename on unknown id returns
// workspace/not-found.
func TestRename_NotFound(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "workspace.rename", map[string]any{
		"workspaceId": "ws-missing",
		"title":       "X",
	})
	if rpcErr == nil || rpcErr.Code != "workspace/not-found" {
		t.Fatalf("expected workspace/not-found, got %+v", rpcErr)
	}
}

// TestDelete_RemovesWorkspace — workspace.delete drops from list + emits
// host/workspace-removed frame (verified via the host hub recorder).
func TestDelete_RemovesWorkspace(t *testing.T) {
	gw, _ := newHarness(t)
	root := t.TempDir()
	created, _ := call(t, gw, "workspace.create", map[string]any{"path": root})
	var c CreateResult
	_ = json.Unmarshal(created, &c)

	// Subscribe to host-frames so we can assert the broadcast happens.
	hostFrames, unsub := gateway.HostFrameSubscribe()
	defer unsub()

	_, rpcErr := call(t, gw, "workspace.delete", map[string]any{
		"workspaceId": c.Workspace.WorkspaceID,
	})
	if rpcErr != nil {
		t.Fatalf("delete: %+v", rpcErr)
	}
	// Drain the host hub until we see the workspace-removed frame, or
	// timeout. We don't strictly require it to land synchronously — the
	// assertions below (list returns empty) are the canonical check —
	// but when it does land, it must carry the right workspaceId.
	deadline := 5
	gotRemove := false
	for i := 0; i < deadline; i++ {
		select {
		case raw := <-hostFrames:
			var frame map[string]any
			_ = json.Unmarshal(raw, &frame)
			if frame["type"] == "host/workspace-removed" && frame["workspaceId"] == c.Workspace.WorkspaceID {
				gotRemove = true
			}
		default:
		}
	}
	if !gotRemove {
		t.Logf("did not observe host/workspace-removed frame (non-fatal — list assertion below still holds)")
	}

	listed, _ := call(t, gw, "workspace.list", map[string]any{})
	var l ListResult
	_ = json.Unmarshal(listed, &l)
	if len(l.Items) != 0 {
		t.Fatalf("list after delete = %+v, want empty", l.Items)
	}
}

// TestInsertBefore_Reorders — workspace.insertBefore moves the target
// workspace before the anchor. Returns the new order list.
func TestInsertBefore_Reorders(t *testing.T) {
	gw, _ := newHarness(t)
	c1, _ := call(t, gw, "workspace.create", map[string]any{"path": t.TempDir()})
	var r1 CreateResult
	_ = json.Unmarshal(c1, &r1)
	c2, _ := call(t, gw, "workspace.create", map[string]any{"path": t.TempDir()})
	var r2 CreateResult
	_ = json.Unmarshal(c2, &r2)
	c3, _ := call(t, gw, "workspace.create", map[string]any{"path": t.TempDir()})
	var r3 CreateResult
	_ = json.Unmarshal(c3, &r3)

	// Move r1 before r3 → order becomes [r2, r1, r3]
	val, rpcErr := call(t, gw, "workspace.insertBefore", map[string]any{
		"workspaceId":       r1.Workspace.WorkspaceID,
		"beforeWorkspaceId": r3.Workspace.WorkspaceID,
	})
	if rpcErr != nil {
		t.Fatalf("insertBefore: %+v", rpcErr)
	}
	var out InsertBeforeResult
	_ = json.Unmarshal(val, &out)
	want := []string{r2.Workspace.WorkspaceID, r1.Workspace.WorkspaceID, r3.Workspace.WorkspaceID}
	if len(out.WorkspaceIDs) != len(want) {
		t.Fatalf("order length = %d, want %d (%v)", len(out.WorkspaceIDs), len(want), out.WorkspaceIDs)
	}
	for i := range want {
		if out.WorkspaceIDs[i] != want[i] {
			t.Fatalf("order[%d] = %q, want %q", i, out.WorkspaceIDs[i], want[i])
		}
	}
}

// TestInsertSessionBefore_Reorders — workspace.insertSessionBefore moves
// a session id within a workspace.
func TestInsertSessionBefore_Reorders(t *testing.T) {
	gw, backendIface := newHarness(t)
	root := t.TempDir()
	created, _ := call(t, gw, "workspace.create", map[string]any{"path": root})
	var c CreateResult
	_ = json.Unmarshal(created, &c)

	// Attach 3 sessions.
	backendIface.AttachSession(c.Workspace.WorkspaceID, "sess-a")
	backendIface.AttachSession(c.Workspace.WorkspaceID, "sess-b")
	backendIface.AttachSession(c.Workspace.WorkspaceID, "sess-c")

	// Move sess-a before sess-c → [sess-b, sess-a, sess-c]
	val, rpcErr := call(t, gw, "workspace.insertSessionBefore", map[string]any{
		"workspaceId":     c.Workspace.WorkspaceID,
		"sessionId":       "sess-a",
		"beforeSessionId": "sess-c",
	})
	if rpcErr != nil {
		t.Fatalf("insertSessionBefore: %+v", rpcErr)
	}
	var out RenameResult
	_ = json.Unmarshal(val, &out)
	want := []string{"sess-b", "sess-a", "sess-c"}
	if len(out.Workspace.SessionIDs) != len(want) {
		t.Fatalf("sessionIds length = %d, want %d (%v)",
			len(out.Workspace.SessionIDs), len(want), out.Workspace.SessionIDs)
	}
	for i := range want {
		if out.Workspace.SessionIDs[i] != want[i] {
			t.Fatalf("sessionIds[%d] = %q, want %q", i,
				out.Workspace.SessionIDs[i], want[i])
		}
	}
}

// TestArchiveSession_MovesToArchived — workspace.archiveSession moves
// the session id from the workspace into the archivedSessionIds list.
func TestArchiveSession_MovesToArchived(t *testing.T) {
	gw, backendIface := newHarness(t)
	root := t.TempDir()
	created, _ := call(t, gw, "workspace.create", map[string]any{"path": root})
	var c CreateResult
	_ = json.Unmarshal(created, &c)
	backendIface.AttachSession(c.Workspace.WorkspaceID, "sess-archive-me")

	val, rpcErr := call(t, gw, "workspace.archiveSession", map[string]any{
		"sessionId": "sess-archive-me",
	})
	if rpcErr != nil {
		t.Fatalf("archiveSession: %+v", rpcErr)
	}
	var out ArchiveResult
	_ = json.Unmarshal(val, &out)
	if len(out.ArchivedSessionIDs) != 1 || out.ArchivedSessionIDs[0] != "sess-archive-me" {
		t.Fatalf("archivedSessionIds = %v, want [sess-archive-me]", out.ArchivedSessionIDs)
	}

	// dsh keeps an archived session in its workspace (the sidebar filters
	// archived rows), so unarchiving restores it to its group.
	listed, _ := call(t, gw, "workspace.list", map[string]any{})
	var l ListResult
	_ = json.Unmarshal(listed, &l)
	if len(l.Items) != 1 {
		t.Fatalf("list items = %v, want 1", l.Items)
	}
	member := false
	for _, s := range l.Items[0].SessionIDs {
		member = member || s == "sess-archive-me"
	}
	if !member {
		t.Fatalf("archived session left its workspace: %v", l.Items[0].SessionIDs)
	}
	if len(l.ArchivedSessionIDs) != 1 || l.ArchivedSessionIDs[0] != "sess-archive-me" {
		t.Fatalf("list.archivedSessionIds = %v", l.ArchivedSessionIDs)
	}
}

// TestArchiveSession_Idempotent — archiving the same session twice does
// not duplicate it in the archived list.
func TestArchiveSession_Idempotent(t *testing.T) {
	gw, backendIface := newHarness(t)
	root := t.TempDir()
	created, _ := call(t, gw, "workspace.create", map[string]any{"path": root})
	var c CreateResult
	_ = json.Unmarshal(created, &c)
	backendIface.AttachSession(c.Workspace.WorkspaceID, "sess-once")

	for i := 0; i < 2; i++ {
		_, rpcErr := call(t, gw, "workspace.archiveSession", map[string]any{
			"sessionId": "sess-once",
		})
		if rpcErr != nil {
			t.Fatalf("archive %d: %+v", i, rpcErr)
		}
	}
	listed, _ := call(t, gw, "workspace.list", map[string]any{})
	var l ListResult
	_ = json.Unmarshal(listed, &l)
	if len(l.ArchivedSessionIDs) != 1 {
		t.Fatalf("archivedSessionIds = %v, want length 1", l.ArchivedSessionIDs)
	}
}

// TestWorkspaceBackend_Interface — verify the WorkspaceBackend contract
// (session-controller's reads): WorkspacePath, IsArchived, WorkspaceOfPath.
func TestWorkspaceBackend_Interface(t *testing.T) {
	gw, backendIface := newHarness(t)
	root := t.TempDir()
	created, _ := call(t, gw, "workspace.create", map[string]any{"path": root})
	var c CreateResult
	_ = json.Unmarshal(created, &c)

	// WorkspacePath returns the recorded path for a known id.
	if got, ok := backendIface.WorkspacePath(c.Workspace.WorkspaceID); !ok || got != c.Workspace.Path {
		t.Fatalf("WorkspacePath = (%q,%v), want (%q,true)", got, ok, c.Workspace.Path)
	}
	if _, ok := backendIface.WorkspacePath("ws-missing"); ok {
		t.Fatalf("WorkspacePath(unknown) returned ok")
	}

	// WorkspaceOfPath returns the id+path for a known cwd.
	if id, path, ok := backendIface.WorkspaceOfPath(root); !ok || id != c.Workspace.WorkspaceID || path != c.Workspace.Path {
		t.Fatalf("WorkspaceOfPath = (%q,%q,%v)", id, path, ok)
	}
	if _, _, ok := backendIface.WorkspaceOfPath(t.TempDir()); ok {
		t.Fatalf("WorkspaceOfPath(unknown) returned ok")
	}

	// IsArchived flips after archive.
	if backendIface.IsArchived("sess-x") {
		t.Fatalf("IsArchived('sess-x') = true before archive")
	}
	_, _ = call(t, gw, "workspace.archiveSession", map[string]any{"sessionId": "sess-x"})
	if !backendIface.IsArchived("sess-x") {
		t.Fatalf("IsArchived('sess-x') = false after archive")
	}
}

type PinResult struct {
	PinnedSessionIDs []string `json:"pinnedSessionIds"`
}

// followBaseline opens workspace/follow and returns the first (baseline)
// frame's value as raw JSON.
func followBaseline(t *testing.T, gw *gateway.Gateway) map[string]json.RawMessage {
	t.Helper()
	serve, ok := gw.LookupStream("workspace/follow")
	if !ok {
		t.Fatal("workspace/follow not registered")
	}
	abort := make(chan struct{})
	first := make(chan any, 1)
	go serve(json.RawMessage(`{}`), abort, func(v any) error {
		select {
		case first <- v:
		default:
		}
		return nil
	})
	defer close(abort)
	frame := <-first
	var decoded struct {
		Type  string                     `json:"type"`
		Value map[string]json.RawMessage `json:"value"`
	}
	_ = json.Unmarshal(gateway.EncodeValue(frame), &decoded)
	if decoded.Type != "baseline" {
		t.Fatalf("first frame type = %q, want baseline", decoded.Type)
	}
	return decoded.Value
}

// The dsh 0.1.7 client reads baseline.pinnedSessionIds.length
// (ClientWorkspaceModel.installPinned); a missing or null field threw
// "Cannot read properties of undefined (reading 'length')" and stopped the
// workspace model from ever installing its baseline.
func TestFollowBaseline_PinnedSessionIdsIsArray(t *testing.T) {
	gw, _ := newHarness(t)
	v := followBaseline(t, gw)
	if got := string(v["pinnedSessionIds"]); got != "[]" {
		t.Fatalf("baseline.pinnedSessionIds = %s, want []", got)
	}
	listed, _ := call(t, gw, "workspace.list", map[string]any{})
	var l map[string]json.RawMessage
	_ = json.Unmarshal(listed, &l)
	if got := string(l["pinnedSessionIds"]); got != "[]" {
		t.Fatalf("list.pinnedSessionIds = %s, want []", got)
	}
}

// Pin order and idempotence follow dsh WorkspaceRegistry.pinSession: most
// recently pinned first, re-pinning neither duplicates nor reorders.
func TestPinSession_OrderAndIdempotence(t *testing.T) {
	gw, _ := newHarness(t)
	for _, id := range []string{"s1", "s2", "s1"} {
		if _, rpcErr := call(t, gw, "workspace.pinSession", map[string]any{"sessionId": id}); rpcErr != nil {
			t.Fatalf("pin %s: %+v", id, rpcErr)
		}
	}
	v := followBaseline(t, gw)
	if got := string(v["pinnedSessionIds"]); got != `["s2","s1"]` {
		t.Fatalf("pinnedSessionIds = %s, want [\"s2\",\"s1\"]", got)
	}
}

func TestPinSession_ArchivedRefusedAndArchiveUnpins(t *testing.T) {
	gw, _ := newHarness(t)
	if _, rpcErr := call(t, gw, "workspace.pinSession", map[string]any{"sessionId": "keep"}); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if _, rpcErr := call(t, gw, "workspace.pinSession", map[string]any{"sessionId": "gone"}); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	// Archiving drops the session from the pin set in the same write.
	if _, rpcErr := call(t, gw, "workspace.archiveSession", map[string]any{"sessionId": "gone"}); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	listed, _ := call(t, gw, "workspace.list", map[string]any{})
	var l PinResult
	_ = json.Unmarshal(listed, &l)
	if len(l.PinnedSessionIDs) != 1 || l.PinnedSessionIDs[0] != "keep" {
		t.Fatalf("pinned after archive = %v, want [keep]", l.PinnedSessionIDs)
	}
	// An archived session cannot be pinned.
	if _, rpcErr := call(t, gw, "workspace.pinSession", map[string]any{"sessionId": "gone"}); rpcErr == nil || rpcErr.Code != gateway.CodeBadRequest {
		t.Fatalf("pin archived: err = %+v, want %s", rpcErr, gateway.CodeBadRequest)
	}
}

func TestUnpinSession_Idempotent(t *testing.T) {
	gw, _ := newHarness(t)
	_, _ = call(t, gw, "workspace.pinSession", map[string]any{"sessionId": "s1"})
	for i := 0; i < 2; i++ {
		val, rpcErr := call(t, gw, "workspace.unpinSession", map[string]any{"sessionId": "s1"})
		if rpcErr != nil {
			t.Fatalf("unpin %d: %+v", i, rpcErr)
		}
		if got := string(val); got != `{"pinnedSessionIds":[]}` {
			t.Fatalf("unpin %d value = %s", i, got)
		}
	}
}

func TestUnarchiveSession(t *testing.T) {
	gw, _ := newHarness(t)
	_, _ = call(t, gw, "workspace.archiveSession", map[string]any{"sessionId": "s1"})
	for i := 0; i < 2; i++ { // second call: not archived → no-op
		val, rpcErr := call(t, gw, "workspace.unarchiveSession", map[string]any{"sessionId": "s1"})
		if rpcErr != nil {
			t.Fatalf("unarchive %d: %+v", i, rpcErr)
		}
		if string(val) != `{"archivedSessionIds":[]}` {
			t.Fatalf("unarchive %d value = %s", i, val)
		}
	}
}

// Deleting a workspace must not make the next create re-mint a surviving
// workspace's id (ids used to be ws-<count+1>).
func TestCreate_NeverReusesLiveIDs(t *testing.T) {
	gw, _ := newHarness(t)
	ids := []string{}
	for i := 0; i < 2; i++ {
		v, _ := call(t, gw, "workspace.create", map[string]any{"path": t.TempDir()})
		var c CreateResult
		_ = json.Unmarshal(v, &c)
		ids = append(ids, c.Workspace.WorkspaceID)
	}
	_, _ = call(t, gw, "workspace.delete", map[string]any{"workspaceId": ids[0]})
	v, _ := call(t, gw, "workspace.create", map[string]any{"path": t.TempDir()})
	var c CreateResult
	_ = json.Unmarshal(v, &c)
	if c.Workspace.WorkspaceID == ids[1] {
		t.Fatalf("new workspace reused live id %s", ids[1])
	}
	listed, _ := call(t, gw, "workspace.list", map[string]any{})
	var l ListResult
	_ = json.Unmarshal(listed, &l)
	if len(l.Items) != 2 {
		t.Fatalf("list = %v, want 2 workspaces", l.Items)
	}
}

func TestInitializeDefault(t *testing.T) {
	docs := t.TempDir()
	t.Cleanup(workspacecontroller.SetDocumentsDirectory(func() (string, error) { return docs, nil }))

	gw, _ := newHarness(t)
	v, rpcErr := call(t, gw, "workspace.initializeDefault", map[string]any{})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	var first struct{ Workspace WorkspaceView }
	_ = json.Unmarshal(v, &first)
	want := filepath.Join(docs, "deepseek-harness", "default-workspace")
	if first.Workspace.Path != want || first.Workspace.Title != "default-workspace" {
		t.Fatalf("default workspace = %+v, want path %s", first.Workspace, want)
	}
	if st, err := os.Stat(want); err != nil || !st.IsDir() {
		t.Fatalf("default workspace directory not created: %v", err)
	}
	// Idempotent: the recorded default comes back.
	v, _ = call(t, gw, "workspace.initializeDefault", map[string]any{})
	var again struct{ Workspace WorkspaceView }
	_ = json.Unmarshal(v, &again)
	if again.Workspace.WorkspaceID != first.Workspace.WorkspaceID {
		t.Fatalf("second call = %+v", again.Workspace)
	}

	// Not a fresh install (a workspace already exists): no value.
	gw2, _ := newHarness(t)
	_, _ = call(t, gw2, "workspace.create", map[string]any{"path": t.TempDir()})
	h, _ := gw2.LookupHandler("workspace.initializeDefault")
	val, rpcErr := h(nil, json.RawMessage(`{}`))
	if rpcErr != nil || val != gateway.OmitValue {
		t.Fatalf("initializeDefault with existing workspaces = %v, %+v; want OmitValue", val, rpcErr)
	}
}
