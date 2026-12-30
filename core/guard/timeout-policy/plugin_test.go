// Wire + behavior tests for timeout-policy.
package timeoutpolicy_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/guard/timeout-policy"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// mountToolsAndPolicy sets up a fresh cordis context with a tools runtime,
// the timeout-policy plugin, and one slow tool that respects cancellation.
func mountToolsAndPolicy(t *testing.T, timeoutMs int) (*cordis.Context, *tools.ToolRuntime, string) {
	t.Helper()
	ctx := cordis.New()
	rt := tools.NewRuntime(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "tools",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("tools", rt, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount tools: %v", err)
	}
	if _, err := ctx.Plugin(timeoutpolicy.Plugin(), nil); err != nil {
		t.Fatalf("mount timeout-policy: %v", err)
	}
	// Register a slow tool that respects cancellation.
	const slowTool = "slow"
	if _, err := rt.Register(&tools.ToolDefinition{
		Name:        slowTool,
		Description: "sleeps until ctx cancels or finishes",
		TimeoutMs:   timeoutMs,
		Execute: func(ctx context.Context, _ losslessjson.Value, _ tools.RunContext) (losslessjson.Value, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
				return "ok", nil
			}
		},
	}); err != nil {
		t.Fatalf("register slow tool: %v", err)
	}
	return ctx, rt, slowTool
}

// TestPluginNamePinned pins the cordis plugin id dsh consumers rely on.
func TestPluginNamePinned(t *testing.T) {
	if timeoutpolicy.PluginName != "timeout-policy" {
		t.Fatalf("PluginName drift: %q", timeoutpolicy.PluginName)
	}
	if timeoutpolicy.ToolTimeoutCode != "TOOL_TIMEOUT" {
		t.Fatalf("ToolTimeoutCode drift: %q", timeoutpolicy.ToolTimeoutCode)
	}
}

// TestDeadlineFiresAndReplacesResult confirms the timeout-policy plugin
// arms a deadline, the tool honors cancellation, and the result is
// replaced with a structured TOOL_TIMEOUT error (dsh end-to-end contract).
func TestDeadlineFiresAndReplacesResult(t *testing.T) {
	_, rt, slow := mountToolsAndPolicy(t, 50)
	def, _ := rt.Get(slow)

	input := tools.ExecutionInput{
		CallID:    "c1",
		Name:      slow,
		Arguments: nil,
		Signal:    context.Background(),
	}
	res, err := rt.ExecuteDef(def, input)
	if err != nil {
		// Expected: the body returns ctx.Err() on cancellation. The
		// pipeline records it as an error result, then post-execute
		// overrides with TOOL_TIMEOUT.
		t.Logf("ExecuteDef returned err (may be normal): %v", err)
	}
	if !res.IsError {
		t.Fatalf("res.IsError = false, want true: %+v", res)
	}
	if !strings.Contains(res.Error, "50ms") {
		t.Errorf("Error should mention the timeout budget: %q", res.Error)
	}
	if !containsContent(res.Content, "Error: tool call timed out after 50ms") {
		t.Errorf("Content should carry the structured TOOL_TIMEOUT message: %+v", res.Content)
	}
}

// TestToolsWithoutTimeoutPassThrough ensures a tool without TimeoutMs is
// delegated unchanged (dsh: tools with no declared budget get no deadline).
func TestToolsWithoutTimeoutPassThrough(t *testing.T) {
	ctx := cordis.New()
	rt := tools.NewRuntime(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "tools",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("tools", rt, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount tools: %v", err)
	}
	if _, err := ctx.Plugin(timeoutpolicy.Plugin(), nil); err != nil {
		t.Fatalf("mount policy: %v", err)
	}
	// Register a tool with zero TimeoutMs.
	var calls atomic.Int32
	if _, err := rt.Register(&tools.ToolDefinition{
		Name: "fast",
		Execute: func(_ context.Context, _ losslessjson.Value, _ tools.RunContext) (losslessjson.Value, error) {
			calls.Add(1)
			return "ok", nil
		},
	}); err != nil {
		t.Fatalf("register fast: %v", err)
	}
	// The wrapper should not touch the request; the waterfall must still
	// succeed and the result will be filled by the runtime's own body.
	req := &tools.ExecuteRequest{
		Input:   tools.ExecutionInput{Name: "fast", Signal: context.Background()},
		RunBody: true,
	}
	if _, err := cordis.Waterfall(ctx, tools.ExecuteEvent, req, func() (any, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("Waterfall: %v", err)
	}
	// The wrapper didn't replace the result; req.Result stays nil so the
	// runtime body can fill it.
	if req.Result != nil {
		t.Fatalf("wrapper should not have replaced the result: %+v", req.Result)
	}
}

// TestExternalCancellationWins confirms an upstream (caller) cancel does
// NOT read as this plugin's timeout (dsh: timeoutOf is scoped by code;
// errors.Is checks derive-vs-upstream).
func TestExternalCancellationWins(t *testing.T) {
	ctx := cordis.New()
	rt := tools.NewRuntime(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "tools",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("tools", rt, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount tools: %v", err)
	}
	if _, err := ctx.Plugin(timeoutpolicy.Plugin(), nil); err != nil {
		t.Fatalf("mount policy: %v", err)
	}
	if _, err := rt.Register(&tools.ToolDefinition{
		Name:      "respectful",
		TimeoutMs: 5000,
		Execute: func(ctx context.Context, _ losslessjson.Value, _ tools.RunContext) (losslessjson.Value, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	upstream, cancel := context.WithCancel(context.Background())
	cancel() // already canceled before dispatch //nolint:misspell
	req := &tools.ExecuteRequest{
		Input:   tools.ExecutionInput{Name: "respectful", Signal: upstream},
		RunBody: true,
	}
	if _, err := cordis.Waterfall(ctx, tools.ExecuteEvent, req, func() (any, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("Waterfall: %v", err)
	}
	if req.Result != nil {
		t.Fatalf("upstream cancel should NOT read as TOOL_TIMEOUT, got %+v", req.Result)
	}
}

// containsContent scans rendered content blocks for a token.
func containsContent(blocks []llm.ContentBlock, token string) bool {
	for _, b := range blocks {
		if b.Text != "" && strings.Contains(b.Text, token) {
			return true
		}
	}
	return false
}

// TestSnapshotShape pins the public surface so a future test or plugin
// addition can rely on it.
func TestSnapshotShape(t *testing.T) {
	if timeoutpolicy.PluginName == "" || timeoutpolicy.ToolTimeoutCode == "" {
		t.Fatal("exported constants should be non-empty")
	}
	// Cross-reference the tools ExecuteEvent.
	var _ = tools.ExecuteEvent
	// Compile-time reference to errors.Is (kept for tooling compat).
	_ = errors.Is(context.Canceled, context.Canceled)
}
