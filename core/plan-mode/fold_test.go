package planmode_test

import (
	"testing"

	"go-harness/core/plan-mode"
	"go-harness/core/session"
)

func mkEvent(t *testing.T, typ string, data any) session.Event {
	t.Helper()
	return session.Event{Seq: 0, Type: typ, Data: data}
}

func TestPlanApply_InactiveInit(t *testing.T) {
	st := planmode.PlanUnitState{}
	view := planmode.View(st)
	if view.Active || view.Pending {
		t.Fatalf("init view should be inactive/no-pending: %+v", view)
	}
}

func TestPlanApply_PlanModeEventFlipsActive(t *testing.T) {
	st := planmode.PlanUnitState{}
	ev := mkEvent(t, "plan/mode", map[string]any{"active": true})
	st = planmode.Apply(st, ev)
	if !st.Active {
		t.Fatalf("active should be true: %+v", st)
	}
	if st.Wanted != nil {
		t.Fatalf("wanted should be cleared on plan/mode: %+v", st.Wanted)
	}
}

func TestPlanApply_PlanModeRejectsNonBoolean(t *testing.T) {
	st := planmode.PlanUnitState{Active: true}
	ev := mkEvent(t, "plan/mode", map[string]any{"active": "yes"})
	st2 := planmode.Apply(st, ev)
	if !st2.Active {
		t.Fatalf("non-boolean active must not flip: %+v", st2)
	}
}

func TestPlanApply_CommandRunSetsRunning(t *testing.T) {
	st := planmode.PlanUnitState{}
	ev := mkEvent(t, "command/run", map[string]any{
		"commandId": "cmd-1",
		"name":      "plan",
		"args":      "do the thing",
	})
	st = planmode.Apply(st, ev)
	if st.Running == nil || st.Running.CommandID != "cmd-1" {
		t.Fatalf("running not set: %+v", st.Running)
	}
	if !st.Running.Wanted {
		t.Fatalf("non-off arg should set wanted=true: %+v", st.Running)
	}
}

func TestPlanApply_CommandRunOffArgsSetsRunningFalse(t *testing.T) {
	st := planmode.PlanUnitState{}
	ev := mkEvent(t, "command/run", map[string]any{
		"commandId": "cmd-1",
		"name":      "plan",
		"args":      "off",
	})
	st = planmode.Apply(st, ev)
	if st.Running == nil || st.Running.Wanted {
		t.Fatalf("off arg should set wanted=false: %+v", st.Running)
	}
}

func TestPlanApply_CommandRunNoArgsIsNoOp(t *testing.T) {
	st := planmode.PlanUnitState{Active: true}
	ev := mkEvent(t, "command/run", map[string]any{
		"commandId": "cmd-1",
		"name":      "plan",
		// args absent → dsh: state unchanged
	})
	st = planmode.Apply(st, ev)
	if st.Running != nil {
		t.Fatalf("bare /plan should not set running: %+v", st.Running)
	}
}

func TestPlanApply_CommandRunIgnoresOtherCommands(t *testing.T) {
	st := planmode.PlanUnitState{}
	ev := mkEvent(t, "command/run", map[string]any{
		"commandId": "cmd-1",
		"name":      "goal",
		"args":      "do the thing",
	})
	st = planmode.Apply(st, ev)
	if st.Running != nil {
		t.Fatalf("non-plan command must not set running: %+v", st.Running)
	}
}

func TestPlanApply_CommandDoneSettlesWanted(t *testing.T) {
	// /plan on (off→on); success; active=false; wanted should be true
	// because wanted != active
	st := planmode.PlanUnitState{Active: false}
	run := mkEvent(t, "command/run", map[string]any{
		"commandId": "cmd-1", "name": "plan", "args": "on",
	})
	st = planmode.Apply(st, run)
	if st.Running == nil || !st.Running.Wanted {
		t.Fatalf("running not set: %+v", st)
	}
	done := mkEvent(t, "command/done", map[string]any{
		"commandId": "cmd-1", "kind": "success",
	})
	st = planmode.Apply(st, done)
	if st.Wanted == nil || !*st.Wanted {
		t.Fatalf("wanted should be true after success: %+v", st.Wanted)
	}
	if st.Running != nil {
		t.Fatalf("running should be cleared: %+v", st.Running)
	}
}

func TestPlanApply_CommandDoneErrorClearsWanted(t *testing.T) {
	st := planmode.PlanUnitState{Active: true}
	run := mkEvent(t, "command/run", map[string]any{
		"commandId": "cmd-1", "name": "plan", "args": "off",
	})
	st = planmode.Apply(st, run)
	done := mkEvent(t, "command/done", map[string]any{
		"commandId": "cmd-1", "kind": "error",
	})
	st = planmode.Apply(st, done)
	if st.Wanted != nil {
		t.Fatalf("error must clear wanted: %+v", st.Wanted)
	}
}

func TestPlanApply_PlanModeEventClearsWanted(t *testing.T) {
	w := true
	st := planmode.PlanUnitState{Active: false, Wanted: &w}
	ev := mkEvent(t, "plan/mode", map[string]any{"active": true})
	st = planmode.Apply(st, ev)
	if st.Wanted != nil {
		t.Fatalf("plan/mode must clear wanted: %+v", st.Wanted)
	}
	if !st.Active {
		t.Fatalf("active not flipped: %+v", st)
	}
}

func TestPlanApply_RequestHeaderCapturesActiveAtLastHeader(t *testing.T) {
	st := planmode.PlanUnitState{Active: true}
	ev := mkEvent(t, "request/header", map[string]any{})
	st = planmode.Apply(st, ev)
	if st.ActiveAtLastHeader == nil || !*st.ActiveAtLastHeader {
		t.Fatalf("activeAtLastHeader not set: %+v", st.ActiveAtLastHeader)
	}
}

func TestPlanView_PendingWhenWantedDiffers(t *testing.T) {
	w := true
	st := planmode.PlanUnitState{Active: false, Wanted: &w}
	v := planmode.View(st)
	if !v.Pending {
		t.Fatalf("pending should be true: %+v", v)
	}
	if v.Active {
		t.Fatalf("active should be false: %+v", v)
	}
}

func TestPlanView_PendingFromRunning(t *testing.T) {
	st := planmode.PlanUnitState{Active: false, Running: &planmode.PlanRunning{CommandID: "c", Wanted: true}}
	v := planmode.View(st)
	if !v.Pending {
		t.Fatalf("pending should be true from running: %+v", v)
	}
}

func TestPlanView_NotPendingWhenWantedMatches(t *testing.T) {
	w := false
	st := planmode.PlanUnitState{Active: false, Wanted: &w}
	v := planmode.View(st)
	if v.Pending {
		t.Fatalf("pending should be false when wanted matches: %+v", v)
	}
}
