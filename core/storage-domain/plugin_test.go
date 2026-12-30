// Wire + behavior tests for storage-domain.
package storagedomain_test

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/storage"
	"go-harness/core/storage-domain"
)

// waitForWriter sleeps briefly so the per-domain write goroutine has a
// chance to drain its channel and emit the change event before the test
// reads the atomic counter.
func waitForWriter(t *testing.T) {
	t.Helper()
	time.Sleep(50 * time.Millisecond)
}

// TestServiceNamePinned pins the cordis service key + event name.
func TestServiceNamePinned(t *testing.T) {
	if storagedomain.ServiceName != "storageDomain" {
		t.Fatalf("ServiceName drift: %q", storagedomain.ServiceName)
	}
	if storagedomain.PluginName != "storage-domain" {
		t.Fatalf("PluginName drift: %q", storagedomain.PluginName)
	}
}

// mountAll wires storage + storage-domain into a fresh cordis context.
func mountAll(t *testing.T) (*cordis.Context, *storage.Store) {
	t.Helper()
	dir := t.TempDir()
	ctx := cordis.New()
	store := storage.NewStore(filepath.Join(dir, "storages"))
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "storage",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("storage", store, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount storage: %v", err)
	}
	if _, err := ctx.Plugin(storagedomain.Plugin(), nil); err != nil {
		t.Fatalf("mount storage-domain: %v", err)
	}
	return ctx, store
}

// workspaceSpec is the spec used in tests (single table, single required
// field).
func workspaceSpec() storagedomain.DomainSpec {
	return storagedomain.DomainSpec{
		Name:    "workspace",
		Version: 1,
		Tables: []storagedomain.TableSpec{
			{
				Name: "workspaces",
				Fields: []storagedomain.FieldSpec{
					{Name: "path", Type: storagedomain.FieldString, Required: true},
				},
			},
		},
	}
}

// TestOpenRejectsBadName ensures domain names are validated (dsh
// defineDomain failure).
func TestOpenRejectsBadName(t *testing.T) {
	ctx, _ := mountAll(t)
	facility, ok := cordis.GetAs[*storagedomain.Facility](ctx, storagedomain.ServiceName)
	if !ok {
		t.Fatal("facility not provided")
	}
	_, err := facility.Open(storagedomain.DomainSpec{Name: "", Version: 1})
	if err == nil {
		t.Fatal("empty name should fail")
	}
}

// TestPutEmitsChangeEvent ensures put produces a domain/changed event
// (dsh write-ordering contract).
func TestPutEmitsChangeEvent(t *testing.T) {
	ctx, _ := mountAll(t)
	facility, _ := cordis.GetAs[*storagedomain.Facility](ctx, storagedomain.ServiceName)
	dom, err := facility.Open(workspaceSpec())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dom.Close()

	var events atomic.Int32
	cordis.On(ctx, storagedomain.EventDomainChanged, func(p storagedomain.DomainChangePayload) {
		events.Add(1)
	})

	tbl, err := dom.Table("workspaces")
	if err != nil {
		t.Fatalf("Table: %v", err)
	}
	if err := tbl.Put("ws-A", map[string]any{"path": "/work/a"}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	waitForWriter(t)
	if got := events.Load(); got != 1 {
		t.Errorf("expected 1 domain/changed event, got %d", got)
	}
	// Synchronous read from memory (dsh reads are in-memory authoritative).
	v, ok := tbl.Get("ws-A")
	if !ok || v == nil {
		t.Fatal("record missing after Put")
	}
}

// TestPutValidatesSchema ensures invalid records are rejected before
// reaching the medium (dsh invalid-record code).
func TestPutValidatesSchema(t *testing.T) {
	ctx, _ := mountAll(t)
	facility, _ := cordis.GetAs[*storagedomain.Facility](ctx, storagedomain.ServiceName)
	dom, err := facility.Open(workspaceSpec())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dom.Close()

	tbl, _ := dom.Table("workspaces")
	if err := tbl.Put("ws-A", map[string]any{}); err == nil {
		t.Fatal("missing required field should fail")
	}
	if err := tbl.Put("ws-A", map[string]any{"path": 123}); err == nil {
		t.Fatal("wrong field type should fail")
	}
}

// TestDeleteRemovesRecord ensures Delete emits domain/changed with op=delete.
func TestDeleteRemovesRecord(t *testing.T) {
	ctx, _ := mountAll(t)
	facility, _ := cordis.GetAs[*storagedomain.Facility](ctx, storagedomain.ServiceName)
	dom, err := facility.Open(workspaceSpec())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dom.Close()

	var op string
	cordis.On(ctx, storagedomain.EventDomainChanged, func(p storagedomain.DomainChangePayload) {
		op = string(p.Op)
	})

	tbl, _ := dom.Table("workspaces")
	if err := tbl.Put("ws-A", map[string]any{"path": "/work/a"}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := tbl.Delete("ws-A"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	waitForWriter(t)
	if op != string(storagedomain.OpDelete) {
		t.Errorf("expected op=delete, got %q", op)
	}
	if _, ok := tbl.Get("ws-A"); ok {
		t.Fatal("record should be gone after Delete")
	}
}

// TestUpdateAppliesTransform ensures Update runs the transform on the
// stored value and emits op=update.
func TestUpdateAppliesTransform(t *testing.T) {
	ctx, _ := mountAll(t)
	facility, _ := cordis.GetAs[*storagedomain.Facility](ctx, storagedomain.ServiceName)
	dom, err := facility.Open(workspaceSpec())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dom.Close()

	// Use a buffered channel so we can selectively drain events.
	ops := make(chan string, 8)
	cordis.On(ctx, storagedomain.EventDomainChanged, func(p storagedomain.DomainChangePayload) {
		select {
		case ops <- string(p.Op):
		default:
		}
	})

	tbl, _ := dom.Table("workspaces")
	if err := tbl.Put("ws-A", map[string]any{"path": "/work/a"}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	// Drain the create event emitted by Put.
	waitForWriter(t)
	select {
	case <-ops:
	case <-time.After(2 * time.Second):
		t.Fatal("no op=create event after Put")
	}
	if err := tbl.Update("ws-A", func(r any) any {
		m := r.(map[string]any)
		m["path"] = "/work/b"
		return m
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	waitForWriter(t)
	select {
	case op := <-ops:
		if op != string(storagedomain.OpUpdate) {
			t.Errorf("expected op=update, got %q", op)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no op=update event after Update")
	}
	v, _ := tbl.Get("ws-A")
	m := v.(map[string]any)
	if m["path"] != "/work/b" {
		t.Errorf("transform didn't apply: %v", m["path"])
	}
}

// TestUpdateOnMissingKeyIsNoop ensures Update on an absent record is a
// silent no-op (dsh missing-key is a side contract).
func TestUpdateOnMissingKeyIsNoop(t *testing.T) {
	ctx, _ := mountAll(t)
	facility, _ := cordis.GetAs[*storagedomain.Facility](ctx, storagedomain.ServiceName)
	dom, _ := facility.Open(workspaceSpec())
	defer dom.Close()
	tbl, _ := dom.Table("workspaces")
	// No panic, no error.
	if err := tbl.Update("absent", func(r any) any { return r }); err != nil {
		t.Fatalf("Update on absent: %v", err)
	}
}

// TestOpenTwiceFails ensures the same domain name can't be opened twice
// (dsh already-open code).
func TestOpenTwiceFails(t *testing.T) {
	ctx, _ := mountAll(t)
	facility, _ := cordis.GetAs[*storagedomain.Facility](ctx, storagedomain.ServiceName)
	dom, err := facility.Open(workspaceSpec())
	if err != nil {
		t.Fatalf("Open #1: %v", err)
	}
	defer dom.Close()
	if _, err := facility.Open(workspaceSpec()); err == nil {
		t.Fatal("second open should fail with already-open")
	}
}
