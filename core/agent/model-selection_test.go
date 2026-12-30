package agent

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
)

func testSession(t *testing.T) *session.Session {
	t.Helper()
	st := session.NewStore(cordis.New())
	return st.Prepare("sel_test", session.PrepareOptions{})
}

func TestFoldLastRequestConfigNested(t *testing.T) {
	s := testSession(t)
	s.Append("request/header", map[string]any{
		"header": map[string]any{"config": map[string]any{
			"provider": "p1", "model": "m1", "reasoningEffort": "high",
		}},
	})
	// A later header wins.
	s.Append("request/header", map[string]any{
		"header": map[string]any{"config": map[string]any{
			"provider": "p2", "model": "m2", "reasoningEffort": "",
		}},
	})
	p, m, e, ok := FoldLastRequestConfig(s)
	if !ok || p != "p2" || m != "m2" || e != "" {
		t.Fatalf("fold = %q %q %q ok=%v", p, m, e, ok)
	}
}

func TestFoldLastRequestConfigFlatAndAbsent(t *testing.T) {
	s := testSession(t)
	if _, _, _, ok := FoldLastRequestConfig(s); ok {
		t.Fatalf("no header should fold to ok=false")
	}
	s.Append("request/header", map[string]any{"provider": "flatp", "model": "flatm"})
	p, m, _, ok := FoldLastRequestConfig(s)
	if !ok || p != "flatp" || m != "flatm" {
		t.Fatalf("flat fold = %q %q ok=%v", p, m, ok)
	}
}

func TestModelSelectionRefPickIsStickyOverFallback(t *testing.T) {
	fallbackCalls := 0
	ref := &ModelSelectionRef{fallback: func() ModelSelection {
		fallbackCalls++
		return ModelSelection{Provider: "fallback", Model: "fm"}
	}}

	// Unset → fallback.
	if got := ref.Current(); got.Provider != "fallback" {
		t.Fatalf("unset current = %+v", got)
	}
	// Pick sticks across reads.
	ref.Set(ModelSelection{Provider: "picked", Model: "pm", ReasoningEffort: "max"})
	for range 3 {
		if got := ref.Current(); got.Provider != "picked" || got.Model != "pm" || got.ReasoningEffort != "max" {
			t.Fatalf("picked current = %+v", got)
		}
	}
	if fallbackCalls != 1 {
		t.Fatalf("fallback called %d times; a live pick must not consult it", fallbackCalls)
	}
}

func TestNewModelSelectionRefFallbackOrder(t *testing.T) {
	// A fake agent whose session has one request/header and creation options.
	s := testSession(t)
	a := &fakeSelAgent{sess: s, opts: CreateAgentOptions{Provider: "createp", Model: "createm"}}

	// No header yet → creation options.
	ref := NewModelSelectionRef(a)
	if got := ref.Current(); got.Provider != "createp" || got.Model != "createm" {
		t.Fatalf("creation fallback = %+v", got)
	}

	// A logged header takes precedence over creation options.
	s.Append("request/header", map[string]any{
		"header": map[string]any{"config": map[string]any{"provider": "hp", "model": "hm", "reasoningEffort": "high"}},
	})
	if got := NewModelSelectionRef(a).Current(); got.Provider != "hp" || got.Model != "hm" || got.ReasoningEffort != "high" {
		t.Fatalf("header fallback = %+v", got)
	}
}

// TestNewModelSelectionRefWithLiveDefault covers the three-tier fallback
// chain that drives the in-session model-switch fix (2026-09 model-switch
// bug): the agent's live settings default sits between the durable
// last-request/header and the frozen creation options.
func TestNewModelSelectionRefWithLiveDefault(t *testing.T) {
	s := testSession(t)
	a := &fakeSelAgent{sess: s, opts: CreateAgentOptions{Provider: "createp", Model: "createm"}}

	// Tier 2 — liveDefault with no prior header → live value.
	ref := NewModelSelectionRefWithLiveDefault(a, func() (string, string, string, bool) {
		return "livep", "livem", "low", true
	})
	if got := ref.Current(); got.Provider != "livep" || got.Model != "livem" || got.ReasoningEffort != "low" {
		t.Fatalf("live fallback = %+v", got)
	}

	// Tier 1 — a logged request/header overrides the live default.
	s.Append("request/header", map[string]any{
		"header": map[string]any{"config": map[string]any{"provider": "hp", "model": "hm"}},
	})
	if got := ref.Current(); got.Provider != "hp" || got.Model != "hm" {
		t.Fatalf("header still wins over live = %+v", got)
	}

	// Without a live default (nil) and without a header → creation options.
	s2 := testSession(t)
	a2 := &fakeSelAgent{sess: s2, opts: CreateAgentOptions{Provider: "createp", Model: "createm"}}
	if got := NewModelSelectionRefWithLiveDefault(a2, nil).Current(); got.Provider != "createp" || got.Model != "createm" {
		t.Fatalf("legacy fallback = %+v", got)
	}

	// Live default returning ok=false skips the live tier → creation options.
	s3 := testSession(t)
	a3 := &fakeSelAgent{sess: s3, opts: CreateAgentOptions{Provider: "createp", Model: "createm"}}
	liveCalls := 0
	ref3 := NewModelSelectionRefWithLiveDefault(a3, func() (string, string, string, bool) {
		liveCalls++
		return "", "", "", false
	})
	if got := ref3.Current(); got.Provider != "createp" || got.Model != "createm" {
		t.Fatalf("ok=false fallback = %+v", got)
	}
	if liveCalls != 1 {
		t.Fatalf("live called %d times", liveCalls)
	}

	// Live default returning empty provider/model also skips — guards
	// against a half-initialized agentdefaultmodel where the live getter
	// succeeds but returns empty strings.
	s4 := testSession(t)
	a4 := &fakeSelAgent{sess: s4, opts: CreateAgentOptions{Provider: "createp", Model: "createm"}}
	ref4 := NewModelSelectionRefWithLiveDefault(a4, func() (string, string, string, bool) {
		return "", "", "low", true
	})
	if got := ref4.Current(); got.Provider != "createp" {
		t.Fatalf("empty-provider fallback = %+v", got)
	}
}

// TestModelSelectionRefSetFallback exercises the host-layer upgrade path:
// Factory.CreateAgent installs the hook with a basic ref, then the
// session-controller swaps in a settings-live fallback without re-installing.
func TestModelSelectionRefSetFallback(t *testing.T) {
	s := testSession(t)
	a := &fakeSelAgent{sess: s, opts: CreateAgentOptions{Provider: "createp", Model: "createm"}}
	ref := NewModelSelectionRef(a)
	if got := ref.Current(); got.Provider != "createp" {
		t.Fatalf("basic ref = %+v", got)
	}
	ref.SetFallback(func() ModelSelection {
		return ModelSelection{Provider: "livep", Model: "livem"}
	})
	if got := ref.Current(); got.Provider != "livep" || got.Model != "livem" {
		t.Fatalf("after SetFallback = %+v", got)
	}
	// Picked still wins over the new fallback.
	ref.Set(ModelSelection{Provider: "pickedp", Model: "pickedm"})
	if got := ref.Current(); got.Provider != "pickedp" {
		t.Fatalf("pick over new fallback = %+v", got)
	}
}

// fakeSelAgent is a minimal Agent for selection-ref fallback tests.
type fakeSelAgent struct {
	Agent
	sess *session.Session
	opts CreateAgentOptions
}

func (f *fakeSelAgent) Session() *session.Session   { return f.sess }
func (f *fakeSelAgent) Options() CreateAgentOptions { return f.opts }
