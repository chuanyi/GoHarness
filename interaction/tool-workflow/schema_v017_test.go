package toolworkflow

import (
	"strings"
	"testing"
)

// TestWorkflowToolTextIsDsh017: the model-facing contract follows dsh
// v0.1.7 — the hook semantics description, parameter descriptions, open
// meta objects, no go-harness-only subagentProvider parameter, and the
// tool-named prompt section. The 0.1.6 paraphrase omitted the null/failure
// semantics of agent/pipeline/parallel that scripts depend on.
func TestWorkflowToolTextIsDsh017(t *testing.T) {
	for _, phrase := range []string{
		"Resolves `null` when the child fails (filter with `.filter(Boolean)`).",
		"run each item through the stages independently with NO barrier between stages",
		"Misused hooks (bad arguments, unknown options, unsupported schemas, tripped caps) end the whole script",
	} {
		if !strings.Contains(workflowDescription, phrase) {
			t.Fatalf("description lacks %q", phrase)
		}
	}
	props := workflowParams(true).(map[string]any)["properties"].(map[string]any)
	if _, has := props["subagentProvider"]; has {
		t.Fatal("subagentProvider is not a dsh parameter")
	}
	meta := props["meta"].(map[string]any)
	if meta["additionalProperties"] != true || meta["description"] != "The workflow identity as plain JSON, not code." {
		t.Fatalf("meta schema = %v", meta)
	}
	if args := props["args"].(map[string]any); args["type"] != "object" {
		t.Fatalf("args schema = %v", args)
	}
	if _, has := props["run_in_background"]; !has {
		t.Fatal("run_in_background missing when enabled")
	}
	if g := workflowGuidance("workflow"); !strings.HasPrefix(g, "Use the workflow tool ONLY when the user explicitly asks") || !strings.Contains(g, "prefer plain subagent calls") {
		t.Fatalf("guidance = %q", g)
	}
}
