package subagentmodelselection

import (
	"errors"
	"strings"
	"testing"
)

func TestAllowedModelRoute_KeyAndString(t *testing.T) {
	r := AllowedModelRoute{Provider: "deepseek-official", Model: "deepseek-v4-flash"}
	if got, want := r.String(), "deepseek-official/deepseek-v4-flash"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
	// NUL separator is the stable identity: it survives a provider name
	// that embeds "/model" because no real provider id contains NUL.
	if !strings.Contains(r.Key(), "\x00") {
		t.Fatalf("Key() should contain NUL separator; got %q", r.Key())
	}
	// Equal-looking routes with embedded slashes still produce different
	// keys when providers differ.
	a := AllowedModelRoute{Provider: "a/b", Model: "c"}
	b := AllowedModelRoute{Provider: "a", Model: "b/c"}
	if a.Key() == b.Key() {
		t.Fatalf("Key() should distinguish a/b/c from a/b/c with different splits; both = %q", a.Key())
	}
}

func TestValidateAllowedModelRoutes(t *testing.T) {
	cases := []struct {
		name    string
		routes  []AllowedModelRoute
		wantErr string // empty means no error
	}{
		{
			name: "valid distinct routes",
			routes: []AllowedModelRoute{
				{Provider: "p1", Model: "m1"},
				{Provider: "p2", Model: "m2"},
			},
		},
		{
			name:   "empty slice is valid",
			routes: nil,
		},
		{
			name: "empty provider rejected",
			routes: []AllowedModelRoute{
				{Provider: "", Model: "m1"},
			},
			wantErr: "non-empty provider and model",
		},
		{
			name: "empty model rejected",
			routes: []AllowedModelRoute{
				{Provider: "p1", Model: ""},
			},
			wantErr: "non-empty provider and model",
		},
		{
			name: "duplicate route rejected",
			routes: []AllowedModelRoute{
				{Provider: "p1", Model: "m1"},
				{Provider: "p1", Model: "m1"},
			},
			wantErr: `repeats route "p1/m1"`,
		},
		{
			name: "duplicate cross-shape is allowed",
			routes: []AllowedModelRoute{
				{Provider: "p1/m1", Model: "x"},
				{Provider: "p1", Model: "m1/x"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateAllowedModelRoutes(tc.routes)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestModelSelectionPolicy_IsAllowed(t *testing.T) {
	policy := &ModelSelectionPolicy{Routes: []AllowedModelRoute{
		{Provider: "p1", Model: "m1"},
		{Provider: "p2", Model: "m2"},
	}}
	if !policy.IsAllowed("p1", "m1") {
		t.Fatal("p1/m1 should be allowed")
	}
	if policy.IsAllowed("p1", "m2") {
		t.Fatal("p1/m2 should not be allowed")
	}
	if policy.IsAllowed("", "m1") {
		t.Fatal("empty provider should not be allowed")
	}
	if policy.IsAllowed("p1", "") {
		t.Fatal("empty model should not be allowed")
	}
}

func TestHasDelegationModelRequest(t *testing.T) {
	if HasDelegationModelRequest(DelegationModelRequest{}) {
		t.Fatal("empty request should be absent")
	}
	if !HasDelegationModelRequest(DelegationModelRequest{Provider: "p"}) {
		t.Fatal("provider presence should count")
	}
	if !HasDelegationModelRequest(DelegationModelRequest{Model: "m"}) {
		t.Fatal("model presence should count")
	}
	if !HasDelegationModelRequest(DelegationModelRequest{ReasoningEffort: "high"}) {
		t.Fatal("effort presence should count")
	}
}

func TestRequestedAgentOptions(t *testing.T) {
	parent := &AgentOptionsResolved{Provider: "parent-p", Model: "parent-m", ReasoningEffort: "parent-e"}

	t.Run("empty request returns configured", func(t *testing.T) {
		out, err := RequestedAgentOptions(parent, nil, DelegationModelRequest{}, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out != nil {
			t.Fatalf("expected nil configured pass-through, got %#v", out)
		}
	})

	t.Run("disabled rejects any request", func(t *testing.T) {
		_, err := RequestedAgentOptions(parent, nil, DelegationModelRequest{Provider: "p", Model: "m"}, false)
		if err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Fatalf("expected disabled error, got %v", err)
		}
	})

	t.Run("provider without model rejected", func(t *testing.T) {
		_, err := RequestedAgentOptions(parent, nil, DelegationModelRequest{Provider: "p"}, true)
		if err == nil || !strings.Contains(err.Error(), "together") {
			t.Fatalf("expected paired-fields error, got %v", err)
		}
	})

	t.Run("route overlay keeps reasoning when provided", func(t *testing.T) {
		out, err := RequestedAgentOptions(parent, nil, DelegationModelRequest{
			Provider: "p1", Model: "m1", ReasoningEffort: "low",
		}, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Provider != "p1" || out.Model != "m1" || out.ReasoningEffort != "low" {
			t.Fatalf("merged options = %#v", out)
		}
	})

	t.Run("route change clears configured effort when no new effort", func(t *testing.T) {
		configured := &AgentOptionsResolved{
			Provider: "old-p", Model: "old-m", ReasoningEffort: "high",
		}
		out, err := RequestedAgentOptions(parent, configured, DelegationModelRequest{
			Provider: "new-p", Model: "new-m",
		}, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.ReasoningEffort != "" {
			t.Fatalf("expected effort cleared on route change; got %q", out.ReasoningEffort)
		}
		if out.Provider != "new-p" || out.Model != "new-m" {
			t.Fatalf("expected new route; got %#v", out)
		}
	})

	t.Run("same route without effort inherits configured effort", func(t *testing.T) {
		configured := &AgentOptionsResolved{
			Provider: "p", Model: "m", ReasoningEffort: "med",
		}
		out, err := RequestedAgentOptions(parent, configured, DelegationModelRequest{
			Provider: "p", Model: "m",
		}, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.ReasoningEffort != "med" {
			t.Fatalf("expected configured effort preserved; got %q", out.ReasoningEffort)
		}
	})

	t.Run("route change with new effort overrides configured", func(t *testing.T) {
		configured := &AgentOptionsResolved{
			Provider: "old-p", Model: "old-m", ReasoningEffort: "high",
		}
		out, err := RequestedAgentOptions(parent, configured, DelegationModelRequest{
			Provider: "new-p", Model: "new-m", ReasoningEffort: "low",
		}, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.ReasoningEffort != "low" {
			t.Fatalf("expected new effort; got %q", out.ReasoningEffort)
		}
	})
}

func TestAssertAllowedModelSelection(t *testing.T) {
	policy := &ModelSelectionPolicy{Routes: []AllowedModelRoute{
		{Provider: "p1", Model: "m1"},
	}}
	parent := &AgentOptionsResolved{Provider: "parent-p", Model: "parent-m"}

	t.Run("nil policy skips enforcement", func(t *testing.T) {
		if err := AssertAllowedModelSelection(nil, parent, nil, DelegationModelRequest{
			Provider: "rogue", Model: "rogue",
		}); err != nil {
			t.Fatalf("expected nil policy to skip; got %v", err)
		}
	})

	t.Run("empty request skips enforcement", func(t *testing.T) {
		if err := AssertAllowedModelSelection(policy, parent, nil, DelegationModelRequest{}); err != nil {
			t.Fatalf("expected empty request to skip; got %v", err)
		}
	})

	t.Run("resolved allowed route passes", func(t *testing.T) {
		req := &AgentOptionsResolved{Provider: "p1", Model: "m1"}
		if err := AssertAllowedModelSelection(policy, parent, req, DelegationModelRequest{
			Provider: "p1", Model: "m1",
		}); err != nil {
			t.Fatalf("expected allowed; got %v", err)
		}
	})

	t.Run("resolved disallowed route fails", func(t *testing.T) {
		req := &AgentOptionsResolved{Provider: "rogue", Model: "rogue"}
		err := AssertAllowedModelSelection(policy, parent, req, DelegationModelRequest{
			Provider: "rogue", Model: "rogue",
		})
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), `"rogue/rogue"`) {
			t.Fatalf("error %q should quote the route", err.Error())
		}
	})

	t.Run("empty route falls back to parent and rejects", func(t *testing.T) {
		err := AssertAllowedModelSelection(policy, parent, nil, DelegationModelRequest{
			ReasoningEffort: "high",
		})
		if err == nil {
			t.Fatal("expected error: request with effort but no effective route")
		}
	})

	t.Run("missing effective provider rejected", func(t *testing.T) {
		err := AssertAllowedModelSelection(policy, nil, nil, DelegationModelRequest{
			ReasoningEffort: "high",
		})
		if err == nil || !strings.Contains(err.Error(), "effective provider and model") {
			t.Fatalf("expected effective-provider error; got %v", err)
		}
	})
}

func TestHasConfiguredLlmSelection(t *testing.T) {
	if HasConfiguredLlmSelection(nil) {
		t.Fatal("nil options should report no configured selection")
	}
	if HasConfiguredLlmSelection(&AgentOptionsResolved{}) {
		t.Fatal("zero-value options should report no configured selection")
	}
	if !HasConfiguredLlmSelection(&AgentOptionsResolved{Provider: "p"}) {
		t.Fatal("provider-only should report configured")
	}
	if !HasConfiguredLlmSelection(&AgentOptionsResolved{Model: "m"}) {
		t.Fatal("model-only should report configured")
	}
	if !HasConfiguredLlmSelection(&AgentOptionsResolved{ReasoningEffort: "high"}) {
		t.Fatal("effort-only should report configured")
	}
}

func TestSplitRoute(t *testing.T) {
	cases := []struct {
		in      string
		want    AllowedModelRoute
		wantErr bool
	}{
		{"p/m", AllowedModelRoute{Provider: "p", Model: "m"}, false},
		{"deepseek-official/deepseek-v4-flash", AllowedModelRoute{
			Provider: "deepseek-official", Model: "deepseek-v4-flash",
		}, false},
		{"p / m", AllowedModelRoute{Provider: "p", Model: "m"}, false},
		{"missing-sep", AllowedModelRoute{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, err := splitRoute(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error; got %#v", got)
				}
				if !errors.Is(err, err) { // compile-time only; tautology
					t.Fatal("errors must be non-nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("splitRoute(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}
