package session

// Durable-message-id backstop.
//
// Every message id is minted by llm.NewMessage (llm/llm/types.go
// mintMessageID), which no caller can influence — that is where the
// uniqueness contract lives. But Message.ID has to stay an exported field
// so persistence can unmarshal it back, so Go cannot forbid
// `llm.Message{ID: "x"}` the way upstream's `id?: never` forbids supplying
// one (packages/llm/llm/src/message.ts:180-187). This file is the runtime
// backstop for that residual hole, mirroring the upstream invariant in
// packages/core/agent/src/inbox.ts:216 ("message is already pending").
//
// Why it matters: the browser keys each conversation node by message id
// (web-frontend/packages/client/ui-chat/src/client/conversation-nodes/
// message.ts:44). Two surface events sharing an id collapse onto one node
// and the rendered transcript truncates from the collision onward — the
// exact failure that process-global counter ids used to produce after a
// host restart.
//
// On collision the id is RE-MINTED rather than rejected: an id is a derived
// identifier whose only contract is uniqueness, so re-minting restores the
// invariant at no cost. Rejecting would be worse in both directions —
// Append panics on a rejected event (session.go), so a duplicate id would
// take down the host, and dropping the event would lose the user's message.

import (
	"log/slog"

	"go-harness/llm/llm"
)

// messageIDOf reads the durable message id a surface event carries. The two
// shapes differ: user/message holds it at the top level, assistant/message,
// tool/result, and system/message nest it under `message` (the dsh
// Message envelope — see session-format-v2-to-v3/src/payload.ts:226-241
// for the system-message canonical form).
func messageIDOf(ev Event) string {
	data, ok := ev.Data.(map[string]any)
	if !ok {
		return ""
	}
	switch ev.Type {
	case "user/message":
		id, _ := data["id"].(string)
		return id
	case "assistant/message", "tool/result", "system/message":
		inner, ok := data["message"].(map[string]any)
		if !ok {
			return ""
		}
		id, _ := inner["id"].(string)
		return id
	}
	return ""
}

// setMessageID writes a replacement id into the event data in place,
// reporting whether it landed.
func setMessageID(ev *Event, id string) bool {
	data, ok := ev.Data.(map[string]any)
	if !ok {
		return false
	}
	switch ev.Type {
	case "user/message":
		data["id"] = id
		return true
	case "assistant/message", "tool/result", "system/message":
		inner, ok := data["message"].(map[string]any)
		if !ok {
			return false
		}
		inner["id"] = id
		return true
	}
	return false
}

// claimMessageID registers a surface event's message id, re-minting it when
// the log already holds that id. Caller holds s.mu.
func (s *Session) claimMessageID(ev *Event) {
	if !surfaceEligibleTypes[ev.Type] {
		return
	}
	id := messageIDOf(*ev)
	if id == "" {
		return
	}
	if s.seenMessageIDs == nil {
		s.seenMessageIDs = map[string]bool{}
	}
	if !s.seenMessageIDs[id] {
		s.seenMessageIDs[id] = true
		return
	}
	fresh := llm.MintMessageID()
	for s.seenMessageIDs[fresh] {
		fresh = llm.MintMessageID()
	}
	if !setMessageID(ev, fresh) {
		// Could not rewrite the payload: leave the event alone rather than
		// half-mutate it. The duplicate is still reported below.
		s.logger().Warn("duplicate message id could not be re-minted",
			"session", s.header.ID, "type", ev.Type, "id", id)
		return
	}
	s.seenMessageIDs[fresh] = true
	s.logger().Warn("duplicate message id re-minted",
		"session", s.header.ID, "type", ev.Type, "duplicate", id, "reminted", fresh)
}

// indexMessageIDs seeds the id index from a log being replayed. Replay NEVER
// re-mints or rejects: an existing log with duplicates must still load, or a
// truncated transcript would become a session that cannot be opened at all.
// Duplicates are reported once so the operator can run
// cmd/repair-message-ids.
func (s *Session) indexMessageIDs() {
	s.seenMessageIDs = make(map[string]bool, len(s.events))
	dupes := 0
	for _, ev := range s.events {
		if !surfaceEligibleTypes[ev.Type] {
			continue
		}
		id := messageIDOf(ev)
		if id == "" {
			continue
		}
		if s.seenMessageIDs[id] {
			dupes++
			continue
		}
		s.seenMessageIDs[id] = true
	}
	if dupes > 0 {
		s.logger().Warn("session log carries duplicate message ids; the conversation view truncates at the first collision — run cmd/repair-message-ids",
			"session", s.header.ID, "duplicates", dupes)
	}
}

// logger returns the store's logger, or the default one for a detached
// session (Prepare's staging sessions have no store yet).
func (s *Session) logger() *slog.Logger {
	if s.store != nil && s.store.ctx != nil {
		if l := s.store.ctx.Logger(); l != nil {
			return l
		}
	}
	return slog.Default()
}
