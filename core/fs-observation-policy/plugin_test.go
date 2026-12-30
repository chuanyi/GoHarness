package fsobservationpolicy_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/fs"
	fspol "go-harness/core/fs-observation-policy"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

// newHarness wires the fs service, fs-observation-policy, and the
// tools runtime into a fresh cordis context. Tools registered by
// core/fs fire the dsh fs/observed emit and the fs/{write,edit}-
// intent waterfalls, which the policy's listeners consume.
func newHarness(t *testing.T, root string) (*cordis.Context, *tools.ToolRuntime, *fspol.Policy) {
	t.Helper()
	ctx := cordis.New()
	rt := tools.NewRuntime(ctx)
	if _, err := ctx.Provide("tools", rt, nil); err != nil {
		t.Fatal(err)
	}
	if err := fs.RegisterFileTools(ctx, fs.NewLocal(root), nil); err != nil {
		t.Fatal(err)
	}
	plugin, ok := loader.Resolve(fspol.LoaderName)
	if !ok {
		t.Fatal("fs-observation-policy not registered with loader")
	}
	if err := plugin.Apply(ctx, nil); err != nil {
		t.Fatalf("apply fs-observation-policy: %v", err)
	}
	pol, _ := cordis.GetAs[*fspol.Policy](ctx, fspol.ServiceName)
	if pol == nil {
		t.Fatal("fs-observation-policy not mounted")
	}
	return ctx, rt, pol
}

func execAs(t *testing.T, rt *tools.ToolRuntime, agentID, name, argsJSON string) tools.ExecutionResult {
	t.Helper()
	res, err := rt.Execute(tools.ExecutionInput{
		CallID:    "c1",
		Name:      name,
		Arguments: losslessjson.MustUnmarshal([]byte(argsJSON)),
		AgentID:   agentID,
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// execAs is the "primary agent" helper for tests that don't care
// which actor the call belongs to.
func exec(t *testing.T, rt *tools.ToolRuntime, name, argsJSON string) tools.ExecutionResult {
	return execAs(t, rt, "agent_1", name, argsJSON)
}

// TestEditVetoWithoutObservation verifies the dsh FS_NOT_OBSERVED
// veto: an edit whose target has never been observed by the
// calling actor fails. We use a fresh agent ("agent_fresh") that
// has never run read/write on this path; the harness
// pre-populates the file on disk so the read-then-edit happy path
// would otherwise succeed.
func TestEditVetoWithoutObservation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "existing.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, rt, _ := newHarness(t, root)
	ed := execAs(t, rt, "agent_fresh", "edit", `{"file_path":"existing.txt","old_string":"hello","new_string":"world"}`)
	if !ed.IsError {
		t.Fatalf("edit without prior observation must veto: %+v", ed)
	}
	if !strings.Contains(ed.Error, "FS_NOT_OBSERVED") {
		t.Fatalf("expected FS_NOT_OBSERVED, got %s", ed.Error)
	}
}

// TestWriteOverwriteVetoWithoutObservation verifies that a write
// targeting an existing file the actor never observed defaults to
// which fails with FS_NOT_OBSERVED when the file already exists (dsh fs-local).
// which fails with FS_STALE_VERSION when the file already exists.
// Fresh agent → no observations → createIfAbsent → conflict.
func TestWriteOverwriteVetoWithoutObservation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, rt, _ := newHarness(t, root)
	ov := execAs(t, rt, "agent_fresh", "write", `{"file_path":"a.txt","content":"v2"}`)
	if !ov.IsError {
		t.Fatalf("fresh-agent overwrite must fail: %+v", ov)
	}
	if !strings.Contains(ov.Error, "FS_NOT_OBSERVED") || !strings.Contains(ov.Error, "read the file, then retry") {
		t.Fatalf("expected remediated FS_NOT_OBSERVED, got %s", ov.Error)
	}
}

// TestReadThenEditSucceeds verifies the dsh happy path: a read
// authorizes the subsequent edit (the policy returns the cached
// version; the executor hands it to Local.Write as the version
// guard). Same actor throughout.
func TestReadThenEditSucceeds(t *testing.T) {
	_, rt, _ := newHarness(t, t.TempDir())
	if r := exec(t, rt, "write", `{"file_path":"ok.txt","content":"hello"}`); r.IsError {
		t.Fatalf("write: %+v", r)
	}
	if r := exec(t, rt, "read", `{"file_path":"ok.txt"}`); r.IsError {
		t.Fatalf("read: %+v", r)
	}
	if r := exec(t, rt, "edit", `{"file_path":"ok.txt","old_string":"hello","new_string":"world"}`); r.IsError {
		t.Fatalf("edit after read: %+v", r)
	}
	if r := exec(t, rt, "read", `{"file_path":"ok.txt"}`); r.IsError || !strings.Contains(r.Content[0].Text, "world") {
		t.Fatalf("post-edit content: %+v", r.Content)
	}
}

// TestFreshPathWriteSucceeds verifies that a write on a path
// the actor has never observed defaults to createIfAbsent, which
// succeeds when the path is genuinely new.
func TestFreshPathWriteSucceeds(t *testing.T) {
	_, rt, _ := newHarness(t, t.TempDir())
	if r := exec(t, rt, "write", `{"file_path":"new.txt","content":"v1"}`); r.IsError {
		t.Fatalf("fresh write: %+v", r)
	}
}

// TestPolicyCachePopulatedByRead verifies the policy's cache state
// after a read (the dsh invariant: every read authorizes the
// next write/edit on the same target). The cache key is the
// absolute host path the executor resolved, so the test must look
// it up by the same path the tool body produced.
func TestPolicyCachePopulatedByRead(t *testing.T) {
	root := t.TempDir()
	_, rt, pol := newHarness(t, root)
	if r := exec(t, rt, "write", `{"file_path":"c.txt","content":"hello"}`); r.IsError {
		t.Fatalf("write: %+v", r)
	}
	if r := exec(t, rt, "read", `{"file_path":"c.txt"}`); r.IsError {
		t.Fatalf("read: %+v", r)
	}
	// Inspect the cache directly: agent_1 must have one present
	// observation for c.txt at the absolute host path.
	absC := filepath.Join(root, "c.txt")
	obs, ok := pol.LookupForTest(absC, "agent_1")
	if !ok {
		t.Fatalf("policy cache empty after read; expected one present observation at %s", absC)
	}
	if obs.Kind != fs.ObservationPresent {
		t.Fatalf("observation kind = %s, want present", obs.Kind)
	}
	if obs.Version == "" {
		t.Fatalf("present observation must carry a version")
	}
}
