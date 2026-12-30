package testmockserver

import (
	"encoding/json"
	"sync"
	"testing"
	"time"
)

func mustMarshal(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func intID(n int) json.RawMessage {
	b, _ := json.Marshal(n)
	return b
}

// TestBehavior_Initialize asserts the initialize handshake matches
// dsh's protocolVersion:1 + agentCapabilities shape.
func TestBehavior_Initialize(t *testing.T) {
	b := New(Config{Text: "x"})
	out := b.Handle(Request{JSONRPC: "2.0", ID: intID(1), Method: "initialize"})
	if out.Response == nil {
		t.Fatal("initialize must produce a response")
	}
	result := out.Response.Result.(map[string]any)
	if result["protocolVersion"] != 1 {
		t.Errorf("protocolVersion = %v, want 1", result["protocolVersion"])
	}
	caps, ok := result["agentCapabilities"].(map[string]any)
	if !ok || caps["loadSession"] != false {
		t.Errorf("agentCapabilities = %v, want {loadSession:false}", caps)
	}
}

// TestBehavior_Authenticate covers the no-op auth round-trip.
func TestBehavior_Authenticate(t *testing.T) {
	b := New(Config{})
	out := b.Handle(Request{JSONRPC: "2.0", ID: intID(1), Method: "authenticate"})
	if out.Response == nil || out.Response.Result == nil {
		t.Fatal("authenticate must produce an empty result")
	}
}

// TestBehavior_SessionNew verifies session/new captures cwd and
// returns a stable sessionId derived from cwd.
func TestBehavior_SessionNew(t *testing.T) {
	b := New(Config{})
	params := mustMarshal(t, map[string]any{"cwd": "/tmp/test"})
	out := b.Handle(Request{JSONRPC: "2.0", ID: intID(2), Method: "session/new", Params: params})
	if out.Response == nil {
		t.Fatal("session/new must produce a response")
	}
	result := out.Response.Result.(map[string]any)
	sid, _ := result["sessionId"].(string)
	if sid != "mock-"+hashCwd("/tmp/test") {
		t.Errorf("sessionId = %q, want derived from cwd", sid)
	}
}

// TestBehavior_SessionList covers the empty-list default.
func TestBehavior_SessionList(t *testing.T) {
	b := New(Config{})
	out := b.Handle(Request{JSONRPC: "2.0", ID: intID(1), Method: "session/list"})
	if out.Response == nil {
		t.Fatal("session/list must produce a response")
	}
	result := out.Response.Result.(map[string]any)
	sessions, ok := result["sessions"].([]any)
	if !ok || len(sessions) != 0 {
		t.Errorf("sessions = %v, want empty list", sessions)
	}
}

// TestBehavior_SessionResume covers session/resume + session/load +
// session/set_config_option — all return empty result.
func TestBehavior_SessionResume(t *testing.T) {
	b := New(Config{})
	for _, method := range []string{"session/resume", "session/load", "session/set_config_option"} {
		out := b.Handle(Request{JSONRPC: "2.0", ID: intID(1), Method: method})
		if out.Response == nil {
			t.Errorf("%s: no response", method)
			continue
		}
		if out.Response.Error != nil {
			t.Errorf("%s: unexpected error %v", method, out.Response.Error)
		}
	}
}

// TestBehavior_UnknownMethod covers the JSON-RPC method-not-found
// error.
func TestBehavior_UnknownMethod(t *testing.T) {
	b := New(Config{})
	out := b.Handle(Request{JSONRPC: "2.0", ID: intID(1), Method: "frobnicate"})
	if out.Response == nil || out.Response.Error == nil {
		t.Fatal("unknown method must produce an error response")
	}
	if out.Response.Error.Code != -32601 {
		t.Errorf("code = %d, want -32601", out.Response.Error.Code)
	}
}

// TestBehavior_Prompt_DefaultText covers the MOCK_TEXT=default case.
// Two notifications expected: session/update with the default text.
// No permission notification (MOCK_PERMISSION off).
func TestBehavior_Prompt_DefaultText(t *testing.T) {
	b := New(Config{}) // Text: "" → falls back to "Hello from mock" at env layer; here we test literal cfg.Text
	// Pre-set sessionID for the notification params.
	b.sessionID = "test-session"
	out := b.Handle(Request{JSONRPC: "2.0", ID: intID(1), Method: "session/prompt"})
	if out.Response == nil {
		t.Fatal("session/prompt must produce a response")
	}
	if len(out.Notifications) != 1 {
		t.Fatalf("notifications len = %d, want 1 (no permission)", len(out.Notifications))
	}
	if out.Notifications[0].Method != "session/update" {
		t.Errorf("notification method = %q, want session/update", out.Notifications[0].Method)
	}
	update := out.Notifications[0].Params.(map[string]any)
	chunk := update["update"].(map[string]any)
	if chunk["content"].(map[string]any)["text"] != "" {
		t.Errorf("text = %v, want empty (cfg.Text empty)", chunk["content"].(map[string]any)["text"])
	}
}

// TestBehavior_Prompt_CustomText covers MOCK_TEXT=custom.
func TestBehavior_Prompt_CustomText(t *testing.T) {
	b := New(Config{Text: "hello-from-mock"})
	b.sessionID = "test-session"
	out := b.Handle(Request{JSONRPC: "2.0", ID: intID(1), Method: "session/prompt"})
	update := out.Notifications[0].Params.(map[string]any)
	text := update["update"].(map[string]any)["content"].(map[string]any)["text"]
	if text != "hello-from-mock" {
		t.Errorf("text = %v, want hello-from-mock", text)
	}
}

// TestBehavior_Prompt_StopReasons covers all 6 stop-reason values.
func TestBehavior_Prompt_StopReasons(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"end_turn", "end_turn"},
		{"max_tokens", "max_tokens"},
		{"refusal", "refusal"},
		{"cancelled", "cancelled"}, //nolint:misspell
		{"max_turn_requests", "max_turn_requests"},
		{"unknown_future_value", "unknown_future_value"},
		// An unrecognized value falls through to unknown_future_value (dsh parity).
		{"definitely_not_real", "unknown_future_value"},
	}
	for _, c := range cases {
		t.Run(c.input, func(t *testing.T) {
			b := New(Config{StopReason: c.input})
			b.sessionID = "test-session"
			out := b.Handle(Request{JSONRPC: "2.0", ID: intID(1), Method: "session/prompt"})
			if out.Response == nil {
				t.Fatal("session/prompt must produce a response")
			}
			result := out.Response.Result.(map[string]any)
			if result["stopReason"] != c.want {
				t.Errorf("stopReason = %v, want %v", result["stopReason"], c.want)
			}
		})
	}
}

// TestBehavior_Prompt_PermissionDefaultKind covers MOCK_PERMISSION=1
// with default MOCK_TOOL_KIND=execute.
func TestBehavior_Prompt_PermissionDefaultKind(t *testing.T) {
	b := New(Config{Permission: true})
	b.sessionID = "test-session"
	out := b.Handle(Request{JSONRPC: "2.0", ID: intID(1), Method: "session/prompt"})
	if len(out.Notifications) != 2 {
		t.Fatalf("notifications len = %d, want 2 (permission + update)", len(out.Notifications))
	}
	if out.Notifications[0].Method != "session/request_permission" {
		t.Errorf("notification[0] = %q, want session/request_permission", out.Notifications[0].Method)
	}
	params := out.Notifications[0].Params.(map[string]any)
	toolCall := params["toolCall"].(map[string]any)
	if toolCall["kind"] != "execute" {
		t.Errorf("kind = %v, want execute (default)", toolCall["kind"])
	}
}

// TestBehavior_Prompt_PermissionCustomKind covers MOCK_TOOL_KIND=read.
func TestBehavior_Prompt_PermissionCustomKind(t *testing.T) {
	b := New(Config{Permission: true, ToolKind: "read"})
	b.sessionID = "test-session"
	out := b.Handle(Request{JSONRPC: "2.0", ID: intID(1), Method: "session/prompt"})
	toolCall := out.Notifications[0].Params.(map[string]any)["toolCall"].(map[string]any)
	if toolCall["kind"] != "read" {
		t.Errorf("kind = %v, want read", toolCall["kind"])
	}
}

// TestBehavior_Cancel_SetsHungFlag verifies Cancel() flips the hung
// flag even outside a hanging session/prompt.
func TestBehavior_Cancel_SetsHungFlag(t *testing.T) {
	b := New(Config{})
	b.Cancel()
	if !b.isHung() {
		t.Error("Cancel() should set hung flag")
	}
}

// TestBehavior_Prompt_HangThenCancel verifies MOCK_HANG blocks until
// Cancel is called, then returns canceled. Run in a goroutine so
// the test can drive Cancel after a small delay.
func TestBehavior_Prompt_HangThenCancel(t *testing.T) {
	b := New(Config{Hang: true})
	b.sessionID = "test-session"

	var wg sync.WaitGroup
	var out Outcome
	wg.Add(1)
	go func() {
		defer wg.Done()
		out = b.Handle(Request{JSONRPC: "2.0", ID: intID(1), Method: "session/prompt"})
	}()

	// Give the handler time to enter the hang spin.
	time.Sleep(50 * time.Millisecond)
	b.Cancel()

	wg.Wait()

	if out.Response == nil {
		t.Fatal("hung session/prompt must produce a response after cancel")
	}
	result := out.Response.Result.(map[string]any)
	if result["stopReason"] != "cancelled" { //nolint:misspell
		t.Errorf("stopReason = %v, want canceled", result["stopReason"])
	}
}
