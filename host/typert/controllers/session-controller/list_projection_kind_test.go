package sessioncontroller

import (
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	gateway "go-harness/host/typert/gateway"
)

// dsh 0.1.7 SessionProjectionHints: every session.list row / api-session/added
// summary block names its sequence space. The client's
// SessionManager.applyListBlock asserts on kind and threw
// "unreachable variant in session list projection block kind: undefined".

func TestAddTitleProjection_PersistedRowIsCached(t *testing.T) {
	item := map[string]any{}
	addTitleProjection(item, "hello", 7)
	block, _ := item["projections"].(map[string]any)
	if block["kind"] != "cached" || block["asOfSeq"] != int64(7) {
		t.Fatalf("persisted row block = %v, want kind=cached asOfSeq=7", block)
	}
}

func TestListProjectionHints_LiveRowIsSequenced(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "session",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", store, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount session: %v", err)
	}
	if _, err := ctx.Plugin(sessionproj.Plugin(), nil); err != nil {
		t.Fatalf("mount session-projection: %v", err)
	}
	reg, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if !ok {
		t.Fatal("sessionProjections not provided")
	}
	if _, err := reg.Register(todosProjectionDef()); err != nil {
		t.Fatalf("Register todos: %v", err)
	}
	sc := &Controller{projections: reg, gateway: gateway.NewForTest(ctx)}
	sess := store.Prepare("live_row", session.PrepareOptions{})

	// An event-less session must not get seq -1 init frames: the 0.1.7
	// client decodes projection-frame seq with the strict SessionSeq and
	// fails the whole session/control stream on -1.
	frames, unsub := gateway.HostFrameSubscribe()
	defer unsub()
	sc.broadcastProjectionInitFor(sess)
	select {
	case raw := <-frames:
		t.Fatalf("init frame published for an event-less session: %s", raw)
	case <-time.After(100 * time.Millisecond):
	}

	block, ok := sc.listProjectionHints(sess)
	if !ok {
		t.Fatal("live session produced no projection hints")
	}
	if block["kind"] != "sequenced" {
		t.Fatalf("live row block kind = %v, want sequenced", block["kind"])
	}
	// The history / follow baseline shape stays kind-less
	// (dsh SessionProjectionBaseline).
	base, _ := sc.projectionsFor(sess)
	if _, has := base["kind"]; has {
		t.Fatalf("projectionsFor must stay kind-less: %v", base)
	}
}
