package testkit

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"go-harness/llm/llm"
)

// TestBoot_Defaults verifies that Boot mounts the agent-loop minimum and
// the LLM runtime is reachable — the discipline that every Phase C.x test
// builds on. A regression in the plugin set would break every testkit
// caller simultaneously, so this is the canonical "did we wire it right"
// test.
func TestBoot_Defaults(t *testing.T) {
	h := Boot(t)
	if h.Ctx == nil {
		t.Fatal("Boot returned a nil ctx")
	}
	if h.Scripted() == nil {
		t.Fatal("Boot did not wire a ScriptedAdapter by default")
	}
}

// TestScriptedAdapter_TextTurn confirms a single text turn yields the
// canonical text-block sequence (block-start, text-delta, block-end,
// finish). The chunk-order invariant is the assembler's input contract;
// a regression here is a regression everywhere downstream.
func TestScriptedAdapter_TextTurn(t *testing.T) {
	ad := NewScripted(TextTurn("hello"))
	var got []llm.StreamChunk
	err := ad.Stream(context.Background(), llm.GenerateOptions{}, func(c llm.StreamChunk) error {
		got = append(got, c)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("text turn: want 4 chunks, got %d (%+v)", len(got), got)
	}
	if got[0].Type != llm.ChunkBlockStart || got[0].BlockType != llm.BlockText {
		t.Fatalf("chunk[0]: %+v", got[0])
	}
	if got[1].Type != llm.ChunkTextDelta || got[1].Text != "hello" {
		t.Fatalf("chunk[1]: %+v", got[1])
	}
	if got[2].Type != llm.ChunkBlockEnd || got[2].Block == nil || got[2].Block.Text != "hello" {
		t.Fatalf("chunk[2]: %+v", got[2])
	}
	if got[3].Type != llm.ChunkFinish || got[3].Reason != llm.FinishStop {
		t.Fatalf("chunk[3]: %+v", got[3])
	}
}

// TestScriptedAdapter_ToolTurn confirms a tool turn finishes with
// reason=tool-calls — the runtime's "loop again" signal.
func TestScriptedAdapter_ToolTurn(t *testing.T) {
	ad := NewScripted(ToolTurn("call_1", "echo", `{"msg":"x"}`))
	var got []llm.StreamChunk
	_ = ad.Stream(context.Background(), llm.GenerateOptions{}, func(c llm.StreamChunk) error {
		got = append(got, c)
		return nil
	})
	last := got[len(got)-1]
	if last.Type != llm.ChunkFinish || last.Reason != llm.FinishToolCalls {
		t.Fatalf("tool turn finish: %+v", last)
	}
}

// TestScriptedAdapter_ErrorTurn confirms ErrTurn short-circuits with a
// CodeProvider LlmError — the runtime's "abort and surface" path.
func TestScriptedAdapter_ErrorTurn(t *testing.T) {
	ad := NewScripted(ErrTurn("scripted failure"))
	err := ad.Stream(context.Background(), llm.GenerateOptions{}, func(_ llm.StreamChunk) error {
		t.Fatal("yield must not be called on error turn")
		return nil
	})
	if err == nil {
		t.Fatal("ErrTurn returned nil")
	}
	le, ok := llm.AsLlmError(err)
	if !ok || le.Failure.Code != llm.CodeProvider {
		t.Fatalf("ErrTurn: want CodeProvider, got %v", err)
	}
}

// TestScriptedAdapter_HangAfter verifies the cancel-mid-stream path: the
// adapter drops the Nth chunk and waits for ctx.Done(). Phase C.1's
// session-cancel fixture drives this branch.
func TestScriptedAdapter_HangAfter(t *testing.T) {
	ad := NewScripted(TextTurn("abcdefg"))
	ad.HangAfter = 3 // drop the 3rd chunk → 2 chunks yielded, then hang

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var got []llm.StreamChunk
	errCh := make(chan error, 1)
	go func() {
		errCh <- ad.Stream(ctx, llm.GenerateOptions{}, func(c llm.StreamChunk) error {
			got = append(got, c)
			return nil
		})
	}()
	// Wait until at least 2 chunks arrived, then cancel.
	for {
		if len(got) >= 2 {
			cancel()
			break
		}
	}
	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("HangAfter: want context.Canceled, got %v", err)
	}
}

// TestRecorder_AppendAndFilter verifies FramesByType filters by the
// canonical `type` discriminator — the gateway's wire envelope.
func TestRecorder_AppendAndFilter(t *testing.T) {
	r := NewRecorder()
	r.Record(map[string]any{"type": "session/event", "seq": 1})
	r.Record(map[string]any{"type": "session/title", "title": "hi"})
	r.Record(map[string]any{"type": "session/event", "seq": 2})

	if r.Len() != 3 {
		t.Fatalf("Len: want 3, got %d", r.Len())
	}
	titles := r.FramesByType("session/title")
	if len(titles) != 1 {
		t.Fatalf("FramesByType session/title: want 1, got %d", len(titles))
	}
	r.Reset()
	if r.Len() != 0 {
		t.Fatalf("Reset: want 0, got %d", r.Len())
	}
}

// TestSnapshotDir_WriteManifest_RoundTrip verifies the canonical manifest
// is committed byte-stable — the Phase C.1 "no orphans" guard depends on
// the manifest being parseable.
func TestSnapshotDir_WriteManifest_RoundTrip(t *testing.T) {
	d := NewSnapshotDir(t.TempDir(), "session-test")
	d.WriteManifest(t, Manifest{
		Name:         "session-test",
		Profile:      "go-harness",
		Recorded:     true,
		HasModelTurn: true,
		PinsHeader:   true,
	})
	raw, err := os.ReadFile(d.Join(ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, must := range []string{
		"name: session-test",
		"recorded: true",
		"hasModelTurn: true",
		"pinsHeader: true",
	} {
		if !strings.Contains(string(raw), must) {
			t.Errorf("manifest missing %q\n--- manifest ---\n%s", must, raw)
		}
	}
}

// TestSnapshotDir_StdoutRoundTrip — committed stdout replayed bit-stable.
func TestSnapshotDir_StdoutRoundTrip(t *testing.T) {
	d := NewSnapshotDir(t.TempDir(), "session-test")
	frames := []StdoutFrame{
		{"type": "session/event", "seq": 1},
		{"type": "session/title", "title": "hi"},
	}
	d.WriteStdout(t, frames)
	got := ReadStdout(t, d)
	CompareStdout(t, got, frames)
}
