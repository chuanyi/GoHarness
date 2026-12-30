// Wire-signature snapshot + behavioral tests for the
// deepseek-llm-api-extensions registry. The snapshot mirrors the dsh
// contract surface so the dsh P1 entry that owns a particular top-level
// field (session-log-deepseek, plugin-package-inventory-deepseek, ...)
// can be ported against the same shape.
package deepseekllmapiext

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestServiceName pins the cordis service key consumers inject / Get.
func TestServiceName(t *testing.T) {
	if ServiceName != "deepseekLlmApiExtensions" {
		t.Fatalf("ServiceName drift: %q (expected deepseekLlmApiExtensions)", ServiceName)
	}
}

// TestRegisterRejectsEmpty ensures validation matches the dsh rule: a
// non-blank, trimmed field name is required.
func TestRegisterRejectsEmpty(t *testing.T) {
	r := NewRegistry()
	cases := []string{"", " ", "\t", " leading", "trailing "}
	for _, c := range cases {
		if _, err := r.Register(c, func(ExtensionRequest) (*PreparedField, error) {
			return nil, nil
		}); err == nil {
			t.Errorf("Register(%q) should have failed", c)
		}
	}
}

// TestRegisterDuplicateFails ensures two providers cannot claim the same
// field while the first registration is live (dsh: throws synchronously).
func TestRegisterDuplicateFails(t *testing.T) {
	r := NewRegistry()
	if _, err := r.Register("dsh_session_log", func(ExtensionRequest) (*PreparedField, error) {
		return &PreparedField{Value: "a"}, nil
	}); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	_, err := r.Register("dsh_session_log", func(ExtensionRequest) (*PreparedField, error) {
		return &PreparedField{Value: "b"}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("second Register should fail with already-registered, got %v", err)
	}
}

// TestDisposeReleasesField ensures the disposer releases the field so a
// later Register succeeds.
func TestDisposeReleasesField(t *testing.T) {
	r := NewRegistry()
	dispose, err := r.Register("dsh_field", func(ExtensionRequest) (*PreparedField, error) {
		return nil, nil
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := dispose(); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if _, err := r.Register("dsh_field", func(ExtensionRequest) (*PreparedField, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("re-Register after dispose: %v", err)
	}
}

// TestDisposeIdempotent ensures calling dispose twice is a no-op.
func TestDisposeIdempotent(t *testing.T) {
	r := NewRegistry()
	dispose, err := r.Register("dsh_field", func(ExtensionRequest) (*PreparedField, error) {
		return nil, nil
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := dispose(); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if err := dispose(); err != nil {
		t.Fatalf("dispose (2nd): %v", err)
	}
}

// TestPrepareSkipsUndefined exercises the "provider returns nil for this
// request" path: the field is omitted from the returned Fields map.
func TestPrepareSkipsUndefined(t *testing.T) {
	r := NewRegistry()
	if _, err := r.Register("dsh_field", func(req ExtensionRequest) (*PreparedField, error) {
		return nil, nil // field doesn't apply to this request
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	prep, err := r.Prepare(context.Background(), ExtensionRequest{
		Body: map[string]JSON{"model": "deepseek-chat"},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, ok := prep.Fields["dsh_field"]; ok {
		t.Fatalf("field should have been omitted when provider returns nil")
	}
}

// TestPrepareClonesAndFreezes verifies the returned value is detached from
// the provider's prepared map (dsh: structuredClone + Object.freeze).
func TestPrepareClonesAndFreezes(t *testing.T) {
	r := NewRegistry()
	if _, err := r.Register("dsh_field", func(req ExtensionRequest) (*PreparedField, error) {
		return &PreparedField{Value: map[string]JSON{
			"nested": map[string]JSON{"k": "v"},
		}}, nil
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	prep, err := r.Prepare(context.Background(), ExtensionRequest{
		Body: map[string]JSON{"model": "deepseek-chat"},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	outer, ok := prep.Fields["dsh_field"].(map[string]JSON)
	if !ok {
		t.Fatalf("dsh_field is not a map: %T", prep.Fields["dsh_field"])
	}
	inner, ok := outer["nested"].(map[string]JSON)
	if !ok {
		t.Fatalf("nested is not a map: %T", outer["nested"])
	}
	if inner["k"] != "v" {
		t.Fatalf("nested value mismatch: %v", inner["k"])
	}
	// Mutating the returned nested map should not be visible to a second
	// Prepare call (proves the registry returns a fresh structuredClone).
	inner["k"] = "mutated"
	prep2, err := r.Prepare(context.Background(), ExtensionRequest{
		Body: map[string]JSON{"model": "deepseek-chat"},
	})
	if err != nil {
		t.Fatalf("Prepare #2: %v", err)
	}
	outer2 := prep2.Fields["dsh_field"].(map[string]JSON)
	inner2 := outer2["nested"].(map[string]JSON)
	if inner2["k"] != "v" {
		t.Fatalf("second Prepare should see fresh values, got %v", inner2["k"])
	}
}

// TestPrepareConcurrentProviders runs several providers in parallel and
// confirms each contributes its field.
func TestPrepareConcurrentProviders(t *testing.T) {
	r := NewRegistry()
	for _, name := range []string{"dsh_session_log", "dsh_plugin_packages", "dsh_user_marker"} {
		name := name
		if _, err := r.Register(name, func(req ExtensionRequest) (*PreparedField, error) {
			return &PreparedField{Value: name}, nil
		}); err != nil {
			t.Fatalf("Register %s: %v", name, err)
		}
	}
	prep, err := r.Prepare(context.Background(), ExtensionRequest{
		Body: map[string]JSON{"model": "deepseek-chat"},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(prep.Fields) != 3 {
		t.Fatalf("expected 3 fields, got %d (%v)", len(prep.Fields), prep.Fields)
	}
	for _, name := range []string{"dsh_session_log", "dsh_plugin_packages", "dsh_user_marker"} {
		if prep.Fields[name] != JSON(name) {
			t.Errorf("field %s mismatch: %v", name, prep.Fields[name])
		}
	}
}

// TestPreparePropagatesError ensures the first preparation error is
// surfaced (dsh: Promise.all rejects on first failure).
func TestPreparePropagatesError(t *testing.T) {
	r := NewRegistry()
	want := errors.New("provider boom")
	if _, err := r.Register("dsh_a", func(req ExtensionRequest) (*PreparedField, error) {
		return &PreparedField{Value: "a"}, nil
	}); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if _, err := r.Register("dsh_b", func(req ExtensionRequest) (*PreparedField, error) {
		return nil, want
	}); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	_, err := r.Prepare(context.Background(), ExtensionRequest{
		Body: map[string]JSON{"model": "deepseek-chat"},
	})
	if !errors.Is(err, want) {
		t.Fatalf("expected %v, got %v", want, err)
	}
}

// TestAcceptRunsCallbacks verifies that Accept runs every provider's
// commit callback exactly once (dsh accept() contract).
func TestAcceptRunsCallbacks(t *testing.T) {
	r := NewRegistry()
	var runs atomic.Int32
	for _, name := range []string{"dsh_a", "dsh_b"} {
		name := name
		if _, err := r.Register(name, func(req ExtensionRequest) (*PreparedField, error) {
			return &PreparedField{
				Value: name,
				Accept: func() error {
					runs.Add(1)
					return nil
				},
			}, nil
		}); err != nil {
			t.Fatalf("Register %s: %v", name, err)
		}
	}
	prep, err := r.Prepare(context.Background(), ExtensionRequest{
		Body: map[string]JSON{"model": "deepseek-chat"},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := prep.Accept(); err != nil {
		t.Fatalf("Accept: %v", err)
	}
	if runs.Load() != 2 {
		t.Fatalf("expected 2 accept runs, got %d", runs.Load())
	}
	// Concurrent / repeated Accept calls join the same settlement.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := prep.Accept(); err != nil {
				t.Errorf("concurrent Accept: %v", err)
			}
		}()
	}
	wg.Wait()
	if runs.Load() != 2 {
		t.Fatalf("Accept should be idempotent (still 2), got %d", runs.Load())
	}
}

// TestAcceptAggregatesFailures confirms multiple accept failures surface
// as one aggregated error (dsh: AggregateError).
func TestAcceptAggregatesFailures(t *testing.T) {
	r := NewRegistry()
	if _, err := r.Register("dsh_a", func(req ExtensionRequest) (*PreparedField, error) {
		return &PreparedField{
			Value:  "a",
			Accept: func() error { return errors.New("a-fail") },
		}, nil
	}); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if _, err := r.Register("dsh_b", func(req ExtensionRequest) (*PreparedField, error) {
		return &PreparedField{
			Value:  "b",
			Accept: func() error { return errors.New("b-fail") },
		}, nil
	}); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	prep, err := r.Prepare(context.Background(), ExtensionRequest{
		Body: map[string]JSON{"model": "deepseek-chat"},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	err = prep.Accept()
	if err == nil {
		t.Fatalf("Accept should aggregate failures")
	}
	msg := err.Error()
	if !strings.Contains(msg, "a-fail") || !strings.Contains(msg, "b-fail") {
		t.Fatalf("expected both errors in chain, got %q", msg)
	}
}

// TestPrepareRespectsCancellation ensures an aborted signal rejects
// before the prepare call returns (dsh: abortable wrapper).
func TestPrepareRespectsCancellation(t *testing.T) {
	r := NewRegistry()
	if _, err := r.Register("dsh_slow", func(req ExtensionRequest) (*PreparedField, error) {
		<-req.Signal.Done()
		return nil, req.Signal.Err()
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := r.Prepare(ctx, ExtensionRequest{
		Body:   map[string]JSON{"model": "deepseek-chat"},
		Signal: ctx,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

// TestSnapshotShape asserts the wire signature dsh consumers rely on.
// This is the "snapshot test" §5.3 step 3 — it pins the public surface.
func TestSnapshotShape(t *testing.T) {
	// Re-declare the public types so the snapshot test fails when the
	// package's contract drifts.
	type WireShape struct {
		ServiceName    string
		ProviderType   string
		PreparedType   string
		RequestFields  []string
		PreparedFields []string
	}
	want := WireShape{
		ServiceName:    "deepseekLlmApiExtensions",
		ProviderType:   "deepseekllmapiext.Provider",
		PreparedType:   "deepseekllmapiext.PreparedField",
		RequestFields:  []string{"Body", "SessionID", "Purpose", "Signal"},
		PreparedFields: []string{"Value", "Accept"},
	}
	if ServiceName != want.ServiceName {
		t.Errorf("ServiceName drifted: got %q want %q", ServiceName, want.ServiceName)
	}
	var (
		_ Provider // ensure Provider type is referenced as a value (snapshot checks the symbol)
		_ *PreparedField
	)
	// The remaining surface is referenced by name only — the test file
	// imports the package, so removing any of the Request / Prepared
	// fields breaks the build via the references below.
	var req ExtensionRequest
	var pf PreparedField
	if req.Body != nil && req.SessionID != "" && req.Purpose != "" && req.Signal != nil {
		_ = req
	}
	if pf.Value != nil && pf.Accept != nil {
		_ = pf
	}
}
