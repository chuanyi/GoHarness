// Wire + behavior tests for the llm-retry algorithm helpers.
package llmretry_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"go-harness/llm/llm"
	"go-harness/llm/llm-retry"
)

// TestLocalDelayExponentialCapped ensures exponential backoff caps at
// maxDelayMs (dsh localDelay contract).
func TestLocalDelayExponentialCapped(t *testing.T) {
	p := llmretry.RetryPolicy{
		Mode:           llmretry.ModeNormal,
		MaxRetries:     10,
		InitialDelayMs: 100,
		MaxDelayMs:     1000,
		JitterRatio:    0, // no jitter for deterministic assertions
	}
	// retry=1 → 100ms
	if got := llmretry.LocalDelay(p, 1); got != 100*time.Millisecond {
		t.Errorf("retry=1: got %v, want 100ms", got)
	}
	// retry=4 → 800ms
	if got := llmretry.LocalDelay(p, 4); got != 800*time.Millisecond {
		t.Errorf("retry=4: got %v, want 800ms", got)
	}
	// retry=10 → cap (100 * 2^9 = 51200ms > 1000ms → 1000ms)
	if got := llmretry.LocalDelay(p, 10); got != 1000*time.Millisecond {
		t.Errorf("retry=10 should cap: got %v, want 1000ms", got)
	}
}

// TestLocalDelayJitterBounds ensures the jittered delay stays within
// [base*(1-r), base*(1+r)].
func TestLocalDelayJitterBounds(t *testing.T) {
	p := llmretry.RetryPolicy{
		Mode:           llmretry.ModeNormal,
		MaxRetries:     5,
		InitialDelayMs: 1000,
		MaxDelayMs:     60000,
		JitterRatio:    0.25,
	}
	const baseMs = 1000
	const r = 0.25
	for i := 0; i < 50; i++ {
		d := llmretry.LocalDelay(p, 1)
		ms := float64(d) / float64(time.Millisecond)
		min := float64(baseMs) * (1 - r)
		max := float64(baseMs) * (1 + r)
		if ms < min-0.5 || ms > max+0.5 {
			t.Errorf("retry=1 out of jitter window: %v (expected [%v,%v])", d, min, max)
		}
	}
}

// TestRetryAfterDelayHonorsProviderHint ensures a provider Retry-After
// hint overrides the local delay when it fits, and that an over-cap hint
// on a normal policy rejects the retry.
func TestRetryAfterDelayHonorsProviderHint(t *testing.T) {
	p := llmretry.RetryPolicy{
		Mode:           llmretry.ModeNormal,
		MaxRetries:     5,
		InitialDelayMs: 500,
		MaxDelayMs:     10000,
		JitterRatio:    0,
	}
	// Hint within cap → use hint.
	d, ok := llmretry.RetryAfterDelay(p, 1, 2000)
	if !ok || d != 2000*time.Millisecond {
		t.Errorf("hint=2000: got (%v, %v), want (2000ms, true)", d, ok)
	}
	// Hint over cap on normal policy → skip retry.
	_, ok = llmretry.RetryAfterDelay(p, 1, 60000)
	if ok {
		t.Errorf("hint=60000 over cap on normal should reject retry")
	}
	// Hint over cap on always policy → use local delay.
	ap := p
	ap.Mode = llmretry.ModeAlways
	d, ok = llmretry.RetryAfterDelay(ap, 1, 60000)
	if !ok || d != 500*time.Millisecond {
		t.Errorf("always policy: hint=60000 should fall back to local: got (%v, %v)", d, ok)
	}
}

// TestIsRetryable ensures the policy's retryable-codes set gates retries.
func TestIsRetryable(t *testing.T) {
	p := llmretry.DefaultPolicy
	// The defaults must name the codes the adapters emit (they once said
	// RATE_LIMITED / SERVER_ERROR, which no adapter produces).
	for _, code := range []string{"EMPTY_RESPONSE", "RATE_LIMIT", "SERVER", "TIMEOUT", "TRANSPORT",
		llm.ErrorForStatus(429, ""), llm.ErrorForStatus(503, "")} {
		if !p.IsRetryable(code) {
			t.Errorf("%s should be retryable", code)
		}
	}
	for _, code := range []string{"INVALID_REQUEST", "AUTH", "QUOTA", "CONTEXT_WINDOW_EXCEEDED",
		llm.ErrorForStatus(400, ""), llm.ErrorForStatus(402, "")} {
		if p.IsRetryable(code) {
			t.Errorf("%s should NOT be retryable", code)
		}
	}
}

// TestCancellableDelayRespectsContext ensures ctx.Done() interrupts the
// wait (dsh cancellableDelay).
func TestCancellableDelayRespectsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if llmretry.CancellableDelay(ctx, 10*time.Second) {
		t.Errorf("cancelled ctx should not complete the wait") //nolint:misspell
	}
}

// TestCancellableDelayCompletes ensures a non-canceled ctx lets the
// wait complete.
func TestCancellableDelayCompletes(t *testing.T) {
	ctx := context.Background()
	if !llmretry.CancellableDelay(ctx, 5*time.Millisecond) {
		t.Errorf("non-cancelled ctx should complete the wait") //nolint:misspell
	}
}

// TestPolicyKeyStable ensures PolicyKey is deterministic across calls
// (dsh retryPolicyKey contract).
func TestPolicyKeyStable(t *testing.T) {
	p := llmretry.DefaultPolicy
	k1 := llmretry.PolicyKey(p)
	k2 := llmretry.PolicyKey(p)
	if k1 != k2 {
		t.Errorf("policy key should be stable: %q vs %q", k1, k2)
	}
	if !strings.Contains(k1, "normal") {
		t.Errorf("normal-mode key should mention mode: %q", k1)
	}
	// Always-mode produces a different key shape.
	ap := p
	ap.Mode = llmretry.ModeAlways
	if strings.Contains(llmretry.PolicyKey(ap), "normal") {
		t.Errorf("always-mode key should not mention normal")
	}
}

// TestDefaultPolicySensible pins the default policy values.
func TestDefaultPolicySensible(t *testing.T) {
	if llmretry.DefaultPolicy.Mode != llmretry.ModeNormal {
		t.Errorf("DefaultPolicy.Mode = %q", llmretry.DefaultPolicy.Mode)
	}
	if llmretry.DefaultPolicy.MaxRetries <= 0 {
		t.Errorf("DefaultPolicy.MaxRetries = %d", llmretry.DefaultPolicy.MaxRetries)
	}
	if len(llmretry.DefaultPolicy.RetryableCodes) == 0 {
		t.Errorf("DefaultPolicy.RetryableCodes should be non-empty")
	}
}
