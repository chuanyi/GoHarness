// Package mockadapter is a deterministic scripted adapter under the route
// "mock": it answers conversation turns without any network, driving the
// todo tool so demos and tests exercise the full loop (tool call → tool
// result → final answer) reproducibly.
//
// Behavior (deterministic, per request):
//   - last message is a tool result → final text "收到工具结果。"
//   - user text asks for the list ("有哪些/哪些待办") → tool call todo_write
//     (the model surface for "list" is the same single tool: whole-list
//     replace with the current items — the mock seeds an existing list).
//   - user text mentions "待办" → tool call todo_write with the text after
//     "：" (or the whole message) as a new pending todo
//   - user text "mocktool <name> <json-args>" → tool call <name>(args)
//   - user text "mockdelay <ms> <rest>" → wait <ms>, then answer <rest>
//   - user text "mockthink <text>" → a reasoning block streamed over ~1.2s,
//     then the final echo of <text>
//   - otherwise → final echo of the last user text
//
// todo_write is the single tool the todo subsystem exposes (dsh parity —
// packages/todo/tool-todo/src/index.ts). The old `todo.add` / `todo.list`
// / `todo.remove` trio is gone; demos and tests that still want the
// per-add / per-list split must route through the same wire name with
// whole-list payloads.
package mockadapter

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/llm/llm"
)

// Provider is the registered provider route.
const Provider = "mock"

func init() { loader.Register("llm-mock", Plugin()) }

// Plugin registers the mock route on the llm runtime.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "llm-mock",
		Inject: []string{"llm"},
		Apply: func(ctx *cordis.Context, config any) error {
			rt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
			if !ok {
				panic("llm-mock: llm service not found") // gated by Inject
			}
			reg, err := rt.RegisterAdapter([]string{Provider}, &Adapter{})
			if err != nil {
				return err
			}
			return ctx.Effect(func() (func() error, error) {
				return reg.Disposer, nil
			})
		},
	}
}

// MockContextWindow is the context window every mock model advertises.
const MockContextWindow = 128_000

// Adapter is the deterministic mock transport.
type Adapter struct{}

// ProviderInfo / ListModels / ResolveModel make the mock route show up in the
// advisory catalog with a stable display name and one model, so the offline
// demo path keeps a selectable entry (dsh CatalogAdapter).
func (a *Adapter) ProviderInfo(provider string) llm.ProviderInfo {
	return llm.ProviderInfo{ID: provider, Name: "Mock"}
}

func (a *Adapter) ListModels(context.Context, string) ([]llm.ModelInfo, error) {
	return mockModels(), nil
}

// mockModels: mock-1 is text-only; mock-vision declares image input so
// probes can drive image tools (read_image) through the route gate.
func mockModels() []llm.ModelInfo {
	return []llm.ModelInfo{
		{Provider: Provider, ID: "mock-1", Name: "Mock Model", Description: "确定性离线适配器", InputModalities: []string{llm.ModalityText}},
		{Provider: Provider, ID: "mock-vision", Name: "Mock Vision", Description: "确定性离线适配器（声明图像输入）", InputModalities: []string{llm.ModalityText, llm.ModalityImage}},
	}
}

func (a *Adapter) ResolveModel(_ context.Context, provider, model string) (llm.ResolvedModelInfo, error) {
	info := llm.ModelInfo{Provider: provider, ID: model, Name: model}
	for _, m := range mockModels() {
		if m.ID == model {
			info.InputModalities = m.InputModalities
		}
	}
	// A fixed advertised window, like real routes, so request/context and
	// the composer context meter (contextPressure) work offline.
	return llm.ResolvedModelInfo{ModelInfo: info, Context: &llm.ModelContext{ContextWindow: MockContextWindow}}, nil
}

// Stream plays the scripted turn described in the package doc.
// MaxRequestImageBytes is the mock route's request image bound: the llm
// default, overridable with GOHARNESS_MOCK_MAX_REQUEST_IMAGE_BYTES so probes
// can exercise image offload with small images.
func (a *Adapter) MaxRequestImageBytes(_, _ string) int {
	if v, err := strconv.Atoi(os.Getenv("GOHARNESS_MOCK_MAX_REQUEST_IMAGE_BYTES")); err == nil && v > 0 {
		return v
	}
	return llm.DefaultMaxRequestImageBytes
}

func (a *Adapter) Stream(ctx context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	last := opts.Messages[len(opts.Messages)-1]

	if last.IsToolResult() {
		// A tool result just arrived: close the loop with final text.
		return textTurn(yield, "收到工具结果。")
	}

	userText := lastText(opts.Messages)
	// "mockdelay <ms> <rest>": wait, then answer <rest> (lets probes
	// observe concurrent children).
	for strings.HasPrefix(userText, "mockdelay ") {
		msText, rest, _ := strings.Cut(strings.TrimPrefix(userText, "mockdelay "), " ")
		ms, _ := strconv.Atoi(msText)
		select {
		case <-time.After(time.Duration(ms) * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
		userText = rest
	}
	switch {
	case strings.Contains(userText, "有哪些待办") || strings.Contains(userText, "哪些待办"):
		// dsh parity: the model's surface for "list" is the same todo_write
		// tool with the current list re-emitted. The mock seeds an existing
		// single-item list so the caller sees a stable result.
		return toolTurn(yield, "call_list", "todo_write", `{"todos":[{"content":"写周报","status":"in_progress"}]}`)
	case strings.Contains(userText, "待办"):
		return toolTurn(yield, "call_add", "todo_write", addArgs(userText))
	case strings.Contains(userText, "执行"):
		// 触发审批门控工具（bash RequiresApproval）——演示/测试审批流。
		return toolTurn(yield, "call_bash", "bash", `{"command":"echo mock-bash-ok"}`)
	case strings.HasPrefix(userText, "mocktool "):
		// "mocktool <name> <json-args>": call any tool verbatim, so probes
		// can drive a specific tool card end to end.
		name, args, _ := strings.Cut(strings.TrimPrefix(userText, "mocktool "), " ")
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		return toolTurn(yield, "call_"+name, name, args)
	case strings.HasPrefix(userText, "mockthink "):
		return thinkTurn(ctx, yield, strings.TrimPrefix(userText, "mockthink "))
	default:
		return textTurn(yield, "（mock）我收到了："+userText)
	}
}

// thinkTurn streams a reasoning block (with pauses, so the reasoning has
// a visible duration) followed by the echo of text.
func thinkTurn(ctx context.Context, yield func(llm.StreamChunk) error, text string) error {
	const thought = "mock reasoning: considering the request step by step."
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockReasoning}); err != nil {
		return err
	}
	for _, part := range strings.SplitAfter(thought, " ") {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
		if err := yield(llm.StreamChunk{Type: llm.ChunkReasoningDelta, Index: 0, Text: part}); err != nil {
			return err
		}
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockReasoning, Text: thought}}); err != nil {
		return err
	}
	reply := "（mock）我收到了：" + text
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 1, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 1, Text: reply}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: 1, Block: &llm.ContentBlock{Type: llm.BlockText, Text: reply}}); err != nil {
		return err
	}
	if err := yieldUsage(yield, reply); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishStop})
}

// lastText returns the text of the last user-role message.
func lastText(messages []llm.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == llm.RoleUser {
			for _, b := range messages[i].Content {
				if b.Type == llm.BlockText {
					return b.Text
				}
			}
		}
	}
	return ""
}

// addArgs extracts the todo text after "："/":" or falls back to the whole
// message, and emits the todo_write whole-list payload (a single pending
// entry). The model surface is a single tool; the mock keeps the call shape
// minimal so demos and tests see a deterministic list update.
func addArgs(userText string) string {
	for _, sep := range []string{"：", ":"} {
		if _, after, ok := strings.Cut(userText, sep); ok {
			after = strings.TrimSpace(after)
			if after != "" {
				return `{"todos":[{"content":"` + after + `","status":"pending"}]}`
			}
		}
	}
	return `{"todos":[{"content":"` + userText + `","status":"pending"}]}`
}

func textTurn(yield func(llm.StreamChunk) error, text string) error {
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: text}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockText, Text: text}}); err != nil {
		return err
	}
	if err := yieldUsage(yield, text); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishStop})
}

func toolTurn(yield func(llm.StreamChunk) error, callID, name, args string) error {
	if err := yield(llm.StreamChunk{Type: llm.ChunkToolCallDelta, CallID: callID, CallName: name, ArgumentsDelta: args}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Block: &llm.ContentBlock{Type: llm.BlockToolCall, CallID: callID, CallName: name, Arguments: args}}); err != nil {
		return err
	}
	if err := yieldUsage(yield, args); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishToolCalls})
}

// yieldUsage reports a deterministic usage chunk before finish, like real
// providers do, so the token-meter projection sees non-zero output tokens.
// Output tokens are the generated text's rune count; input is not modeled.
func yieldUsage(yield func(llm.StreamChunk) error, generated string) error {
	return yield(llm.StreamChunk{Type: llm.ChunkUsage, Usage: &llm.TokenUsage{
		OutputTokens: max(1, utf8.RuneCountInString(generated)),
	}})
}
