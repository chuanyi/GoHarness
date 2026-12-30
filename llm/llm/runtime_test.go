package llm

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gocordis/cordis"
)

// fakeAdapter replays a fixed chunk script and records the options it saw.
type fakeAdapter struct {
	chunks []StreamChunk
	err    error
	got    *GenerateOptions
}

func (f *fakeAdapter) Stream(_ context.Context, opts GenerateOptions, yield func(StreamChunk) error) error {
	f.got = &opts
	for _, c := range f.chunks {
		if err := yield(c); err != nil {
			return err
		}
	}
	return f.err
}

func collect(t *testing.T, ctx *cordis.Context, rt *LlmRuntime, opts GenerateOptions) []StreamChunk {
	t.Helper()
	var out []StreamChunk
	if err := rt.Stream(ctx, opts, func(c StreamChunk) error {
		out = append(out, c)
		return nil
	}); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	return out
}

func TestStreamPassesChunksThrough(t *testing.T) {
	ctx := cordis.New()
	rt := NewRuntime(ctx)
	adapter := &fakeAdapter{chunks: []StreamChunk{
		{Type: ChunkBlockStart, Index: 0, BlockType: BlockText},
		{Type: ChunkTextDelta, Index: 0, Text: "你好"},
		{Type: ChunkBlockEnd, Index: 0, Block: &ContentBlock{Type: BlockText, Text: "你好"}},
		{Type: ChunkFinish, Reason: FinishStop},
	}}
	if _, err := rt.RegisterAdapter([]string{"mock"}, adapter); err != nil {
		t.Fatal(err)
	}
	chunks := collect(t, ctx, rt, GenerateOptions{Provider: "mock", Model: "m"})
	if len(chunks) != 4 {
		t.Fatalf("got %d chunks, want 4", len(chunks))
	}
	if chunks[3].Type != ChunkFinish || chunks[3].Reason != FinishStop {
		t.Fatalf("terminal chunk wrong: %+v", chunks[3])
	}
	if adapter.got == nil || adapter.got.Provider != "mock" {
		t.Fatalf("adapter saw wrong options: %+v", adapter.got)
	}
}

func TestStreamUnknownProviderNormalizesToErrorFinish(t *testing.T) {
	ctx := cordis.New()
	rt := NewRuntime(ctx)
	chunks := collect(t, ctx, rt, GenerateOptions{Provider: "nope", Model: "m"})
	if len(chunks) != 1 {
		t.Fatalf("got %d chunks, want exactly the terminal finish", len(chunks))
	}
	c := chunks[0]
	if c.Type != ChunkFinish || c.Reason != FinishError || c.Failure == nil || c.Failure.Code != CodeNoAdapter {
		t.Fatalf("terminal chunk wrong: %+v", c)
	}
}

func TestStreamAdapterErrorNormalizesToErrorFinish(t *testing.T) {
	ctx := cordis.New()
	rt := NewRuntime(ctx)
	adapter := &fakeAdapter{
		chunks: []StreamChunk{{Type: ChunkTextDelta, Index: 0, Text: "partial"}},
		err:    NewLlmError(CodeRateLimit, "slow down"),
	}
	if _, err := rt.RegisterAdapter([]string{"mock"}, adapter); err != nil {
		t.Fatal(err)
	}
	chunks := collect(t, ctx, rt, GenerateOptions{Provider: "mock", Model: "m"})
	last := chunks[len(chunks)-1]
	if last.Type != ChunkFinish || last.Reason != FinishError || last.Failure == nil || last.Failure.Code != CodeRateLimit {
		t.Fatalf("terminal chunk wrong: %+v", last)
	}
}

func TestStreamCanceledNormalizesToAbortedFinish(t *testing.T) {
	ctx := cordis.New()
	rt := NewRuntime(ctx)
	adapter := &fakeAdapter{err: errors.New("context canceled")}
	if _, err := rt.RegisterAdapter([]string{"mock"}, adapter); err != nil {
		t.Fatal(err)
	}
	signal, cancel := context.WithCancel(ctx.Std())
	cancel() // pre-canceled caller
	chunks := collect(t, ctx, rt, GenerateOptions{Provider: "mock", Model: "m", Signal: signal})
	last := chunks[len(chunks)-1]
	if last.Type != ChunkFinish || last.Reason != FinishAborted {
		t.Fatalf("terminal chunk wrong: %+v", last)
	}
}

func TestStreamWaterfallMiddlewareTransformsOptions(t *testing.T) {
	ctx := cordis.New()
	rt := NewRuntime(ctx)
	adapter := &fakeAdapter{chunks: []StreamChunk{{Type: ChunkFinish, Reason: FinishStop}}}
	if _, err := rt.RegisterAdapter([]string{"mock"}, adapter); err != nil {
		t.Fatal(err)
	}
	// A synchronous middleware (dsh llm/stream listener) rewrites the model.
	if _, err := cordis.OnWaterfall(ctx, StreamEvent, func(call *StreamCall, next func() (any, error)) (any, error) {
		call.Options.Model = "rewritten-by-middleware"
		return next()
	}); err != nil {
		t.Fatal(err)
	}
	collect(t, ctx, rt, GenerateOptions{Provider: "mock", Model: "original"})
	if adapter.got.Model != "rewritten-by-middleware" {
		t.Fatalf("middleware transform lost: %+v", adapter.got)
	}
}

func TestAdaptersUpdatedEvent(t *testing.T) {
	ctx := cordis.New()
	rt := NewRuntime(ctx)
	fired := 0
	if _, err := cordis.On(ctx, AdaptersUpdated, func(struct{}) { fired++ }); err != nil {
		t.Fatal(err)
	}
	reg, err := rt.RegisterAdapter([]string{"a", "b"}, &fakeAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	if fired != 1 {
		t.Fatalf("llm/adapters-updated fired %d times, want 1", fired)
	}
	if err := reg.Disposer(); err != nil {
		t.Fatal(err)
	}
	if fired != 2 {
		t.Fatalf("llm/adapters-updated fired %d times after dispose, want 2", fired)
	}
	if _, ok := rt.Resolve("a"); ok {
		t.Fatal("route a still registered after dispose")
	}
}

func TestAssemblerAssemblesBlocks(t *testing.T) {
	a := NewBlockAssembler()
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockText})
	a.Add(StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "he"})
	a.Add(StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "llo"})
	a.Add(StreamChunk{Type: ChunkToolCallDelta, CallID: "c1", CallName: "todo.add", ArgumentsDelta: `{"tex`})
	a.Add(StreamChunk{Type: ChunkToolCallDelta, CallID: "c1", ArgumentsDelta: `t":"x"}`})
	a.Add(StreamChunk{Type: ChunkBlockEnd, Index: 0, Block: &ContentBlock{Type: BlockText, Text: "hello"}})
	a.Add(StreamChunk{Type: ChunkBlockEnd, Block: &ContentBlock{Type: BlockToolCall, CallID: "c1", CallName: "todo.add", Arguments: `{"text":"x"}`}})

	blocks := a.Blocks()
	if len(blocks) != 2 {
		t.Fatalf("got %d blocks, want 2: %+v", len(blocks), blocks)
	}
	if blocks[0].Type != BlockText || blocks[0].Text != "hello" {
		t.Fatalf("text block wrong: %+v", blocks[0])
	}
	if blocks[1].Type != BlockToolCall || blocks[1].CallName != "todo.add" || blocks[1].Arguments != `{"text":"x"}` {
		t.Fatalf("tool block wrong: %+v", blocks[1])
	}
}

func TestAssemblerFinalizesTruncated(t *testing.T) {
	// No block-end: the partial deltas must still produce blocks.
	a := NewBlockAssembler()
	a.Add(StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "partial"})
	blocks := a.Blocks()
	if len(blocks) != 1 || blocks[0].Text != "partial" {
		t.Fatalf("truncated assembly wrong: %+v", blocks)
	}
}

func TestWireToolName(t *testing.T) {
	cases := map[string]string{
		"todo.add":       "todo_add",
		"todo.list":      "todo_list",
		"str_replace":    "str_replace",
		"mcp__srv__tool": "mcp__srv__tool",
		"工具.名":           "____",
		"bash!":          "bash_",
	}
	for in, want := range cases {
		if got := WireToolName(in); got != want {
			t.Fatalf("WireToolName(%q) = %q, want %q", in, got, want)
		}
	}
	// The result always matches the provider pattern ^[a-zA-Z0-9_-]+$.
	for in := range cases {
		got := WireToolName(in)
		for _, r := range got {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') { //nolint:staticcheck // QF1001 — clarity
				t.Fatalf("WireToolName(%q) = %q has illegal char %q", in, got, r)
			}
		}
	}
}

func TestConfigurableProvidersRoundTrip(t *testing.T) {
	ctx := cordis.New()
	rt := NewRuntime(ctx)

	if got := rt.ListConfigurableProviders(); len(got) != 0 {
		t.Fatalf("empty runtime: got %d entries, want 0", len(got))
	}

	reg, err := rt.RegisterConfigurableProviders([]ConfigurableProvider{
		{Provider: "deepseek-official", DisplayName: "DeepSeek", SettingsNs: "llm-deepseek", SettingsPath: []string{}},
		{Provider: "openai", DisplayName: "OpenAI", SettingsNs: "llm-pi-ai", SettingsPath: []string{"providers", "openai"}, Declared: true},
	})
	if err != nil {
		t.Fatalf("RegisterConfigurableProviders: %v", err)
	}
	if reg.rt == nil {
		t.Fatal("registration rt is nil")
	}

	listed := rt.ListConfigurableProviders()
	if len(listed) != 2 {
		t.Fatalf("listed = %d, want 2", len(listed))
	}
	// Sorted by provider id.
	if listed[0].Provider != "deepseek-official" || listed[1].Provider != "openai" {
		t.Fatalf("sort order = [%s, %s]", listed[0].Provider, listed[1].Provider)
	}
	// Detached: mutating the returned path must not affect the directory.
	listed[0].SettingsPath = append(listed[0].SettingsPath, "stale")
	listed2 := rt.ListConfigurableProviders()
	if len(listed2[0].SettingsPath) != 0 {
		t.Fatalf("settingsPath leaked from caller mutation: %v", listed2[0].SettingsPath)
	}

	// Dispose removes only this registration's entries.
	if err := reg.Dispose(); err != nil {
		t.Fatalf("Dispose: %v", err)
	}
	if got := rt.ListConfigurableProviders(); len(got) != 0 {
		t.Fatalf("after dispose: got %d entries, want 0", len(got))
	}
	// Idempotent.
	if err := reg.Dispose(); err != nil {
		t.Fatalf("second Dispose: %v", err)
	}
}

func TestConfigurableProvidersValidates(t *testing.T) {
	ctx := cordis.New()
	rt := NewRuntime(ctx)
	cases := []struct {
		name    string
		entries []ConfigurableProvider
		want    string
	}{
		{
			name:    "empty provider",
			entries: []ConfigurableProvider{{DisplayName: "X", SettingsNs: "ns"}},
			want:    "non-empty provider",
		},
		{
			name:    "empty displayName",
			entries: []ConfigurableProvider{{Provider: "p", SettingsNs: "ns"}},
			want:    "non-empty provider",
		},
		{
			name:    "empty settingsNs",
			entries: []ConfigurableProvider{{Provider: "p", DisplayName: "P"}},
			want:    "non-empty provider",
		},
		{
			name: "duplicate provider",
			entries: []ConfigurableProvider{
				{Provider: "p", DisplayName: "P", SettingsNs: "ns"},
				{Provider: "p", DisplayName: "P2", SettingsNs: "ns2"},
			},
			want: "duplicate",
		},
		{
			name: "empty settingsPath segment",
			entries: []ConfigurableProvider{
				{Provider: "p", DisplayName: "P", SettingsNs: "ns", SettingsPath: []string{"a", ""}},
			},
			want: "empty settingsPath",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := rt.RegisterConfigurableProviders(c.entries); err == nil {
				t.Fatalf("expected error containing %q", c.want)
			} else if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v; want substring %q", err, c.want)
			}
			if got := rt.ListConfigurableProviders(); len(got) != 0 {
				t.Fatalf("directory mutated on validation failure: %d entries", len(got))
			}
		})
	}
}
