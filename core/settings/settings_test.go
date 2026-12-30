package settings

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"
)

// memBackend is an in-memory backend with failure injection.
type memBackend struct {
	mu       sync.Mutex
	doc      map[string]any
	writable bool
	failNext bool // next Persist fails
	persists int
}

func (b *memBackend) Writable() bool { return b.writable }
func (b *memBackend) DocumentPath() string {
	return ""
}
func (b *memBackend) PrepareDocument() (string, error) { return "", nil }
func (b *memBackend) Load() (map[string]any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]any{}
	for k, v := range b.doc {
		out[k] = v
	}
	return out, nil
}
func (b *memBackend) Persist(ns string, section any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.persists++
	if b.failNext {
		b.failNext = false
		return errors.New("injected persist failure")
	}
	if b.doc == nil {
		b.doc = map[string]any{}
	}
	b.doc[ns] = section
	return nil
}

func newMemService(t *testing.T, doc map[string]any) (*cordis.Context, *Service, *memBackend) {
	t.Helper()
	ctx := cordis.New()
	b := &memBackend{doc: doc, writable: true}
	svc, err := NewService(ctx, b)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return ctx, svc, b
}

func register(t *testing.T, ctx *cordis.Context, svc *Service, ns string, opts RegisterOptions) *Scope {
	t.Helper()
	scope, err := svc.Register(ctx, ns, opts)
	if err != nil {
		t.Fatalf("Register(%s): %v", ns, err)
	}
	return scope
}

func TestLayeredResolve(t *testing.T) {
	ctx, svc, b := newMemService(t, map[string]any{
		"theme": map[string]any{"mode": "dark", "nested": map[string]any{"a": "user"}},
	})
	scope := register(t, ctx, svc, "theme", RegisterOptions{
		Defaults: map[string]any{"mode": "light", "size": 14, "nested": map[string]any{"a": "def", "b": "def"}},
		Base:     map[string]any{"size": 16},
	})
	got := scope.Get()
	if got["mode"] != "dark" || got["size"] != 16 || got["nested"].(map[string]any)["a"] != "user" || got["nested"].(map[string]any)["b"] != "def" {
		t.Fatalf("layered resolve = %#v", got)
	}
	_ = b
}

func TestRegisterDuplicateFails(t *testing.T) {
	ctx, svc, _ := newMemService(t, nil)
	register(t, ctx, svc, "a", RegisterOptions{})
	if _, err := svc.Register(ctx, "a", RegisterOptions{}); err == nil {
		t.Fatal("duplicate registration accepted")
	}
}

func TestRegisterInvalidStoredSectionFails(t *testing.T) {
	ctx, svc, _ := newMemService(t, map[string]any{"a": map[string]any{"x": "bad"}})
	_, err := svc.Register(ctx, "a", RegisterOptions{
		Validate: func(v map[string]any) error {
			if v["x"] == "bad" {
				return errors.New("x must not be bad")
			}
			return nil
		},
	})
	if err == nil {
		t.Fatal("registration with invalid stored section accepted")
	}
}

func TestUpdateDeepMergeAndConflict(t *testing.T) {
	ctx, svc, b := newMemService(t, map[string]any{
		"a": map[string]any{"nested": map[string]any{"x": 1}},
	})
	scope := register(t, ctx, svc, "a", RegisterOptions{})
	if err := scope.Update(map[string]any{"nested": map[string]any{"y": 2}}, nil); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got := scope.Get()
	if got["nested"].(map[string]any)["x"] != 1 || got["nested"].(map[string]any)["y"] != 2 {
		t.Fatalf("deep merge lost sibling key: %#v", got)
	}
	if _, err := b.Load(); err != nil {
		t.Fatal(err)
	}
	// 陈旧 revision 写入 → 冲突（首写后 revision 已是 1）。
	rev := 0
	err := scope.Update(map[string]any{"z": true}, &rev)
	var ce *ConflictError
	if !errors.As(err, &ce) || ce.Expected != 0 || ce.Actual != 1 {
		t.Fatalf("conflict = %v, want ConflictError{0,1}", err)
	}
}

func TestUpdatePersistFailureRollsBack(t *testing.T) {
	ctx, svc, b := newMemService(t, map[string]any{"a": map[string]any{"x": "1"}})
	scope := register(t, ctx, svc, "a", RegisterOptions{})
	b.mu.Lock()
	b.failNext = true
	b.mu.Unlock()
	if err := scope.Update(map[string]any{"y": "2"}, nil); err == nil {
		t.Fatal("persist failure swallowed")
	}
	if got := scope.Get(); got["y"] != nil {
		t.Fatalf("value committed despite persist failure: %#v", got)
	}
	d := svc.Describe(false)[0]
	if d.Revision != 0 {
		t.Fatalf("revision bumped despite persist failure: %d", d.Revision)
	}
}

func TestReplaceAndMutate(t *testing.T) {
	ctx, svc, b := newMemService(t, map[string]any{"a": map[string]any{"keep": 1, "drop": 2}})
	scope := register(t, ctx, svc, "a", RegisterOptions{})
	if err := scope.Replace(map[string]any{"fresh": true}, nil); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if got := scope.Get(); got["fresh"] != true || got["keep"] != nil {
		t.Fatalf("replace did not wholesale-replace: %#v", got)
	}
	if err := svc.Mutate("a", []PathOp{
		{Op: "set", Path: []string{"n", "deep"}, Value: "v"},
		{Op: "unset", Path: []string{"fresh"}},
	}, nil); err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	got := scope.Get()
	if got["n"].(map[string]any)["deep"] != "v" || got["fresh"] != nil {
		t.Fatalf("mutate result wrong: %#v", got)
	}
	_ = b
}

func TestReadOnlyAndUnregistered(t *testing.T) {
	ctx := cordis.New()
	b := &memBackend{doc: map[string]any{}, writable: false}
	svc, err := NewService(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	scope := register(t, ctx, svc, "ro", RegisterOptions{})
	if err := scope.Update(map[string]any{"a": 1}, nil); err == nil {
		t.Fatal("read-only backend accepted a write")
	}
	if err := svc.Update("missing", map[string]any{}, nil); err == nil {
		t.Fatal("unregistered namespace accepted a write")
	}
	if got := svc.Get("missing"); got != nil {
		t.Fatalf("Get(unregistered) = %#v", got)
	}
}

func TestJSONIncompatiblePatchRejected(t *testing.T) {
	ctx, svc, b := newMemService(t, nil)
	scope := register(t, ctx, svc, "a", RegisterOptions{})
	if err := scope.Update(map[string]any{"nan": math.NaN()}, nil); err == nil {
		t.Fatal("NaN patch accepted")
	}
	if err := scope.Update(map[string]any{"fn": func() {}}, nil); err == nil {
		t.Fatal("func patch accepted")
	}
	b.mu.Lock()
	persists := b.persists
	b.mu.Unlock()
	if persists != 0 {
		t.Fatalf("incompatible patch reached persist (%d calls)", persists)
	}
}

func TestWatchOrderAndDispose(t *testing.T) {
	ctx, svc, _ := newMemService(t, nil)
	scope := register(t, ctx, svc, "a", RegisterOptions{})
	type call struct {
		next, prev any
	}
	ch := make(chan call, 8)
	stop := scope.Watch(func(next, prev map[string]any) {
		ch <- call{next["v"], prev["v"]}
	})
	if err := scope.Update(map[string]any{"v": "1"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := scope.Update(map[string]any{"v": "2"}, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for i := range 2 {
		select {
		case c := <-ch:
			if c.prev == nil && i != 0 {
				t.Fatalf("call %d: prev = nil, want prior value", i)
			}
		case <-deadline:
			t.Fatalf("watcher call %d never arrived", i)
		}
	}
	stop()
	if err := scope.Update(map[string]any{"v": "3"}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-ch:
		t.Fatalf("watcher fired after dispose: %#v", c)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestPublishKeepsLastGoodOnInvalid(t *testing.T) {
	ctx, svc, _ := newMemService(t, map[string]any{"a": map[string]any{"v": "good"}})
	scope := register(t, ctx, svc, "a", RegisterOptions{
		Validate: func(v map[string]any) error {
			if v["v"] == "bad" {
				return errors.New("bad value")
			}
			return nil
		},
	})
	svc.Publish(map[string]any{"a": map[string]any{"v": "bad"}})
	if got := scope.Get()["v"]; got != "good" {
		t.Fatalf("invalid publish replaced value: %#v", got)
	}
	ch := make(chan UpdatedPayload, 2)
	if _, err := cordis.On(ctx, UpdatedEvent, func(p UpdatedPayload) { ch <- p }); err != nil {
		t.Fatal(err)
	}
	svc.Publish(map[string]any{"a": map[string]any{"v": "better"}})
	select {
	case p := <-ch:
		if p.NS != "a" || p.Next["v"] != "better" || p.Prev["v"] != "good" {
			t.Fatalf("updated payload = %#v", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("settings/updated never fired")
	}
	// no-op publish 不触碰任何东西。
	svc.Publish(map[string]any{"a": map[string]any{"v": "better"}})
	select {
	case p := <-ch:
		t.Fatalf("no-op publish fired event: %#v", p)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestDescribeLayersAndOrder(t *testing.T) {
	ctx, svc, _ := newMemService(t, map[string]any{"a": map[string]any{"user": 1}})
	register(t, ctx, svc, "a", RegisterOptions{Base: map[string]any{"base": true}, Defaults: map[string]any{"def": true}})
	register(t, ctx, svc, "b", RegisterOptions{})
	ds := svc.Describe(true)
	if len(ds) != 2 || ds[0].NS != "a" || ds[1].NS != "b" {
		t.Fatalf("describe = %#v", ds)
	}
	if ds[0].Base["base"] != true || ds[0].User["user"] != 1 || len(ds[0].Secrets) != 0 {
		t.Fatalf("describe layers wrong: %#v", ds[0])
	}
	if ds[1].Base != nil || ds[1].User != nil {
		t.Fatalf("empty layers rendered: %#v", ds[1])
	}
}

func TestStopRejectsWrites(t *testing.T) {
	ctx, svc, _ := newMemService(t, nil)
	scope := register(t, ctx, svc, "a", RegisterOptions{})
	svc.Stop()
	if err := scope.Update(map[string]any{"x": 1}, nil); err == nil {
		t.Fatal("write after Stop accepted")
	}
}

func TestRegistrationDisposedWithOwnerFiber(t *testing.T) {
	ctx := cordis.New()
	b := &memBackend{doc: map[string]any{}, writable: true}
	svc, err := NewService(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	// 子 fiber 作为 registrant：注册是它身上的 effect，卸载后 namespace
	// 应随之消失（dsh register 语义）。
	f, err := ctx.Plugin(&cordis.Plugin{
		Name: "registrant",
		Apply: func(child *cordis.Context, config any) error {
			_, err = svc.Register(child, "ephemeral", RegisterOptions{})
			return err
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Update("ephemeral", map[string]any{"x": 1}, nil); err != nil {
		t.Fatal(err)
	}
	if len(svc.Describe(false)) != 1 {
		t.Fatal("registration missing")
	}
	if err := f.Dispose(); err != nil {
		t.Fatal(err)
	}
	if len(svc.Describe(false)) != 0 {
		t.Fatal("registration survived owner fiber dispose")
	}
	if err := svc.Update("ephemeral", map[string]any{"x": 2}, nil); err == nil {
		t.Fatal("write to disposed namespace accepted")
	}
}

// ImportRenamed moves a section persisted under a namespace's former name
// into the new one exactly once, persists it, and never overwrites a
// section the new name already has.
func TestImportRenamed(t *testing.T) {
	ctx, svc, b := newMemService(t, map[string]any{
		"old-ns": map[string]any{"enabled": true},
	})
	if _, err := svc.Register(ctx, "new-ns", RegisterOptions{Defaults: map[string]any{"enabled": false}}); err != nil {
		t.Fatal(err)
	}
	imported, err := svc.ImportRenamed("new-ns", "old-ns")
	if err != nil || !imported {
		t.Fatalf("ImportRenamed = %v, %v", imported, err)
	}
	if got := svc.Get("new-ns")["enabled"]; got != true {
		t.Fatalf("new-ns.enabled = %v, want imported true", got)
	}
	b.mu.Lock()
	persisted := b.doc["new-ns"]
	b.mu.Unlock()
	if persisted == nil {
		t.Fatal("imported section was not persisted under the new name")
	}
	// Second call: the new name now has a section — no import.
	if imported, _ := svc.ImportRenamed("new-ns", "old-ns"); imported {
		t.Fatal("ImportRenamed imported twice")
	}
	// Nothing stored under the former name — no import.
	if imported, _ := svc.ImportRenamed("new-ns", "absent-ns"); imported {
		t.Fatal("ImportRenamed imported from an absent namespace")
	}
}
