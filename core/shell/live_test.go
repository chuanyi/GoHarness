package shell

import (
	"testing"
	"time"
)

// TestLiveConfigAppliesPerCall: a settings write reaches the next
// command without a restart (dsh volatile LocalBashExecutor Config).
func TestLiveConfigAppliesPerCall(t *testing.T) {
	rt := NewLocalRuntime(t.TempDir(), nil)
	section := map[string]any{"timeoutMs": float64(5000), "maxTimeoutMs": 8000}
	rt.Live = func() LiveConfig { return liveFrom(section) }
	if got := rt.ResolveTimeout(0); got != 5*time.Second {
		t.Fatalf("default timeout = %v", got)
	}
	if got := rt.ResolveTimeout(60000); got != 8*time.Second {
		t.Fatalf("capped timeout = %v", got)
	}
	section = map[string]any{"timeoutMs": 1500, "maxOutputBytes": 100}
	if got := rt.ResolveTimeout(0); got != 1500*time.Millisecond {
		t.Fatalf("timeout after live write = %v", got)
	}
	if got := rt.Effective().MaxOutputBytes; got != 100 {
		t.Fatalf("maxOutputBytes after live write = %d", got)
	}
	if validateShellSettings(map[string]any{"timeoutMs": -1}) == nil || validateShellSettings(map[string]any{"graceMs": 1.5}) == nil {
		t.Fatal("invalid budgets must be rejected")
	}
}
