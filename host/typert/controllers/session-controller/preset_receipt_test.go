package sessioncontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"go-harness/core/sandbox-policy"
	"go-harness/core/session"
	"go-harness/core/session-persistence"
	"go-harness/core/tools"
	gateway "go-harness/host/typert/gateway"
	"go-harness/interaction/permission-presets"
	"go-harness/interaction/user-approval"
	"go-harness/util/wire"
	"gocordis/cordis"
)

// Exercise the real approval waterfall, tool and log with a local answerer.
func TestPresetReceiptCommit(t *testing.T) {
	for _, valid := range []bool{false, true} {
		t.Run(fmt.Sprint(valid), func(t *testing.T) {
			ctx := cordis.New()
			ss := session.NewStore(ctx)
			app := approval.New(ctx, ss)
			rt := tools.NewRuntime(ctx)
			pol := sandboxpolicy.NewPolicy(ctx, ss)
			for name, svc := range map[string]any{"sessions": ss, "approval": app, "tools": rt, "sandboxPolicy": pol} {
				if _, err := ctx.Provide(name, svc, nil); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ctx.Plugin(presets.Plugin(), nil); err != nil {
				t.Fatal(err)
			}
			sess := ss.Prepare("receipt-test", session.PrepareOptions{})
			n := sess.EventsCount()
			f := gateway.GlobalEventForwarder()
			handler, _ := gateway.NewForTest(ctx).LookupHandler("$events/result")
			signal, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			type frame struct {
				EventID, AgentID string
				Request          struct{ Arguments struct{ Preset string } }
			}
			frames := make(chan frame, 1)
			_, stop, _ := f.Subscribe(func(raw json.RawMessage) error {
				var v frame
				if json.Unmarshal(raw, &v) == nil && v.AgentID == sess.ID() {
					frames <- v
				}
				return nil
			})
			defer stop()
			app.SetDecider(webApprovalDecider(f.PublishAsk))
			done := make(chan bool, 1)
			go func() {
				r, err := rt.Execute(tools.ExecutionInput{AgentID: sess.ID(), Session: sess, CallID: "shared", Name: "permission_preset", Arguments: map[string]any{"preset": "read-only"}, Signal: signal})
				done <- err == nil && !r.IsError
			}()
			var v frame
			select {
			case v = <-frames:
			case <-signal.Done():
				t.Fatal(signal.Err())
			}
			if v.EventID == "" || v.Request.Arguments.Preset != "read-only" {
				t.Fatalf("wrong target %+v", v)
			}
			send := func(fields string) bool {
				_, err := handler(ctx, []byte(fmt.Sprintf(`{"args":{"eventId":%q,"outcome":{%s,"value":"allowed-once"}}}`, v.EventID, fields)))
				return err == nil
			}
			if send(`"kind":"result","error":{"message":"failed"}`) || send(`"kind":"rejected","kind":"result"`) {
				t.Fatal("ambiguous receipt accepted")
			}
			if valid {
				if !send(`"kind":"result"`) || send(`"kind":"result"`) {
					t.Fatal("not consumed exactly once")
				}
			} else {
				cancel()
			}
			if <-done != valid {
				t.Fatal("unexpected tool result")
			}
			if send(`"kind":"result"`) {
				t.Fatal("late response accepted")
			}
			dir := t.TempDir()
			if err := persistence.NewStore(ctx, dir).Create(sess); err != nil {
				t.Fatal(err)
			}
			fresh := cordis.New()
			restored, err := persistence.NewStore(fresh, dir).Load(sess.ID())
			if err != nil {
				t.Fatal(err)
			}
			store := session.NewStore(fresh)
			store.Restore(restored)
			events := restored.Events()[n:]
			mode, count, outcome := "workspace-write", 2, wire.Canceled
			if valid {
				mode, count, outcome = "read-only", 5, "allowed-once"
			}
			if len(events) != count || events[0].Type != "approval/asked" || events[1].Type != "approval/decided" {
				t.Fatalf("events %+v", events)
			}
			ask, decision := events[0].Data.(map[string]any), events[1].Data.(map[string]any)
			if ask["preset"] != "read-only" || ask["callId"] != "shared" || ask["id"] != decision["id"] || decision["outcome"] != outcome {
				t.Fatalf("audit %+v", events)
			}
			if valid && (events[4].Type != "permission/preset" || events[4].Data.(map[string]any)["approvalId"] != ask["id"]) {
				t.Fatal("unlinked change")
			}
			if pol.ModeFor(sess.ID()) != mode || sandboxpolicy.NewPolicy(fresh, store).ModeFor(sess.ID()) != mode || approval.New(fresh, store).PolicyFor(sess.ID()) != "ask" {
				t.Fatal("permission mismatch")
			}
		})
	}
}
