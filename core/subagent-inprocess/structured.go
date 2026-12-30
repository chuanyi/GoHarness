// Child-scoped structured-output tool, prompt instruction, terminal guard,
// and authoritative result capture for in-process subagents (the Go port
// of dsh-subagent-in-process-driver/structured.ts).
//
// Go adaptation (docs/migration.md §11.2.4): the child-scoped tool
// registration becomes a per-agent overlay, and the two-phase capture
// commit observes the GLOBAL tools/result and tools/pre-execute streams
// filtered by the child's agent id — the pipeline waterfalls dispatch on
// the shared runtime context, so per-run listeners key by AgentID and are
// removed at disposal.
package subagentinprocess

import (
	"context"
	"fmt"
	"sync"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// StructuredOutputTool is the model-facing tool name a structured child
// must call to finish (dsh STRUCTURED_OUTPUT_TOOL).
const StructuredOutputTool = "structured_output"

// StructuredOutputInstruction is the trailing instruction registered as the
// child's scoped prompt section (dsh STRUCTURED_OUTPUT_INSTRUCTION,
// verbatim).
const StructuredOutputInstruction = "When you have your final answer, you MUST report it by calling the " +
	"`" + StructuredOutputTool + "` tool with arguments matching its parameter schema exactly. " +
	"Do not finish with a plain text answer: only the tool call counts as your result."

// structuredAttachment is one structured run's live handle: read the
// captured value once the child settles (dsh StructuredAttachment).
type structuredAttachment struct {
	mu       sync.Mutex
	staged   map[string]losslessjson.Value // callID → validated arguments
	captured losslessjson.Value
	dispose  func()
}

// capturedValue returns the committed value, or nil while none was
// accepted.
func (a *structuredAttachment) capturedValue() losslessjson.Value {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.captured
}

// attachStructuredRuntime attaches the scoped capture tool, instruction,
// and enforcement to a child during its creation window (dsh
// attachStructuredRuntime): the tool and instruction land in the child's
// per-agent overlays, and the guard/capture listeners register on the
// shared tools runtime filtered by the child's id. Child disposal removes
// every registration (the returned attachment's dispose runs through the
// setup disposer).
func attachStructuredRuntime(childCtx *cordis.Context, childID string, schema losslessjson.Value, overlays *agent.Overlays) (*structuredAttachment, error) {
	toolls, ok := cordis.GetAs[*tools.ToolRuntime](childCtx, "tools")
	if !ok {
		return nil, fmt.Errorf("subagent-inprocess: tools service missing for structured output")
	}
	attachment := &structuredAttachment{staged: map[string]losslessjson.Value{}}

	if overlays.ScopedTools == nil {
		overlays.ScopedTools = map[string]*tools.ToolDefinition{}
	}
	overlays.ScopedTools[StructuredOutputTool] = &tools.ToolDefinition{
		Name: StructuredOutputTool,
		Description: "Report your final structured result. Call this exactly once, when your answer is complete; " +
			"the arguments must match this tool's parameter schema exactly.",
		Parameters: schema,
		Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			// ToolArgsError 语义：非法参数 → isError 结果，模型同回合重试。
			violations := tools.ValidateJsonSchemaValue(schema, args, "")
			if len(violations) > 0 {
				return nil, fmt.Errorf("invalid arguments: %s", joinViolations(violations))
			}
			attachment.mu.Lock()
			attachment.staged[rc.CallID] = args
			attachment.mu.Unlock()
			return map[string]any{"recorded": true}, nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			return []llm.ContentBlock{llm.NewTextBlock("Structured output recorded.")}, nil
		},
	}
	overlays.ExtraPrompt = append(overlays.ExtraPrompt, StructuredOutputInstruction)

	// guard：捕获后拒绝后续工具调用（单调 deny，永不 allow；dsh
	// childCtx.tools.guard 的 Go 等价）。
	disposeGuard, err := cordis.OnWaterfall(toolls.Ctx(), tools.PreExecuteEvent, func(pre *tools.PreExecuteRequest, next func() (any, error)) (any, error) {
		if pre.Input.AgentID != childID {
			return next()
		}
		attachment.mu.Lock()
		captured := attachment.captured
		attachment.mu.Unlock()
		if captured == nil {
			return next()
		}
		pre.Decision = tools.DecisionDeny
		pre.Reason = fmt.Sprintf("structured output already recorded: the run is complete, so `%s` is not executed", pre.Input.Name)
		return nil, nil
	})
	if err != nil {
		return nil, err
	}

	// capture commit：权威 tools/result 成功后才提交（双阶段提交的 Go
	// 等价——post-execute 仍可 block/replace，未成功的调用不提交）。
	disposeResult, err := cordis.On(toolls.Ctx(), tools.ResultEvent, func(p tools.ResultPayload) {
		if p.Input.AgentID != childID || p.Input.Name != StructuredOutputTool {
			return
		}
		attachment.mu.Lock()
		defer attachment.mu.Unlock()
		staged, ok := attachment.staged[p.Input.CallID]
		if !ok {
			return
		}
		delete(attachment.staged, p.Input.CallID)
		if p.Result.IsError {
			return
		}
		if attachment.captured == nil {
			attachment.captured = staged
		}
	})
	if err != nil {
		disposeGuard()
		return nil, err
	}

	attachment.dispose = func() {
		disposeGuard()
		disposeResult()
	}
	return attachment, nil
}

// joinViolations joins path-qualified violations (dsh ToolArgsError
// rendering).
func joinViolations(violations []string) string {
	out := ""
	for i, v := range violations {
		if i > 0 {
			out += "; "
		}
		out += v
	}
	return out
}
