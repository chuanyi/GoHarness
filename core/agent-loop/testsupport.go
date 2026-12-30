package agentloop

// Test helpers shared across the agent-loop test files AND consumed by
// cross-package integration tests (e.g.
// host/typert/controllers/session-controller/bridge_test.go). Exported
// here (rather than in *_test.go) so non-test packages can use them.

import (
	"context"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	systemprompt "go-harness/core/system-prompt"
	todo "go-harness/core/todo"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// ScriptAdapter plays a deterministic script: call 1 requests a todo_write
// tool call (whole-list payload), call 2 returns final text. Exposed for
// cross-package test reuse; the inline loop_test.go tests still reference
// it via the package-private alias too.
type ScriptAdapter struct {
	Calls  int
	FailOn int // 0 = never
}

func (s *ScriptAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	s.Calls++
	if s.FailOn > 0 && s.Calls == s.FailOn {
		return llm.NewLlmError(llm.CodeProvider, "scripted failure")
	}
	if s.Calls == 1 {
		// The model answers with the WIRE tool name (todo_write). The loop
		// must map it back to the registry name (todo_write).
		return toolTurn(yield, "call_1", "todo_write",
			`{"todos":[{"content":"写周报","status":"pending"}]}`)
	}
	return textTurn(yield, "完成。")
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

// BootForTest mounts the full plugin stack (no loader — direct mounts)
// and returns the root context plus a test adapter registered on the
// llm runtime. Exported so cross-package integration tests can wire
// the same boot harness.
//
// Phase C.2: stays self-contained. The parallel testkit.Boot
// (go-harness/core/testkit) depends on this package, so BootForTest
// cannot depend on testkit — that would be an import cycle. New
// cross-package tests should call testkit.Boot for the richer option
// set (recorder, plugin mounts); agent-loop's own tests keep using
// BootForTest.
func BootForTest(t *testing.T, adapter llm.Adapter) *cordis.Context {
	t.Helper()
	ctx := cordis.New()
	mount := func(p *cordis.Plugin) {
		t.Helper()
		if _, err := ctx.Plugin(p, nil); err != nil {
			t.Fatalf("mount %s: %v", p.Name, err)
		}
	}
	mount(systemprompt.Plugin())
	mount(session.Plugin())
	mount(llm.Plugin())
	mount(tools.Plugin())
	mount(todo.Plugin())
	mount(agent.Plugin())
	mount(Plugin())

	llmrt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if !ok {
		t.Fatal("llm service missing")
	}
	if _, err := llmrt.RegisterAdapter([]string{"test"}, adapter); err != nil {
		t.Fatal(err)
	}
	return ctx
}

// Package-internal aliases so the original loop_test.go callsites
// (`boot(t, &scriptAdapter{})`) keep compiling after the helpers were
// hoisted to testsupport.go for cross-package reuse.
type scriptAdapter = ScriptAdapter

var boot = BootForTest
