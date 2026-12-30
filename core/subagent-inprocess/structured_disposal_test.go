package subagentinprocess

import (
	"sync"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/tools"
)

func TestStructuredConcurrentDisposal(t *testing.T) {
	c := cordis.New()
	defer c.Dispose()
	if _, err := c.Provide("tools", tools.NewRuntime(c), nil); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	children := map[string]*structuredAttachment{}
	for _, id := range []string{"a", "keep", "b", "c"} {
		child, err := attachStructuredRuntime(c, id, nil, &agent.Overlays{})
		if err != nil {
			t.Fatal(err)
		}
		children[id] = child
		child.staged["call"] = "value"
	}
	for id, child := range children {
		if id != "keep" {
			wg.Go(func() { <-start; child.dispose() })
		}
	}
	close(start)
	wg.Wait()
	for id, child := range children {
		input := tools.ExecutionInput{AgentID: id, Name: StructuredOutputTool, CallID: "call"}
		cordis.Emit(c, tools.ResultEvent, tools.ResultPayload{Input: input})
		if (child.capturedValue() != nil) != (id == "keep") {
			t.Errorf("%s: unexpected capture", id)
		}
		// Arm every guard independently of whether its result listener survived.
		child.captured = "value"
		pre := &tools.PreExecuteRequest{Input: input}
		if _, err := cordis.Waterfall(c, tools.PreExecuteEvent, pre, nil); err != nil {
			t.Fatal(err)
		}
		if (pre.Decision == tools.DecisionDeny) != (id == "keep") {
			t.Errorf("%s: decision %q", id, pre.Decision)
		}
	}
}
