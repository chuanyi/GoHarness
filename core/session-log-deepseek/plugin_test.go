// Wire-shape + behavior tests for session-log-deepseek. The snapshot
// pins the dsh public surface so future ports can match it.
package sessionlogdeepseek_test

import (
	"context"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/core/session-log-deepseek"
	"go-harness/llm/deepseek-llm-api-extensions"
	"go-harness/util/losslessjson"
)

// num extracts a numeric field from a lossless-JSON map (json.Number → int).
func num(t *testing.T, m map[string]any, key string) int {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("key %q missing from %v", key, m)
	}
	n, ok := losslessjson.Int(v)
	if !ok {
		t.Fatalf("key %q is not a number: %T (%v)", key, v, v)
	}
	return n
}

// mountAll wires sessions + the registry + this plugin into a fresh
// cordis context, matching the cordis.yml setup so we can exercise the
// full end-to-end prepare/accept path.
func mountAll(t *testing.T, enabled bool) (*cordis.Context, *deepseekllmapiext.Registry, *session.Store) {
	t.Helper()
	ctx := cordis.New()

	store := session.NewStore(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "sessions",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", store, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount sessions: %v", err)
	}

	reg := deepseekllmapiext.NewRegistry()
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "deepseek-llm-api-extensions",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide(deepseekllmapiext.ServiceName, reg, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount registry: %v", err)
	}

	cfg := map[string]any{}
	if enabled {
		cfg["enabled"] = true
	}
	if _, err := ctx.Plugin(sessionlogdeepseek.Plugin(), cfg); err != nil {
		t.Fatalf("mount session-log-deepseek: %v", err)
	}
	return ctx, reg, store
}

// TestPluginNamePinned pins the plugin id dsh consumers rely on.
func TestPluginNamePinned(t *testing.T) {
	if sessionlogdeepseek.PluginName != "session-log-deepseek" {
		t.Fatalf("plugin name drift: %q", sessionlogdeepseek.PluginName)
	}
	if sessionlogdeepseek.EventDeliveryAccepted != "session-log-deepseek/delivery-accepted" {
		t.Fatalf("event type drift: %q", sessionlogdeepseek.EventDeliveryAccepted)
	}
	if sessionlogdeepseek.FieldName != "dsh_session_log" {
		t.Fatalf("field name drift: %q", sessionlogdeepseek.FieldName)
	}
}

// TestDisabledByDefault ensures the plugin loads silently and registers
// no provider when enabled=false.
func TestDisabledByDefault(t *testing.T) {
	ctx, reg, _ := mountAll(t, false)

	// Prepare a fake session id; since the provider is unregistered the
	// field must not appear in the prepared map.
	prep, err := reg.Prepare(context.Background(), deepseekllmapiext.ExtensionRequest{
		Body:      map[string]deepseekllmapiext.JSON{"model": "deepseek-chat"},
		SessionID: "s1",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, ok := prep.Fields[sessionlogdeepseek.FieldName]; ok {
		t.Fatalf("field present despite disabled plugin: %v", prep.Fields[sessionlogdeepseek.FieldName])
	}
	// Sanity: ctx active.
	if ctx == nil {
		t.Fatal("nil context")
	}
}

// TestEnabledContributesField confirms the plugin registers a provider that
// contributes the dsh_session_log extension on Prepare.
func TestEnabledContributesField(t *testing.T) {
	_, reg, store := mountAll(t, true)
	s := store.Prepare("sess-A", session.PrepareOptions{Cwd: "/tmp"})

	// Append one event so the suffix is non-empty.
	s.Append("user/message", map[string]any{"text": "hello"})
	events := s.Events()
	if len(events) != 1 {
		t.Fatalf("setup: events = %d", len(events))
	}

	prep, err := reg.Prepare(context.Background(), deepseekllmapiext.ExtensionRequest{
		Body:      map[string]deepseekllmapiext.JSON{"model": "deepseek-chat"},
		SessionID: "sess-A",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	raw, ok := prep.Fields[sessionlogdeepseek.FieldName]
	if !ok {
		t.Fatalf("field missing from prepared fields: %v", prep.Fields)
	}
	m, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("field is not a map: %T", raw)
	}
	if num(t, m, "version") != 1 {
		t.Fatalf("version mismatch: %v", m["version"])
	}
	if num(t, m, "afterSeq") != -1 {
		t.Fatalf("afterSeq mismatch (no acceptance yet): %v", m["afterSeq"])
	}
	if num(t, m, "throughSeq") != len(events)-1 {
		t.Fatalf("throughSeq mismatch: got %v want %d", m["throughSeq"], len(events)-1)
	}
	suffix, ok := m["events"].([]any)
	if !ok {
		t.Fatalf("events is not []any: %T", m["events"])
	}
	if len(suffix) != len(events) {
		t.Fatalf("suffix length mismatch: got %d want %d", len(suffix), len(events))
	}
}

// TestAcceptAppendsDeliveryAccepted ensures Accept() appends the
// delivery-accepted event so the next request's afterSeq advances.
func TestAcceptAppendsDeliveryAccepted(t *testing.T) {
	_, reg, store := mountAll(t, true)
	s := store.Prepare("sess-B", session.PrepareOptions{})
	s.Append("user/message", map[string]any{"text": "first"})

	prep1, err := reg.Prepare(context.Background(), deepseekllmapiext.ExtensionRequest{
		Body: map[string]deepseekllmapiext.JSON{"model": "deepseek-chat"}, SessionID: "sess-B",
	})
	if err != nil {
		t.Fatalf("Prepare #1: %v", err)
	}
	if err = prep1.Accept(); err != nil {
		t.Fatalf("Accept #1: %v", err)
	}
	// The session should now carry the delivery-accepted event.
	evs := s.Events()
	if len(evs) != 2 {
		t.Fatalf("expected 2 events after accept, got %d", len(evs))
	}
	if evs[1].Type != sessionlogdeepseek.EventDeliveryAccepted {
		t.Fatalf("acceptance event type mismatch: %q", evs[1].Type)
	}
	payload, ok := evs[1].Data.(map[string]any)
	if !ok {
		t.Fatalf("acceptance payload type: %T", evs[1].Data)
	}
	if payload["sessionId"].(string) != "sess-B" {
		t.Fatalf("acceptance sessionId mismatch: %v", payload["sessionId"])
	}

	// Second request: afterSeq should be the throughSeq of the first delivery.
	prep2, err := reg.Prepare(context.Background(), deepseekllmapiext.ExtensionRequest{
		Body: map[string]deepseekllmapiext.JSON{"model": "deepseek-chat"}, SessionID: "sess-B",
	})
	if err != nil {
		t.Fatalf("Prepare #2: %v", err)
	}
	raw := prep2.Fields[sessionlogdeepseek.FieldName].(map[string]any)
	if num(t, raw, "afterSeq") != 0 {
		t.Fatalf("afterSeq should advance to 0 (last accepted), got %v", raw["afterSeq"])
	}
	if num(t, raw, "throughSeq") != 1 {
		// throughSeq also advances because the acceptance event is appended.
		t.Fatalf("throughSeq should be 1 after first delivery, got %v", raw["throughSeq"])
	}
	suffix, ok := raw["events"].([]any)
	if !ok {
		t.Fatalf("events is not []any: %T", raw["events"])
	}
	if len(suffix) != 1 {
		t.Fatalf("suffix should contain just the new acceptance event, got %d", len(suffix))
	}
	head, ok := suffix[0].(map[string]any)
	if !ok {
		t.Fatalf("suffix head is not a map: %T", suffix[0])
	}
	if head["type"].(string) != sessionlogdeepseek.EventDeliveryAccepted {
		t.Fatalf("suffix head type mismatch: %v", head["type"])
	}
}

// TestProviderReturnsNilForUnknownSession ensures the provider silently
// skips a request whose session id has no live session.
func TestProviderReturnsNilForUnknownSession(t *testing.T) {
	_, reg, store := mountAll(t, true)
	_ = store // not used; the request references an id we never created.
	prep, err := reg.Prepare(context.Background(), deepseekllmapiext.ExtensionRequest{
		Body: map[string]deepseekllmapiext.JSON{"model": "deepseek-chat"}, SessionID: "ghost",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, ok := prep.Fields[sessionlogdeepseek.FieldName]; ok {
		t.Fatal("field present for unknown session")
	}
}

// TestProviderSkipsEmptySession ensures sessions with no events contribute
// no field (dsh: throughSeq < 0 returns undefined).
func TestProviderSkipsEmptySession(t *testing.T) {
	_, reg, store := mountAll(t, true)
	store.Prepare("sess-empty", session.PrepareOptions{})

	prep, err := reg.Prepare(context.Background(), deepseekllmapiext.ExtensionRequest{
		Body: map[string]deepseekllmapiext.JSON{"model": "deepseek-chat"}, SessionID: "sess-empty",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, ok := prep.Fields[sessionlogdeepseek.FieldName]; ok {
		t.Fatal("field present for empty session")
	}
}
