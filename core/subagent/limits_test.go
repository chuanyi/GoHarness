package subagent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go-harness/llm/llm"
)

func TestActivationPoolCapacity(t *testing.T) {
	p := &activationPool{}
	r1, err := p.reserve(2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.reserve(2); err != nil {
		t.Fatal(err)
	}
	_, err = p.reserve(2)
	var se *SubagentError
	if !errors.As(err, &se) || se.Code != ErrActivationLimitReached ||
		!strings.Contains(err.Error(), "subagent limit reached (active child limit: 2)") {
		t.Fatalf("third reserve = %v", err)
	}
	r1()
	r1() // idempotent
	if _, err := p.reserve(2); err != nil {
		t.Fatalf("released slot not reusable: %v", err)
	}
}

func TestLimitsDefaultsConfigAndResolveMaxDepth(t *testing.T) {
	l := newLimits(nil)
	if l.MaxDepth() != DefaultMaxDepth || l.MaxActiveSubagents() != DefaultMaxActiveSubagents {
		t.Fatalf("defaults = %d/%d", l.MaxDepth(), l.MaxActiveSubagents())
	}
	l = newLimits(map[string]any{"maxDepth": 3, "maxActiveSubagents": float64(2)})
	if l.MaxDepth() != 3 || l.MaxActiveSubagents() != 2 {
		t.Fatalf("config = %d/%d", l.MaxDepth(), l.MaxActiveSubagents())
	}
	r := &Runtime{limits: l}
	if d := r.ResolveMaxDepth(nil); d == nil || *d != 3 {
		t.Fatalf("omitted → live setting, got %v", d)
	}
	if d := r.ResolveMaxDepth(5); d == nil || *d != 5 {
		t.Fatalf("explicit tool limit wins, got %v", d)
	}
	if d := r.ResolveMaxDepth("provider-managed"); d != nil {
		t.Fatalf("provider-managed → nil, got %v", *d)
	}
	for _, bad := range []map[string]any{{"maxDepth": -1}, {"maxActiveSubagents": 0}, {"maxDepth": 1.5}, {"maxDepth": "x"}} {
		if validateLimits(bad) == nil {
			t.Fatalf("validateLimits accepted %v", bad)
		}
	}
	if err := validateLimits(map[string]any{"maxDepth": 0, "maxActiveSubagents": float64(1)}); err != nil {
		t.Fatal(err)
	}
}

// TestStartContinuableRespectsActiveLimit: materialize reserves a slot in
// the parent's pool before reconstruction, so a full pool rejects the
// start with the dsh limit error and leaves no child.
func TestStartContinuableRespectsActiveLimit(t *testing.T) {
	h := bootContinuable(t, &contTextAdapter{})
	h.subs.continuations.maxActive = func() int { return 0 }
	parent := h.parent(t, "parent_limit")
	_, err := h.subs.StartContinuable(&ContinuableStartSpec{
		Provider: "spawn",
		Label:    "x",
		Request: &StartRequest{
			Parent: parent,
			Prompt: []llm.ContentBlock{llm.NewTextBlock("任务")},
			Signal: context.Background(),
		},
		Signal: context.Background(),
	})
	var se *SubagentError
	if !errors.As(err, &se) || se.Code != ErrActivationLimitReached {
		t.Fatalf("start under a full pool = %v", err)
	}
}
