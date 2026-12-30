package toolsubagent

import (
	"context"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	sessionproj "go-harness/core/session-projection"
	subagentmodelselection "go-harness/core/subagent-model-selection"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

func mountSelectionTool(t *testing.T, enabled bool) (*tools.ToolRuntime, agent.Agent) {
	t.Helper()
	ctx, registry, toolls := bootWithSelection(t, enabled, []subagentmodelselection.AllowedModelRoute{{Provider: "alt", Model: "x"}})
	if _, err := ctx.Plugin(Plugin(), map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
		"modelSelectionSettings": true,
	}); err != nil {
		t.Fatal(err)
	}
	a, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	return toolls, a
}

func callList(t *testing.T, toolls *tools.ToolRuntime, a agent.Agent, args string) (string, bool) {
	t.Helper()
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID: "l1", Name: ListSubagentModelsTool, Arguments: losslessjson.MustUnmarshal([]byte(args)),
		AgentID: a.ID(), Signal: context.Background(),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	var text strings.Builder
	for _, b := range res.Content {
		text.WriteString(b.Text)
	}
	return text.String(), res.IsError
}

// With the Session's route policy on, list_subagent_models is visible and
// the subagent tool carries the route fields plus the choice guidance
// (dsh: both registered in that Session's scope).
func TestListSubagentModelsWithSelectionOn(t *testing.T) {
	toolls, a := mountSelectionTool(t, true)
	list, ok := toolls.Get(ListSubagentModelsTool)
	if !ok || list.VisibleTo == nil || !list.VisibleTo(a.ID()) {
		t.Fatal("list_subagent_models not visible to a Session with model selection on")
	}
	sub, _ := toolls.Get("subagent")
	schema := sub.SchemaFor(a.ID())
	if schema == nil || !strings.Contains(schema.Description, "list_subagent_models") {
		t.Fatalf("subagent schema lacks the choice guidance: %+v", schema)
	}
	props := schema.Parameters.(map[string]any)["properties"].(map[string]any)
	for _, f := range []string{"provider", "model", "reasoning_effort", "prompt"} {
		if _, ok := props[f]; !ok {
			t.Fatalf("scoped subagent schema missing %q", f)
		}
	}
	if base := sub.Parameters.(map[string]any)["properties"].(map[string]any); base["provider"] != nil {
		t.Fatal("route fields leaked into the default schema")
	}

	cases := []struct {
		args    string
		want    string
		isError bool
	}{
		{`{}`, "alt — alt", false},
		{`{"provider":"alt"}`, "(no advertised models for alt)", false},
		{`{"provider":"alt","model":"x"}`, "alt/x — x\nReasoning efforts:\n(no advertised reasoning efforts)", false},
		{`{"provider":"test"}`, `LLM provider "test" is not allowed for this Session`, true},
		{`{"provider":"alt","model":"y"}`, `child LLM route "alt/y" is not allowed for this Session`, true},
		{`{"model":"x"}`, "`model` requires `provider`", true},
	}
	for _, c := range cases {
		got, isErr := callList(t, toolls, a, c.args)
		if isErr != c.isError || !strings.Contains(got, c.want) {
			t.Errorf("list_subagent_models %s = %q (error=%v), want %q (error=%v)", c.args, got, isErr, c.want, c.isError)
		}
	}
}

// With model selection off the Session sees neither the discovery tool nor
// the route fields.
func TestListSubagentModelsWithSelectionOff(t *testing.T) {
	toolls, a := mountSelectionTool(t, false)
	list, ok := toolls.Get(ListSubagentModelsTool)
	if !ok {
		t.Fatal("list_subagent_models not registered for a model-selection tool")
	}
	if list.VisibleTo(a.ID()) {
		t.Fatal("list_subagent_models visible with model selection off")
	}
	sub, _ := toolls.Get("subagent")
	if schema := sub.SchemaFor(a.ID()); schema != nil {
		t.Fatalf("subagent schema scoped with model selection off: %+v", schema)
	}
	if got, isErr := callList(t, toolls, a, `{}`); !isErr || !strings.Contains(got, "not enabled") {
		t.Fatalf("direct call with selection off = %q (error=%v)", got, isErr)
	}
}

// A Session captures its route policy once: later lookups read it back from
// the projection instead of re-sampling the live setting (which appended a
// capture event on every lookup and lost the policy once the setting
// changed — PolicyFromSnapshot never matched the View's value type).
func TestSelectionPolicyCapturedOnce(t *testing.T) {
	ctx, registry, toolls := bootWithSelection(t, true, []subagentmodelselection.AllowedModelRoute{{Provider: "alt", Model: "x"}})
	projections, _ := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if _, err := projections.Register(subagentmodelselection.PolicyProjectionDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(Plugin(), map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
		"modelSelectionSettings": true,
	}); err != nil {
		t.Fatal(err)
	}
	a, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	list, _ := toolls.Get(ListSubagentModelsTool)
	for range 3 {
		if !list.VisibleTo(a.ID()) {
			t.Fatal("list_subagent_models not visible with model selection on")
		}
	}
	captures := 0
	for _, ev := range a.Session().Events() {
		if ev.Type == subagentmodelselection.SessionEventType {
			captures++
		}
	}
	if captures != 1 {
		t.Fatalf("capture events = %d, want 1", captures)
	}
	snap := projections.Snapshot(a.Session(), []string{subagentmodelselection.ProjectionKey})
	if p := subagentmodelselection.PolicyFromSnapshot(snap); p == nil || !p.IsAllowed("alt", "x") {
		t.Fatalf("captured policy not read back from the projection: %+v", p)
	}
}
