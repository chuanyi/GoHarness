package toolworkflow

// Integration: the real stack from the model-facing tool down to child
// agent loops — tool-workflow → workflow engine → goja runtime →
// subagent runtime (in-process spawn) → child ReactLoopAgent → the
// child-scoped structured_output tool. Only the LLM is scripted.
//
// Regression for the reported session: the model's own script
// (pipeline() with an async stage awaiting a schema'd agent()) returned
// `perFile: [{}, {}, {}, {}]` with zero totals, and the four children
// ran one after another.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	agentloop "go-harness/core/agent-loop"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	"go-harness/core/subagent"
	subagentinprocess "go-harness/core/subagent-inprocess"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	wf "go-harness/core/workflow"
	workflowruntime "go-harness/core/workflow-runtime"
	workflowworker "go-harness/core/workflow-worker"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
	"go-harness/util/wire"
)

type homeDir struct{ dir string }

func (h homeDir) SessionsDirPath() string { return h.dir }

// countAdapter scripts every child: a prompt `count <path> <delayMs>`
// waits delayMs (tracking how many children are mid-call at once), then
// reports {path, words: len(path)} through structured_output; the tool
// result closes the turn with text.
type countAdapter struct {
	beforeReply func(context.Context, string) error
	mu          sync.Mutex
	live        int
	peak        int
}

func (a *countAdapter) Stream(ctx context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	last := opts.Messages[len(opts.Messages)-1]
	if last.IsToolResult() {
		return textTurn(yield, "done")
	}
	var prompt string
	for i := len(opts.Messages) - 1; i >= 0 && prompt == ""; i-- {
		if m := opts.Messages[i]; m.Role == llm.RoleUser && len(m.Content) > 0 {
			prompt = m.Content[0].Text
		}
	}
	fields := strings.Fields(prompt)
	if len(fields) != 3 || fields[0] != "count" {
		return textTurn(yield, "unexpected prompt: "+prompt)
	}
	if a.beforeReply != nil {
		if err := a.beforeReply(ctx, fields[1]); err != nil {
			return err
		}
	}
	delay, _ := strconv.Atoi(fields[2])
	a.mu.Lock()
	a.live++
	a.peak = max(a.peak, a.live)
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.live--; a.mu.Unlock() }()
	select {
	case <-time.After(time.Duration(delay) * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}
	args, _ := json.Marshal(map[string]any{"path": fields[1], "words": len(fields[1])})
	return toolTurn(yield, "call_so", "structured_output", string(args))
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
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishStop})
}

func toolTurn(yield func(llm.StreamChunk) error, callID, name, args string) error {
	if err := yield(llm.StreamChunk{Type: llm.ChunkToolCallDelta, CallID: callID, CallName: name, ArgumentsDelta: args}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Block: &llm.ContentBlock{Type: llm.BlockToolCall, CallID: callID, CallName: name, Arguments: args}}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishToolCalls})
}

func bootWorkflowStack(t *testing.T, engineConfig map[string]any) (*cordis.Context, *agent.AgentRegistry, *tools.ToolRuntime, *countAdapter) {
	t.Helper()
	ctx := cordis.New()
	if _, err := ctx.Provide("home", homeDir{dir: t.TempDir()}, nil); err != nil {
		t.Fatal(err)
	}
	mount := func(p *cordis.Plugin, cfg any) {
		t.Helper()
		if _, err := ctx.Plugin(p, cfg); err != nil {
			t.Fatalf("mount %s: %v", p.Name, err)
		}
	}
	mount(systemprompt.Plugin(), nil)
	mount(session.Plugin(), nil)
	mount(persistence.Plugin(), nil)
	mount(llm.Plugin(), nil)
	mount(tools.Plugin(), nil)
	mount(agent.Plugin(), nil)
	mount(agentloop.Plugin(), nil)
	mount(subagent.Plugin(), nil)
	mount(subagentinprocess.PluginSpawn(), nil)
	mount(wf.Plugin(), nil)
	mount(workflowworker.Plugin(), engineConfig)
	mount(workflowruntime.Plugin(), nil)
	mount(Plugin(), map[string]any{"toolName": "workflow"})

	adapter := &countAdapter{}
	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if _, err := llmrt.RegisterAdapter([]string{"test"}, adapter); err != nil {
		t.Fatal(err)
	}
	registry, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	toolrt, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	t.Cleanup(func() { _ = ctx.Dispose() })
	return ctx, registry, toolrt, adapter
}

// The model's script from the reported session, adapted only in the
// prompt text the scripted children understand.
const countScript = `
phase("count");
log("Counting " + args.files.length + " markdown files, one subagent each");
const schema = {
  type: "object",
  additionalProperties: false,
  required: ["path", "words"],
  properties: { path: { type: "string" }, words: { type: "number" } }
};
const rows = await pipeline(
  args.files,
  async (_prev, file) => await agent("count " + file + " " + args.delayMs, { schema: schema, label: file, phase: "count" })
);
const ok = rows.filter(Boolean);
return {
  fileCount: args.files.length,
  counted: ok.length,
  failedFiles: args.files.filter((f, i) => !rows[i]),
  totals: { words: ok.reduce((a, r) => a + (Number(r.words) || 0), 0) },
  perFile: ok
};`

func runWorkflowTool(t *testing.T, ctx *cordis.Context, registry *agent.AgentRegistry, toolrt *tools.ToolRuntime, files []string, delayMs int) (tools.ExecutionResult, *session.Session) {
	t.Helper()
	parent, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	callArgs, _ := json.Marshal(map[string]any{
		"meta":   map[string]any{"name": "md-word-count", "description": "count words per file", "phases": []any{map[string]any{"title": "count"}}},
		"args":   map[string]any{"files": files, "delayMs": delayMs},
		"script": countScript,
	})
	res, err := toolrt.Execute(tools.ExecutionInput{
		CallID:    "wf1",
		Name:      "workflow",
		Arguments: losslessjson.MustUnmarshal(callArgs),
		AgentID:   parent.ID(),
		Session:   parent.Session(),
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return res, parent.Session()
}

func TestWorkflowTool_StructuredFanOutEndToEnd(t *testing.T) {
	ctx, registry, toolrt, adapter := bootWorkflowStack(t, map[string]any{"maxConcurrentAgents": 4})
	files := []string{"agent.md", "duckdb_usage.md", "公司AI转型举措.md", "赞美程序员的诗歌.md"}

	begin := time.Now()
	res, parentSess := runWorkflowTool(t, ctx, registry, toolrt, files, 400)
	elapsed := time.Since(begin)
	if res.IsError {
		t.Fatalf("workflow tool failed: %+v", res.Content)
	}

	value := res.Value.(map[string]any)
	if value["kind"] != "foreground" {
		t.Fatalf("value = %#v", value)
	}
	if n, _ := losslessjson.Int(value["agentsStarted"]); n != 4 {
		t.Fatalf("agentsStarted = %v", value["agentsStarted"])
	}
	result := value["result"].(map[string]any)
	if n, _ := losslessjson.Int(result["counted"]); n != 4 {
		t.Fatalf("counted = %v (result %#v)", result["counted"], result)
	}
	wantTotal := 0
	perFile := result["perFile"].([]any)
	for i, f := range files {
		wantTotal += len(f)
		row := perFile[i].(map[string]any)
		words, _ := losslessjson.Int(row["words"])
		if row["path"] != f || int(words) != len(f) {
			t.Fatalf("perFile[%d] = %#v, want {path:%s words:%d}", i, row, f, len(f))
		}
	}
	if total, _ := losslessjson.Int(result["totals"].(map[string]any)["words"]); int(total) != wantTotal {
		t.Fatalf("totals.words = %v, want %d", total, wantTotal)
	}

	// The model-visible rendering carries the numbers, not `{}`.
	text := res.Content[0].Text
	if !strings.Contains(text, `"counted": 4`) || strings.Contains(text, "{},") {
		t.Fatalf("rendered result:\n%s", text)
	}

	// Concurrency: four 400ms children overlap (a sequential run takes
	// >= 1.6s and never has two children mid-call).
	adapter.mu.Lock()
	peak := adapter.peak
	adapter.mu.Unlock()
	if peak < 2 || elapsed > 1500*time.Millisecond {
		t.Fatalf("children did not run concurrently: peak=%d elapsed=%s", peak, elapsed)
	}

	// The parent's durable log publishes every child (subagent catalog)
	// inside one run-start/run-end pair.
	var catalog, starts, ends int
	for _, ev := range parentSess.Events() {
		switch ev.Type {
		case subagent.SubagentCatalogEventType:
			catalog++
		case "tool-workflow/run-start":
			starts++
		case "tool-workflow/run-end":
			ends++
		}
	}
	if catalog != 4 || starts != 1 || ends != 1 {
		t.Fatalf("parent log: catalog=%d run-start=%d run-end=%d", catalog, starts, ends)
	}
}

// maxConcurrentAgents from the plugin config bounds live children.
func TestWorkflowTool_ConcurrencyCapFromConfig(t *testing.T) {
	ctx, registry, toolrt, adapter := bootWorkflowStack(t, map[string]any{"maxConcurrentAgents": 2})
	res, _ := runWorkflowTool(t, ctx, registry, toolrt, []string{"a", "bb", "ccc", "dddd", "eeeee"}, 150)
	if res.IsError {
		t.Fatalf("workflow tool failed: %+v", res.Content)
	}
	adapter.mu.Lock()
	peak := adapter.peak
	adapter.mu.Unlock()
	if peak != 2 {
		t.Fatalf("peak concurrent children = %d, want 2", peak)
	}
	result := res.Value.(map[string]any)["result"].(map[string]any)
	if n, _ := losslessjson.Int(result["counted"]); n != 5 {
		t.Fatalf("counted = %v", result["counted"])
	}
}

// Hold siblings at the model boundary until the first result reaches
// the parent log. Cancel from the real synchronous session callback.
func TestWorkflowToolCancelAfterChild(t *testing.T) {
	for _, outcome := range []wf.WorkflowAgentOutcome{wf.AgentOutcomeCompleted, wf.AgentOutcomeFailed} {
		t.Run(string(outcome), func(t *testing.T) {
			ctx, registry, rt, adapter := bootWorkflowStack(t, map[string]any{"maxConcurrentAgents": 3})
			parent, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent", Provider: "test", Model: "m"})
			if err != nil {
				t.Fatal(err)
			}
			signal, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ready := make(chan struct{}, 2)
			adapter.beforeReply = func(child context.Context, file string) error {
				if file != "first" {
					ready <- struct{}{}
					select {
					case <-child.Done():
						return child.Err()
					case <-signal.Done():
						return signal.Err()
					}
				}
				for range 2 {
					select {
					case <-ready:
					case <-signal.Done():
						return signal.Err()
					}
				}
				if outcome == wf.AgentOutcomeFailed {
					return fmt.Errorf("scripted child failure")
				}
				return nil
			}
			_, err = cordis.On(ctx, session.SessionEvent, func(p session.EventPayload) {
				if p.SessionID == "parent" && p.Event.Type == "tool-workflow/agent-end" {
					cancel()
					cancel()
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			args, _ := json.Marshal(map[string]any{
				"meta": map[string]any{"name": "test", "description": "cancel siblings", "phases": []any{map[string]any{"title": "count"}}},
				"args": map[string]any{"files": []string{"first", "b", "c"}, "delayMs": 0}, "script": countScript})
			_, err = rt.Execute(tools.ExecutionInput{CallID: "wf", Name: "workflow", Arguments: losslessjson.MustUnmarshal(args), AgentID: parent.ID(), Session: parent.Session(), Signal: signal})
			if signal.Err() != context.Canceled {
				t.Fatalf("expected cancellation on first child, signal=%v err=%v", signal.Err(), err)
			}
			var events []session.Event
			for _, ev := range parent.Session().Events() {
				if strings.HasPrefix(ev.Type, "tool-workflow/") {
					events = append(events, ev)
				}
			}
			if len(events) != 8 || events[4].Data.(map[string]any)["outcome"] != string(outcome) || events[7].Data.(map[string]any)["stopReason"] != wire.Canceled {
				t.Fatalf("workflow events: %+v", events)
			}
		})
	}
}

func TestWorkflowToolNormalLifecycle(t *testing.T) {
	for _, n := range []int{1, 3} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			ctx, registry, rt, adapter := bootWorkflowStack(t, map[string]any{"maxConcurrentAgents": 3})
			ready := make(chan struct{})
			deadline, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			var mu sync.Mutex
			arrived := 0
			adapter.beforeReply = func(child context.Context, _ string) error {
				mu.Lock()
				arrived++
				if arrived == n {
					close(ready)
				}
				mu.Unlock()
				select {
				case <-ready:
					return nil
				case <-child.Done():
					return child.Err()
				case <-deadline.Done():
					return deadline.Err()
				}
			}
			res, s := runWorkflowTool(t, ctx, registry, rt, []string{"a", "b", "c"}[:n], 0)
			if res.IsError {
				t.Fatalf("workflow failed: %+v", res.Content)
			}
			var got []string
			for _, e := range s.Events() {
				if strings.HasPrefix(e.Type, "tool-workflow/") {
					got = append(got, strings.TrimPrefix(e.Type, "tool-workflow/"))
					if e.Type == "tool-workflow/agent-end" && e.Data.(map[string]any)["outcome"] != "completed" {
						t.Fatalf("unexpected end: %+v", e)
					}
					if e.Type == "tool-workflow/run-end" && e.Data.(map[string]any)["stopReason"] != "completed" {
						t.Fatalf("unexpected finish: %+v", e)
					}
				}
			}
			want := "run-start " + strings.Repeat("agent-start ", n) + strings.Repeat("agent-end ", n) + "run-end"
			if strings.Join(got, " ") != want {
				t.Fatalf("want %s, got %v", want, got)
			}
		})
	}
}
