package agentloop

import (
	"context"
	"strings"
	"sync"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	compactionimageoffload "go-harness/core/compaction-image-offload"
	"go-harness/llm/llm"
)

// budgetAdapter declares a small request image bound and records what each
// request actually carried.
type budgetAdapter struct {
	budget int
	mu     sync.Mutex
	seen   [][]llm.Message
}

func (b *budgetAdapter) MaxRequestImageBytes(_, _ string) int { return b.budget }

func (b *budgetAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	b.mu.Lock()
	b.seen = append(b.seen, opts.Messages)
	b.mu.Unlock()
	return textTurn(yield, "ok")
}

func imagePrompt(ids ...string) llm.Message {
	blocks := []llm.ContentBlock{llm.NewTextBlock("look")}
	for _, id := range ids {
		blocks = append(blocks, llm.ContentBlock{Type: llm.BlockImage, AttachmentID: id, MediaType: "image/png", Bytes: 3000})
	}
	return llm.NewMessage(llm.RoleUser, blocks, llm.Source{Kind: llm.SourceUser})
}

func turnReasons(a agent.Agent) []string {
	var out []string
	for _, ev := range a.Session().Events() {
		if ev.Type == "turn/end" {
			if m, ok := ev.Data.(map[string]any); ok {
				if r, ok := m["reason"].(map[string]any); ok {
					kind, _ := r["kind"].(string)
					out = append(out, kind)
				}
			}
		}
	}
	return out
}

// TestImageOffloadRecoversOverBudgetRequest: a request whose retained images
// exceed the route's base64 bound triggers agent/request-error with
// IMAGE_OFFLOAD_REQUIRED; compaction-image-offload records an image/offload
// decision for the oldest occurrence and the step retries once, so the
// provider receives a placeholder for the oldest image and the turn
// completes. Later requests keep the omission.
func TestImageOffloadRecoversOverBudgetRequest(t *testing.T) {
	// Each 3000-byte image is 4000 base64 bytes; two fit in 8000, three do not.
	adapter := &budgetAdapter{budget: 8000}
	ctx := boot(t, adapter)
	if _, err := ctx.Plugin(compactionimageoffload.Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "img_offload", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(imagePrompt("sha256:old", "sha256:mid", "sha256:new")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	if got := turnReasons(a); len(got) != 1 || got[0] != "completed" {
		t.Fatalf("turn/end reasons = %v, want [completed]", got)
	}
	decisions := 0
	for _, ev := range a.Session().Events() {
		if ev.Type == "image/offload" {
			decisions++
		}
	}
	if decisions != 1 {
		t.Fatalf("image/offload decisions = %d, want 1", decisions)
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	if len(adapter.seen) != 1 {
		t.Fatalf("provider calls = %d, want 1 (the check runs before the provider)", len(adapter.seen))
	}
	var images, placeholders int
	for _, m := range adapter.seen[0] {
		for _, b := range m.Content {
			switch {
			case b.Type == llm.BlockImage:
				images++
			case b.Type == llm.BlockText && strings.Contains(b.Text, "image omitted to fit request image limits; sha256:old"):
				placeholders++
			}
		}
	}
	if images != 2 || placeholders != 1 {
		t.Fatalf("request carried %d images + %d placeholders, want 2 + 1 (oldest offloaded)", images, placeholders)
	}
}

// TestImageOffloadWithoutRecoveryFailsTurn: with no recovery listener the
// over-budget request ends the turn as an IMAGE_OFFLOAD_REQUIRED error and
// the provider is never called.
func TestImageOffloadWithoutRecoveryFailsTurn(t *testing.T) {
	adapter := &budgetAdapter{budget: 8000}
	ctx := boot(t, adapter)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "img_no_offload", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(imagePrompt("sha256:a", "sha256:b", "sha256:c")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	if got := turnReasons(a); len(got) != 1 || got[0] != "error" {
		t.Fatalf("turn/end reasons = %v, want [error]", got)
	}
	var code string
	for _, ev := range a.Session().Events() {
		if ev.Type == "turn/end" {
			m, _ := ev.Data.(map[string]any)
			r, _ := m["reason"].(map[string]any)
			e, _ := r["error"].(map[string]any)
			code, _ = e["code"].(string)
		}
	}
	if code != llm.CodeImageOffloadRequired {
		t.Fatalf("turn error code = %q, want %s", code, llm.CodeImageOffloadRequired)
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	if len(adapter.seen) != 0 {
		t.Fatalf("provider calls = %d, want 0", len(adapter.seen))
	}
}
