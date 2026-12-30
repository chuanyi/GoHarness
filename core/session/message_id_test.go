package session

// Tests for the durable-message-id backstop (message_id.go).
//
// The failure this prevents: two surface events sharing a message id make
// the browser collapse them onto one conversation node, and the restored
// transcript truncates from the collision onward. A captured log had
// assistant msg_4 (seq 449) colliding with tool/result msg_4 (seq 1220)
// after a host restart re-ran a process-global counter from zero.

import (
	"testing"

	"gocordis/cordis"

	"go-harness/llm/llm"
)

// A hand-built message carrying an id already in the log must be re-minted,
// not rejected and not dropped: Append panics on rejection (taking the host
// down), and dropping would lose the user's message.
func TestAppend_RemintsDuplicateMessageID(t *testing.T) {
	store := NewStore(cordis.New())
	s := store.Prepare("sess_dup", PrepareOptions{})

	first := llm.NewUserMessage("first")
	s.Append("user/message", first)

	// The collision the old counter ids produced: a second message
	// carrying an id the log already holds.
	clone := llm.NewUserMessage("second")
	clone.ID = first.ID
	s.Append("user/message", clone)

	surface := s.Surface()
	if len(surface) != 2 {
		t.Fatalf("surface has %d messages, want 2 — the duplicate must still land", len(surface))
	}
	if surface[0].ID == surface[1].ID {
		t.Fatalf("duplicate id survived into the log: %q", surface[0].ID)
	}
	if surface[0].ID != first.ID {
		t.Fatalf("the FIRST occurrence must keep its id: got %q, want %q", surface[0].ID, first.ID)
	}
	// The payload must be otherwise untouched.
	if surface[1].Content[0].Text != "second" {
		t.Fatalf("re-mint disturbed the content: %+v", surface[1].Content)
	}
}

// The guard covers all three surface-eligible types, not just user messages.
func TestAppend_RemintsAcrossSurfaceTypes(t *testing.T) {
	store := NewStore(cordis.New())
	s := store.Prepare("sess_types", PrepareOptions{})

	assistant := llm.NewAssistantMessage(
		[]llm.ContentBlock{llm.NewTextBlock("a")},
		llm.Source{Kind: llm.SourceModel},
	)
	s.Append("assistant/message", map[string]any{"message": assistant})

	// A tool result reusing the assistant's id — exactly the msg_4 case.
	toolResult := llm.NewToolResultMessage("c1", []llm.ContentBlock{llm.NewTextBlock("r")}, false)
	toolResult.ID = assistant.ID
	s.Append("tool/result", map[string]any{"callId": "c1", "message": toolResult})

	surface := s.Surface()
	if len(surface) != 2 {
		t.Fatalf("surface has %d messages, want 2", len(surface))
	}
	if surface[0].ID == surface[1].ID {
		t.Fatalf("duplicate id survived across surface types: %q", surface[0].ID)
	}
	// The tool-call correlation id is a different identity and must survive.
	if surface[1].Source.CallID != "c1" {
		t.Fatalf("callId disturbed by the re-mint: %+v", surface[1].Source)
	}
}

// Non-surface events carry no durable message id and must not be touched.
func TestAppend_IgnoresNonSurfaceEvents(t *testing.T) {
	store := NewStore(cordis.New())
	s := store.Prepare("sess_nonsurface", PrepareOptions{})
	s.Append("turn/start", map[string]any{"turn": 1, "id": "shared"})
	s.Append("step/start", map[string]any{"step": 1, "id": "shared"})
	for _, ev := range s.Events() {
		data := ev.Data.(map[string]any)
		if data["id"] != "shared" {
			t.Fatalf("%s: non-surface id was rewritten to %v", ev.Type, data["id"])
		}
	}
}

// Replay NEVER re-mints or rejects. An existing log with duplicates has to
// keep loading — otherwise this truncation bug becomes a session that
// cannot be opened at all.
func TestFromLog_LoadsDuplicateIDsUnchanged(t *testing.T) {
	store := NewStore(cordis.New())
	s := store.Prepare("sess_replay", PrepareOptions{})
	a := llm.NewUserMessage("a")
	s.Append("user/message", a)
	s.Append("user/message", llm.NewUserMessage("b"))

	// Forge a log whose two messages share an id, as a pre-repair file does.
	events := s.Events()
	events[1].Data.(map[string]any)["id"] = a.ID

	rebuilt := FromLog(s.Header(), events)
	if got := len(rebuilt.Events()); got != len(events) {
		t.Fatalf("rebuilt log has %d events, want %d — replay must never drop events", got, len(events))
	}
	surface := rebuilt.Surface()
	if len(surface) != 2 {
		t.Fatalf("rebuilt surface has %d messages, want 2", len(surface))
	}
	if surface[0].ID != surface[1].ID {
		t.Fatalf("replay rewrote a persisted id; the log is the source of truth")
	}
}

// After replay, a NEW append must still not collide with a replayed id.
func TestAppendAfterFromLog_StillGuards(t *testing.T) {
	store := NewStore(cordis.New())
	s := store.Prepare("sess_after_replay", PrepareOptions{})
	first := llm.NewUserMessage("first")
	s.Append("user/message", first)

	rebuilt := FromLog(s.Header(), s.Events())
	store.Restore(rebuilt)

	clone := llm.NewUserMessage("second")
	clone.ID = first.ID
	rebuilt.Append("user/message", clone)

	surface := rebuilt.Surface()
	if len(surface) != 2 || surface[0].ID == surface[1].ID {
		t.Fatalf("append after replay did not guard: %+v", surface)
	}
}
