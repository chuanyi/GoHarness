package compactionbasic

import (
	"context"
	"fmt"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/attachment"
	attachmentlocal "go-harness/core/attachment-local"
	"go-harness/llm/llm"
)

// imageSumAdapter behaves like a real adapter: an image block without a
// resolver is rejected (openaicompat / anthropic / responses all do), and
// it records which images reached it.
type imageSumAdapter struct {
	sumAdapter
	budget    int
	sawImages int
	offloaded int
}

func (s *imageSumAdapter) MaxRequestImageBytes(_, _ string) int { return s.budget }

func (s *imageSumAdapter) Stream(ctx context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	for _, m := range opts.Messages {
		for _, b := range m.Content {
			if b.Type == llm.BlockImage {
				if opts.ResolveImage == nil {
					return fmt.Errorf("image content present but ResolveImage is nil")
				}
				s.sawImages++
			}
			if b.Type == llm.BlockText && len(b.Text) > 20 && b.Text[:20] == "[image omitted to fi" {
				s.offloaded++
			}
		}
	}
	return s.sumAdapter.Stream(ctx, opts, yield)
}

// TestSummaryRequestResolvesAndBudgetsImages: summarizing a region that
// holds images must pass the attachment image resolver (before the fix the
// summary request carried none and every real adapter rejected it, so
// compaction after read_image always failed), and a region over the route's
// image budget offloads its oldest images request-locally.
func TestSummaryRequestResolvesAndBudgetsImages(t *testing.T) {
	ctx := cordis.New()
	if _, err := ctx.Plugin(llm.Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	store, err := attachmentlocal.NewForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide(attachment.ServiceName, attachment.Store(store), nil); err != nil {
		t.Fatal(err)
	}
	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	adapter := &imageSumAdapter{budget: 4000} // one 3000-byte image (4000 base64) fits
	if _, err := llmrt.RegisterAdapter([]string{"test"}, adapter); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(Plugin(), map[string]any{"contextWindow": 400}); err != nil {
		t.Fatal(err)
	}
	eng, _ := cordis.GetAs[*Engine](ctx, "compaction")
	a := &fakeAgent{sess: newTestSession(t, "img"), status: "idle", actx: ctx, opts: agent.CreateAgentOptions{Provider: "test", Model: "m"}}
	image := func(id string) llm.ContentBlock {
		return llm.ContentBlock{Type: llm.BlockImage, AttachmentID: id, MediaType: "image/png", Bytes: 3000}
	}
	msgs := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{image("sha256:a"), image("sha256:b")}}}
	if _, err := eng.summarizeFor(a)(msgs, "", nil, "img", context.Background()); err != nil {
		t.Fatalf("summary with images failed: %v", err)
	}
	if adapter.sawImages != 1 || adapter.offloaded != 1 {
		t.Fatalf("summary request carried %d images + %d placeholders, want 1 + 1", adapter.sawImages, adapter.offloaded)
	}
}
