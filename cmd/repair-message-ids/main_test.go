package main

// Tests for the duplicate-message-id repair. The invariant that matters:
// the rewrite touches the message id and NOTHING else — surfaceOp,
// sourceEventSeqs, tool-call correlation ids, and exact number literals
// all have to survive, because the repaired line goes straight back into
// the durable log.

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRewriteMessageID_UserMessage(t *testing.T) {
	raw := []byte(`{"seq":875,"time":1788559510582,"type":"user/message","surfaceOp":"append","data":{"content":[{"text":"hi","type":"text"}],"id":"w_2","role":"user","source":{"kind":"user","rpcId":"abc"}}}`)
	out, err := rewriteMessageID(raw, "user/message", "w_new")
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	data := got["data"].(map[string]any)
	if data["id"] != "w_new" {
		t.Fatalf("id = %v, want w_new", data["id"])
	}
	if got["surfaceOp"] != "append" {
		t.Fatalf("surfaceOp lost: %v", got["surfaceOp"])
	}
	if data["role"] != "user" {
		t.Fatalf("role lost: %v", data["role"])
	}
	src := data["source"].(map[string]any)
	if src["rpcId"] != "abc" {
		t.Fatalf("source.rpcId lost: %v", src["rpcId"])
	}
}

// The tool-result id and the tool-CALL id are different identities: the
// callId correlates the result with its call and must never be rewritten.
func TestRewriteMessageID_ToolResultKeepsCallID(t *testing.T) {
	raw := []byte(`{"seq":1220,"type":"tool/result","surfaceOp":"append","data":{"callId":"call_00_ABC","message":{"id":"msg_4","role":"user","content":[{"toolCallId":"call_00_ABC","type":"tool-result"}]}}}`)
	out, err := rewriteMessageID(raw, "tool/result", "msg_new")
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	data := got["data"].(map[string]any)
	if data["callId"] != "call_00_ABC" {
		t.Fatalf("callId rewritten: %v", data["callId"])
	}
	msg := data["message"].(map[string]any)
	if msg["id"] != "msg_new" {
		t.Fatalf("message.id = %v, want msg_new", msg["id"])
	}
	block := msg["content"].([]any)[0].(map[string]any)
	if block["toolCallId"] != "call_00_ABC" {
		t.Fatalf("toolCallId rewritten: %v", block["toolCallId"])
	}
}

// The session log's lossless-JSON invariant: number literals must survive
// the round trip exactly, never becoming floats.
func TestRewriteMessageID_PreservesNumberLiterals(t *testing.T) {
	raw := []byte(`{"seq":1288,"time":1788559510582,"type":"assistant/message","surfaceOp":"append","sourceEventSeqs":[4,875],"data":{"message":{"id":"msg_5","usage":{"inputTokens":12345678901234567,"cost":0.30000000000000004}}}}`)
	out, err := rewriteMessageID(raw, "assistant/message", "msg_new")
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	s := string(out)
	for _, literal := range []string{"12345678901234567", "0.30000000000000004", "1788559510582"} {
		if !strings.Contains(s, literal) {
			t.Fatalf("number literal %s did not survive: %s", literal, s)
		}
	}
	if !strings.Contains(s, `"sourceEventSeqs":[4,875]`) {
		t.Fatalf("sourceEventSeqs lost or reshaped: %s", s)
	}
}

func TestNewMessageID_KeepsPrefixAndIsUnique(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		for old, prefix := range map[string]string{"w_2": "w_", "msg_4": "msg_"} {
			id := newMessageID(old)
			if !strings.HasPrefix(id, prefix) {
				t.Fatalf("newMessageID(%q) = %q, want prefix %q", old, id, prefix)
			}
			if seen[id] {
				t.Fatalf("duplicate replacement id %q", id)
			}
			seen[id] = true
		}
	}
}

func TestReadMessageID_IgnoresUnrelatedTypes(t *testing.T) {
	// tool/call carries no durable message id — it must be left alone.
	if _, ok := readMessageID("tool/call", json.RawMessage(`{"id":"call_00_ABC"}`)); ok {
		t.Fatal("tool/call must not be treated as carrying a message id")
	}
	if _, ok := readMessageID("assistant/chunk", json.RawMessage(`{"chunk":{"index":0}}`)); ok {
		t.Fatal("assistant/chunk must not be treated as carrying a message id")
	}
}
