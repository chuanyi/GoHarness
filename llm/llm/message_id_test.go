package llm

// The message-id mint contract.
//
// Upstream forbids a caller from supplying an id at the type level —
// createMessage takes `input: T & { readonly id?: never }`
// (packages/llm/llm/src/message.ts:180-187). The Go port originally
// translated the constructors as `NewUserMessage(id, text string)`, handing
// the decision to every call site; seven call sites then invented seven
// schemes, three of them process-global counters that reset on restart.
// Duplicate ids in one session log truncated the restored conversation,
// because the browser keys conversation nodes by message id.
//
// These tests pin the properties that made that failure impossible upstream.

import (
	"reflect"
	"regexp"
	"testing"
)

var uuidShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// Every constructor must mint, and mint uniquely — including across the
// different constructors, which used to share one counter.
func TestConstructorsMintUniqueIDs(t *testing.T) {
	const rounds = 3000
	seen := make(map[string]bool, rounds*3)
	for range rounds {
		for _, m := range []Message{
			NewUserMessage("hi"),
			NewAssistantMessage([]ContentBlock{NewTextBlock("ok")}, Source{Kind: SourceModel}),
			NewToolResultMessage("call-1", []ContentBlock{NewTextBlock("done")}, false),
		} {
			if m.ID == "" {
				t.Fatalf("%s message minted an empty id", m.Role)
			}
			if !uuidShape.MatchString(m.ID) {
				t.Fatalf("id %q is not a v4 UUID (a counter or timestamp would slip through here)", m.ID)
			}
			if seen[m.ID] {
				t.Fatalf("duplicate id %q — a session log containing it truncates the restored transcript", m.ID)
			}
			seen[m.ID] = true
		}
	}
}

// A restarted process must not re-mint ids it already produced. A UUID
// cannot, but a counter would restart at its first value — so pin that the
// mint never returns the low counter values the old implementation used.
func TestMintMessageID_NotACounter(t *testing.T) {
	for range 1000 {
		id := MintMessageID()
		for _, collidable := range []string{
			"w_1", "w_2", "w_3", "msg_1", "msg_2", "msg_3", "1", "2", "3",
		} {
			if id == collidable {
				t.Fatalf("mint returned %q, a restart-resettable counter value", id)
			}
		}
	}
}

// The constructors carry the rest of the message shape through unchanged —
// only the id is theirs to decide.
func TestConstructorsPreserveShape(t *testing.T) {
	src := Source{Kind: SourceModel, Provider: "p", Model: "m"}
	blocks := []ContentBlock{NewTextBlock("body")}
	got := NewAssistantMessage(blocks, src)
	if got.Role != RoleAssistant {
		t.Fatalf("role = %q", got.Role)
	}
	if len(got.Content) != 1 || got.Content[0].Text != "body" {
		t.Fatalf("content = %+v", got.Content)
	}
	// Source contains a map (Metadata), so != / == are not defined; use
	// DeepEqual so the test still holds when the struct gains non-comparable
	// fields.
	if !reflect.DeepEqual(got.Source, src) {
		t.Fatalf("source = %+v", got.Source)
	}

	// dsh 0.1.7 session format V4: a tool result is its own tool-role
	// message with flat content and message-level toolCallId / isError.
	tr := NewToolResultMessage("call-9", []ContentBlock{NewTextBlock("out")}, true)
	if tr.Role != RoleTool || tr.ToolCallID != "call-9" || !tr.IsError {
		t.Fatalf("tool result = %+v, want role tool / toolCallId call-9 / isError", tr)
	}
	if tr.Source.Kind != SourceTool || tr.Source.CallID != "call-9" {
		t.Fatalf("tool result source = %+v", tr.Source)
	}
	if len(tr.Content) != 1 || tr.Content[0].Type != BlockText || tr.Content[0].Text != "out" {
		t.Fatalf("tool result content = %+v", tr.Content)
	}
}
