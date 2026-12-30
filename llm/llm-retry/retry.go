// Package llmretry is the Go port of @deepseek-ai/dsh-llm-retry: the
// provider-routed model-request retry algorithm with exponential backoff
// + jitter, plus the cancellable delay helper.
//
// This package ships the algorithm and types today. The full plugin —
// which listens on the agent-loop `agent/request-error` event, persists
// per-step retry state through `sessionProjections`, and emits the
// `llm/retry` + `llm/retry-started` session events — depends on the
// sessionProjections seam (P1-7) and the agent-loop request-error event
// (deferred). Once those land, the `Plugin()` entry can register the
// full listener; the helpers here stay as the public surface.
package llmretry

import (
	"context"
	"math"
	"math/rand"
	"time"

	"go-harness/llm/llm"
)

// RetryMode is the retry strategy (dsh ResolvedRetryPolicy.mode).
type RetryMode string

const (
	// ModeAlways retries indefinitely until the policy signal aborts.
	ModeAlways RetryMode = "always"
	// ModeNormal retries up to MaxRetries for the configured codes.
	ModeNormal RetryMode = "normal"
)

// RetryPolicy is the resolved policy carried by a provider route (dsh
// ResolvedRetryPolicy).
type RetryPolicy struct {
	Mode           RetryMode
	MaxRetries     int
	RetryableCodes []string
	InitialDelayMs int
	MaxDelayMs     int
	JitterRatio    float64 // 0..0.5; 0 = no jitter
}

// DefaultPolicy is the standard policy (dsh default): normal mode, up to
// 5 retries, retryable empty-response / 429 / 5xx / timeout / transport
// codes (dsh DEFAULT_RETRYABLE_CODES — the llm.Code* values the adapters
// actually emit), 500 ms initial delay, 30 s max, 20% jitter.
var DefaultPolicy = RetryPolicy{
	Mode:       ModeNormal,
	MaxRetries: 5,
	RetryableCodes: []string{
		llm.CodeEmptyResponse, llm.CodeRateLimit, llm.CodeServer, llm.CodeTimeout, llm.CodeNetwork,
	},
	InitialDelayMs: 500,
	MaxDelayMs:     30000,
	JitterRatio:    0.2,
}

// LocalDelay returns the backoff (ms) for retry #N (1-indexed) using the
// policy's exponential + jitter (dsh localDelay).
//
// The exponential component caps at maxDelayMs; the jitter scales the
// base by [1 - jitterRatio, 1 + jitterRatio]; the result is capped at
// maxDelayMs.
func LocalDelay(policy RetryPolicy, retry int) time.Duration {
	if retry < 1 {
		retry = 1
	}
	exponent := retry - 1
	if exponent > 1024 {
		exponent = 1024
	}
	expMs := float64(policy.InitialDelayMs) * math.Pow(2, float64(exponent))
	if expMs > float64(policy.MaxDelayMs) {
		expMs = float64(policy.MaxDelayMs)
	}
	jitter := 1.0 - policy.JitterRatio + 2*policy.JitterRatio*rand.Float64()
	d := expMs * jitter
	if d > float64(policy.MaxDelayMs) {
		d = float64(policy.MaxDelayMs)
	}
	if d < 0 {
		d = 0
	}
	return time.Duration(d) * time.Millisecond
}

// RetryAfterDelay picks the larger of (LocalDelay) and providerRetryAfterMs
// up to MaxDelayMs; if providerRetryAfterMs exceeds MaxDelayMs on a
// `normal` policy, returns ok=false (dsh recovers: caller should skip
// retry). Always returns ok=true for `always` policy.
func RetryAfterDelay(policy RetryPolicy, retry int, providerRetryAfterMs int64) (time.Duration, bool) {
	if providerRetryAfterMs > 0 {
		if providerRetryAfterMs > int64(policy.MaxDelayMs) {
			if policy.Mode == ModeNormal {
				return 0, false
			}
			return LocalDelay(policy, retry), true
		}
		return time.Duration(providerRetryAfterMs) * time.Millisecond, true
	}
	return LocalDelay(policy, retry), true
}

// IsRetryable reports whether the policy should retry after a failure
// with the given code (dsh retryableCodes check).
func (p RetryPolicy) IsRetryable(code string) bool {
	for _, c := range p.RetryableCodes {
		if c == code {
			return true
		}
	}
	return false
}

// CancellableDelay waits for delay unless ctx cancels, in which case
// it returns false. dsh cancellableDelay.
func CancellableDelay(ctx context.Context, delay time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// PolicyKey is the stable identity of a policy (dsh retryPolicyKey).
// Used to key retry state per provider + policy.
func PolicyKey(p RetryPolicy) string {
	if p.Mode == ModeAlways {
		return join("always", p.MaxDelayMs, p.JitterRatio)
	}
	codes := append([]string(nil), p.RetryableCodes...)
	sortStrings(codes)
	return join("normal", p.MaxRetries, joinCodes(codes), p.InitialDelayMs, p.MaxDelayMs, p.JitterRatio)
}

func join(parts ...any) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "|"
		}
		out += formatAny(p)
	}
	return out
}

func joinCodes(codes []string) string {
	out := ""
	for i, c := range codes {
		if i > 0 {
			out += ","
		}
		out += c
	}
	return out
}

func formatAny(v any) string {
	switch x := v.(type) {
	case int:
		return itoa(x)
	case float64:
		return ftoa(x)
	case string:
		return x
	default:
		return "?"
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	negative := n < 0
	if negative {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if negative {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func ftoa(f float64) string {
	intPart := int(f)
	f = math.Abs(f)
	fracPos := int(f*100) % 100
	return itoa(intPart) + "." + pad2(fracPos)
}

func pad2(n int) string {
	if n < 10 {
		return "0" + itoa(n)
	}
	return itoa(n)
}

// sortStrings is a tiny in-place insertion sort for short slices (the
// retryable-codes list is typically < 10 entries).
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}
