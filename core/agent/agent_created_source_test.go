package agent

import (
	"testing"

	"gocordis/cordis"
)

// TestAgentCreatedPayloadSource: the agent/created payload must carry
// `Source` (dsh v0.1.6-alpha.2 parity) for both Create and CreateWith.
// The internal `agent/session-start` event stays emitted for backward
// compatibility; listeners that read source from `agent/created` see the
// same value as `session-start`'s Source field.
//
// Regression for v0.1.6 port: dsh unified session-start into agent/created
// and dropped agent/session-start. We keep both events (no Go listener
// depended on session-start, so removal would be invisible inside the
// process) but the agent/created payload must now surface `source` so
// any consumer that has switched to the dsh contract reads it.
//
// The Resume path is covered by code review (single emit site at
// AgentRegistry.Resume passes Source: "resume"); a full Resume test would
// require persistence.Store + checkpoint cadence and lives in core/session.
func TestAgentCreatedPayloadSource(t *testing.T) {
	ctx, reg := bootRegistry(t)
	reg.SetFactory(&stubFactory{})

	var captured []string
	dispose, err := cordis.OnWithOptions(ctx, AgentCreated, cordis.ListenerOptions{Global: true},
		func(p CreatedPayload) { captured = append(captured, p.Source) })
	if err != nil {
		t.Fatal(err)
	}
	defer dispose()

	if _, err := reg.Create(ctx, CreateAgentOptions{ID: "agent_create"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.CreateWith(ctx, CreateAgentOptions{ID: "agent_create_with"}); err != nil {
		t.Fatal(err)
	}

	want := []string{"create", "create"}
	if len(captured) != len(want) {
		t.Fatalf("agent/created fired %d times, want %d (sources=%v)", len(captured), len(want), captured)
	}
	for i, w := range want {
		if captured[i] != w {
			t.Errorf("agent/created #%d source=%q, want %q", i, captured[i], w)
		}
	}
}
