package presets

import (
	"context"
	"testing"
	"time"

	"go-harness/core/session"
	"go-harness/core/session-persistence"
	"go-harness/core/tools"
	"go-harness/interaction/user-approval"
	"go-harness/util/wire"
)

func modelFixture(t *testing.T) (*Service, *session.Session, *tools.ToolRuntime) {
	t.Helper()
	ctx, s, sess := newService(t)
	rt := tools.NewRuntime(ctx)
	s.approval.SetSandboxPolicy(s.sandbox)
	rt.SetApprovalHook(s.approval.ToolGate)
	if _, err := ctx.Provide("tools", rt, nil); err != nil {
		t.Fatal(err)
	}
	if err := registerPresetTool(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyPreset(sess.ID(), PresetReadOnly); err != nil {
		t.Fatal(err)
	}
	return s, sess, rt
}

func presetInput(sess *session.Session, target string) tools.ExecutionInput {
	return tools.ExecutionInput{AgentID: sess.ID(), Session: sess, Name: "permission_preset", CallID: "call", Arguments: map[string]any{"preset": target}, Signal: context.Background()}
}

func checkState(t *testing.T, s *Service, id, want string) {
	t.Helper()
	v, ok := s.SelectFor(id)
	if !ok || v["currentValue"] != want || s.sandbox.ModeFor(id) != presetTable[want].sandbox || s.approval.PolicyFor(id) != presetTable[want].approval {
		t.Fatalf("want %s, projection %v", want, v)
	}
}

func TestModelPresetDecision(t *testing.T) {
	for _, tc := range []struct{ name, answer, outcome string }{
		{"allow", "allowed-once", "allowed-once"}, {"deny", "rejected", "rejected"}, {"invalid", "yes", "unavailable"}, {"headless", "", "unavailable"}, {"cancel", "allowed-once", wire.Canceled}, {"deadline", "allowed-once", wire.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sess, rt := modelFixture(t)
			in := presetInput(sess, PresetDangerFullAccess)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			in.Signal = ctx
			if tc.name == "deadline" {
				var stop context.CancelFunc
				in.Signal, stop = context.WithTimeout(ctx, time.Millisecond)
				defer stop()
			}
			if tc.answer != "" {
				s.approval.SetDecider(func(r approval.Request) string {
					if r.AgentID != sess.ID() || r.CallID != in.CallID || r.Arguments.(map[string]any)["preset"] != PresetDangerFullAccess {
						t.Fatalf("scope %+v", r)
					}
					if tc.name == "cancel" {
						cancel()
					}
					if tc.name == "deadline" {
						<-r.Signal.Done()
					}
					return tc.answer
				})
			}
			n := sess.EventsCount()
			result, err := rt.Execute(in)
			allow := tc.name == "allow"
			if err != nil || result.IsError == allow {
				t.Fatalf("result %+v, err %v", result, err)
			}
			events := sess.Events()[n:]
			want, count := PresetReadOnly, 2
			if allow {
				want, count = PresetDangerFullAccess, 5
			}
			if len(events) != count || events[0].Type != "approval/asked" || events[1].Type != "approval/decided" {
				t.Fatalf("events %+v", events)
			}
			ask, decision := events[0].Data.(map[string]any), events[1].Data.(map[string]any)
			if ask["id"] == nil || ask["id"] != decision["id"] || ask["callId"] != "call" || ask["preset"] != PresetDangerFullAccess || decision["outcome"] != tc.outcome {
				t.Fatalf("audit %v", events)
			}
			if allow && events[4].Data.(map[string]any)["approvalId"] != ask["id"] {
				t.Fatal("unlinked preset")
			}
			checkState(t, s, sess.ID(), want)
			dir := t.TempDir()
			if err := persistence.NewStore(s.ctx, dir).Create(sess); err != nil {
				t.Fatal(err)
			}
			ctx2, restarted, _ := newService(t)
			loaded, err := persistence.NewStore(ctx2, dir).Load(sess.ID())
			if err != nil {
				t.Fatal(err)
			}
			restarted.ss.Restore(loaded)
			checkState(t, restarted, sess.ID(), want)
			if loaded.EventsCount() != sess.EventsCount() {
				t.Fatal("log length changed")
			}
		})
	}
}

func TestModelPresetScope(t *testing.T) {
	s, a, rt := modelFixture(t)
	b := s.ss.Prepare("agent_2", session.PrepareOptions{})
	run := func(in tools.ExecutionInput, allowed bool) {
		t.Helper()
		r, err := rt.Execute(in)
		if err != nil || r.IsError == allowed {
			t.Fatalf("result %+v err %v", r, err)
		}
	}
	calls := 0
	s.approval.SetDecider(func(r approval.Request) string {
		calls++
		if r.AgentID == a.ID() && calls == 1 {
			return approval.OutcomeAllowedOnce
		}
		return approval.OutcomeRejected
	})
	mixed := presetInput(a, PresetDangerFullAccess)
	mixed.Session = b
	run(mixed, false)
	run(presetInput(a, PresetReadOnly), true)
	run(presetInput(a, PresetReadOnly), false)
	run(presetInput(b, PresetDangerFullAccess), false)
	if calls != 3 {
		t.Fatalf("asks %d", calls)
	}
	checkState(t, s, b.ID(), PresetWorkspaceWrite)
	s.approval.SetDecider(func(approval.Request) string {
		for _, mode := range []string{PresetWorkspaceWrite, PresetReadOnly} {
			if err := s.ApplyPreset(a.ID(), mode); err != nil {
				t.Fatal(err)
			}
		}
		return approval.OutcomeAllowedOnce
	})
	run(presetInput(a, PresetDangerFullAccess), false)
	checkState(t, s, a.ID(), PresetReadOnly)
	s.approval.SetDecider(func(approval.Request) string {
		s.ss.Dispose(a.ID())
		s.ss.Prepare(a.ID(), session.PrepareOptions{})
		return approval.OutcomeAllowedOnce
	})
	run(presetInput(a, PresetDangerFullAccess), false)
	checkState(t, s, a.ID(), PresetWorkspaceWrite)
	app := s.approval
	s.approval = nil
	run(presetInput(b, PresetDangerFullAccess), false)
	s.approval = app
	checkState(t, s, b.ID(), PresetWorkspaceWrite)
}

func TestConcurrentModelPresets(t *testing.T) {
	s, a, rt := modelFixture(t)
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	s.approval.SetDecider(func(approval.Request) string { ready <- struct{}{}; <-release; return approval.OutcomeAllowedOnce })
	done := make(chan string, 2)
	n := a.EventsCount()
	for _, target := range []string{PresetWorkspaceWrite, PresetDangerFullAccess} {
		go func() {
			in := presetInput(a, target)
			in.CallID = target
			r, err := rt.Execute(in)
			if err != nil || r.IsError {
				done <- ""
				return
			}
			done <- target
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
			close(release)
			t.Fatal("asks blocked")
		}
	}
	close(release)
	x, y := <-done, <-done
	if (x == "") == (y == "") || a.EventsCount() != n+7 {
		t.Fatalf("results %q %q events %v", x, y, a.Events())
	}
	checkState(t, s, a.ID(), x+y)
}

func TestPresetPolicyNeverAndWorkspace(t *testing.T) {
	s, a, rt := modelFixture(t)
	calls := 0
	s.approval.SetDecider(func(approval.Request) string { calls++; return approval.OutcomeAllowedOnce })
	for _, mode := range []string{PresetWorkspaceWrite, PresetDangerFullAccess} {
		if err := s.ApplyPreset(a.ID(), mode); err != nil {
			t.Fatal(err)
		}
		r, err := rt.Execute(presetInput(a, PresetReadOnly))
		if err != nil || r.IsError != (mode == PresetDangerFullAccess) || calls != 1 {
			t.Fatalf("%s result %+v calls %d %v", mode, r, calls, err)
		}
		if r.IsError {
			checkState(t, s, a.ID(), mode)
		} else {
			checkState(t, s, a.ID(), PresetReadOnly)
		}
	}
}
