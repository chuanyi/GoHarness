package testmockserver

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// Config is the static configuration for a Behavior. The cmd/mock-acp-server
// main reads the MOCK_* environment variables and constructs one of these.
type Config struct {
	Text       string // MOCK_TEXT — assistant text to emit (default "Hello from mock")
	StopReason string // MOCK_STOP — end_turn / max_tokens / refusal / cancellation / max_turn_requests / unknown_future_value
	Hang       bool   // MOCK_HANG — never send session/prompt response (test cancel)
	Permission bool   // MOCK_PERMISSION — request permission once before settling
	ToolKind   string // MOCK_TOOL_KIND — kind advertised in the permission request (default "execute")
}

// Behavior is the scripted ACP agent side. It is stateful: sessionID
// is captured on session/new and reused in subsequent notifications;
// the hung flag is set by Cancel() so MOCK_HANG handlers can return.
type Behavior struct {
	mu        sync.Mutex
	cfg       Config
	sessionID string
	hung      bool
}

// New returns a Behavior with the given config.
func New(cfg Config) *Behavior {
	return &Behavior{cfg: cfg}
}

// ConfigFromEnv reads the MOCK_* environment variables and returns
// the corresponding Config. Mirrors the original cmd/mock-acp-server
// env-var behavior bit-for-bit.
func ConfigFromEnv() Config {
	return Config{
		Text:       envOr("MOCK_TEXT", "Hello from mock"),
		StopReason: envOr("MOCK_STOP", "end_turn"),
		Hang:       envOn("MOCK_HANG"),
		Permission: envOn("MOCK_PERMISSION"),
		ToolKind:   envOr("MOCK_TOOL_KIND", "execute"),
	}
}

// Cancel unblocks a hanging session/prompt handler. Safe to call
// before Handle or after Handle returns; only session/prompt in
// MOCK_HANG mode actually waits.
func (b *Behavior) Cancel() {
	b.mu.Lock()
	b.hung = true
	b.mu.Unlock()
}

func (b *Behavior) isHung() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.hung
}

// Handle processes one inbound frame. For session/prompt with
// MOCK_HANG enabled, this blocks until Cancel is called.
func (b *Behavior) Handle(req Request) Outcome {
	switch req.Method {
	case "initialize":
		return Outcome{Response: &Response{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{"loadSession": false},
			},
		}}
	case "authenticate":
		return Outcome{Response: &Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}}
	case "session/new":
		var p struct {
			Cwd string `json:"cwd"`
		}
		_ = json.Unmarshal(req.Params, &p)
		b.mu.Lock()
		b.sessionID = "mock-" + hashCwd(p.Cwd)
		sid := b.sessionID
		b.mu.Unlock()
		return Outcome{Response: &Response{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"sessionId": sid},
		}}
	case "session/list":
		return Outcome{Response: &Response{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"sessions": []any{}},
		}}
	case "session/resume", "session/load":
		return Outcome{Response: &Response{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}}
	case "session/set_config_option":
		return Outcome{Response: &Response{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}}
	case "session/cancel":
		b.Cancel()
		return Outcome{}
	case "session/prompt":
		return b.handlePrompt(req)
	case "":
		// Heartbeat / keep-alive: ignore.
		return Outcome{}
	default:
		return Outcome{Response: &Response{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error: &Error{
				Code:    -32601,
				Message: fmt.Sprintf("mock: unknown method %q", req.Method),
			},
		}}
	}
}

// handlePrompt drives one scripted prompt response. Synchronous —
// the response arrives before Handle returns.
func (b *Behavior) handlePrompt(req Request) Outcome {
	b.mu.Lock()
	sid := b.sessionID
	b.mu.Unlock()

	kind := b.cfg.ToolKind
	if kind == "" {
		kind = "execute"
	}
	var notes []Notification
	if b.cfg.Permission {
		notes = append(notes, Notification{
			JSONRPC: "2.0",
			Method:  "session/request_permission",
			Params: map[string]any{
				"sessionId": sid,
				"toolCall": map[string]any{
					"toolCallId": "mock-tool-call",
					"title":      "mock permission request",
					"kind":       kind,
				},
				"options": []map[string]any{
					{"optionId": "allow-once", "name": "Allow", "kind": "allow_once"},
					{"optionId": "reject-once", "name": "Reject", "kind": "reject_once"},
				},
			},
		})
	}

	notes = append(notes, Notification{
		JSONRPC: "2.0",
		Method:  "session/update",
		Params: map[string]any{
			"sessionId": sid,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"messageId":     "m1",
				"content":       map[string]any{"type": "text", "text": b.cfg.Text},
			},
		},
	})

	if b.cfg.Hang {
		// Spin until Cancel arrives. The integration test sends
		// session/cancel before closing stdin.
		for !b.isHung() {
			time.Sleep(10 * time.Millisecond)
		}
		return Outcome{
			Notifications: notes,
			Response: &Response{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  map[string]any{"stopReason": "cancelled"}, //nolint:misspell
			},
		}
	}

	return Outcome{
		Notifications: notes,
		Response: &Response{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"stopReason": stopReasonFromString(b.cfg.StopReason)},
		},
	}
}

// ---- env helpers ----

func envOn(key string) bool {
	v := getenv(key)
	if v == "" || v == "0" || v == "false" {
		return false
	}
	b, err := parseBool(v)
	if err != nil {
		return true
	}
	return b
}

func envOr(key, fallback string) string {
	if v := getenv(key); v != "" {
		return v
	}
	return fallback
}

// getenv and parseBool are factored out so tests can stub them if
// needed; today they call os.Getenv / strconv.ParseBool.
var (
	getenv    = func(key string) string { return osGetenv(key) }
	parseBool = func(v string) (bool, error) { return strconvParseBool(v) }
)

// stopReasonFromString maps MOCK_STOP values to the canonical stop
// reason. An unknown value falls through to "unknown_future_value"
// per dsh parity.
func stopReasonFromString(s string) string {
	switch s {
	case "end_turn":
		return "end_turn"
	case "max_tokens":
		return "max_tokens"
	case "refusal":
		return "refusal"
	case "cancelled": //nolint:misspell
		return "cancelled" //nolint:misspell
	case "max_turn_requests":
		return "max_turn_requests"
	default:
		return "unknown_future_value"
	}
}

// hashCwd is a stable hash of the cwd used to derive mock session IDs.
// Matches the original cmd/mock-acp-server/main.go implementation
// (a tiny djb2-style polynomial hash).
func hashCwd(cwd string) string {
	var sum uint64
	for _, c := range cwd {
		sum = sum*131 + uint64(c)
	}
	return fmt.Sprintf("%x", sum)
}
