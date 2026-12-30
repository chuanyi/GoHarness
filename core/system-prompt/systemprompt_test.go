package systemprompt

import (
	"strings"
	"testing"

	"gocordis/cordis"
)

func TestSectionsAssembleInOrder(t *testing.T) {
	ctx := cordis.New()
	sp := NewSystemPrompt(ctx)
	if _, err := sp.Section("base", "第一段"); err != nil {
		t.Fatal(err)
	}
	if _, err := sp.Section("extra", "第二段"); err != nil {
		t.Fatal(err)
	}
	out, err := sp.Assemble()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "<base>\n第一段\n</base>") || !strings.Contains(out, "<extra>\n第二段\n</extra>") {
		t.Fatalf("assemble output: %q", out)
	}
	if strings.Index(out, "base") > strings.Index(out, "extra") {
		t.Fatalf("sections out of order: %q", out)
	}
}

func TestAssembleWaterfallMutates(t *testing.T) {
	ctx := cordis.New()
	sp := NewSystemPrompt(ctx)
	if _, err := sp.Section("base", "正文"); err != nil {
		t.Fatal(err)
	}
	// A listener appends a fixed trailer around the fallback.
	if _, err := cordis.OnWaterfall(ctx, AssembleEvent, func(req *AssembleRequest, next func() (any, error)) (any, error) {
		res, err := next()
		req.Text += "\n\n<trailer>由中间件追加</trailer>"
		return res, err
	}); err != nil {
		t.Fatal(err)
	}
	out, err := sp.Assemble()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out, "<trailer>由中间件追加</trailer>") {
		t.Fatalf("waterfall mutation lost: %q", out)
	}
}

func TestSectionDisposeAndPromptChange(t *testing.T) {
	ctx := cordis.New()
	sp := NewSystemPrompt(ctx)
	fired := 0
	if _, err := cordis.On(ctx, PromptChange, func(struct{}) { fired++ }); err != nil {
		t.Fatal(err)
	}
	dispose, err := sp.Section("temp", "x")
	if err != nil {
		t.Fatal(err)
	}
	if fired != 1 {
		t.Fatalf("system-prompt/change fired %d times after add, want 1", fired)
	}
	dispose()
	if fired != 2 {
		t.Fatalf("system-prompt/change fired %d times after remove, want 2", fired)
	}
	out, err := sp.Assemble()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "temp") {
		t.Fatalf("section not removed: %q", out)
	}
}

// TestDynamicSectionPerAgent verifies that a Section registered with a
// func(agentID string) string callback is evaluated per AssembleFor and
// can return different text for different agents — the plan-mode
// plan:policy section relies on this to render only for sessions whose
// plan mode is on (per dsh packages/core/system-prompt + plan-mode/src/
// index.ts:212-220).
func TestDynamicSectionPerAgent(t *testing.T) {
	ctx := cordis.New()
	sp := NewSystemPrompt(ctx)
	_, err := sp.Section("static", "always-here")
	if err != nil {
		t.Fatal(err)
	}
	_, err = sp.Section("dynamic", func(agentID string) string {
		if agentID == "agent-A" {
			return "for-A"
		}
		if agentID == "agent-B" {
			return "for-B"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}

	// agent-A sees both static + dynamic-A
	outA, err := sp.AssembleFor("agent-A")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outA, "for-A") {
		t.Fatalf("agent-A missing dynamic text: %q", outA)
	}
	if strings.Contains(outA, "for-B") {
		t.Fatalf("agent-A saw agent-B text: %q", outA)
	}

	// agent-B sees static + dynamic-B
	outB, err := sp.AssembleFor("agent-B")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outB, "for-B") {
		t.Fatalf("agent-B missing dynamic text: %q", outB)
	}
	if strings.Contains(outB, "for-A") {
		t.Fatalf("agent-B saw agent-A text: %q", outB)
	}

	// empty agentID hides the dynamic section (it filters to "")
	outEmpty, err := sp.AssembleFor("")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(outEmpty, "for-") {
		t.Fatalf("empty agentID should hide dynamic section: %q", outEmpty)
	}
	if !strings.Contains(outEmpty, "always-here") {
		t.Fatalf("empty agentID lost static section: %q", outEmpty)
	}
}

// TestDynamicSectionDispose verifies that a func-typed Section can be
// disposed correctly via the unique ID — the disposer no longer
// compares text (Go cannot compare func values with ==).
func TestDynamicSectionDispose(t *testing.T) {
	ctx := cordis.New()
	sp := NewSystemPrompt(ctx)
	dispose, err := sp.Section("plan:policy", func(string) string { return "should-not-render" })
	if err != nil {
		t.Fatal(err)
	}
	out, err := sp.AssembleFor("a1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "should-not-render") {
		t.Fatalf("dynamic section not rendered before dispose: %q", out)
	}
	dispose()
	out, err = sp.AssembleFor("a1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "should-not-render") || strings.Contains(out, "plan:policy") {
		t.Fatalf("dynamic section not disposed: %q", out)
	}
}
