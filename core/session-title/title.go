// Package sessiontitle is the Go port of @deepseek-ai/dsh-session-title
// (merged with -session-title-first-prompt-llm): the durable session title —
// a deterministic fallback derived from the first eligible human message,
// optionally revised by one cheap auxiliary model call, and pinned the moment
// the user renames the session by hand.
//
// This file is the PURE layer: no cordis, no IO, no goroutines. The title
// lives in the session log as a last-wins `session/title` event; everything
// here folds or shapes that event. The wire face (host/apiproxy) and the
// persistence sidecar (core/session-persistence) both call into these
// functions so there is exactly ONE fold implementation in the process —
// two would be how a "stale but never wrong" projection row becomes wrong.
package sessiontitle

import (
	"encoding/json"
	"strings"

	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// EventType is the durable log event carrying the title (dsh session/title).
// It is deliberately absent from core/session's surfaceEligibleTypes: the
// title never enters the model's conversation surface.
const EventType = "session/title"

// Title source kinds (dsh SessionTitleSource). A user title PINS: automatic
// generation stops for the rest of the session's life.
const (
	SourceFallback = "fallback"
	SourceProvider = "provider"
	SourceUser     = "user"
)

// ModelRoute is the provider/model pair that produced a provider title.
type ModelRoute struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// Source records which path produced the current title (dsh
// SessionTitleSource discriminated union, flattened for Go).
type Source struct {
	Kind string `json:"kind"`
	// Provider is the registered generator's name (kind = provider).
	Provider string `json:"provider,omitempty"`
	// Model is the route the generator actually used (kind = provider).
	Model *ModelRoute `json:"model,omitempty"`
}

// Snapshot is the folded title state (dsh SessionTitleSnapshot).
type Snapshot struct {
	Title       string
	MessageSeqs []int64
	Source      Source
	EventSeq    int64
	UpdatedAt   int64
}

// Pinned reports whether the title was set by the user and must not be
// overwritten by automatic generation (dsh: source.kind === 'user').
func (s Snapshot) Pinned() bool { return s.Source.Kind == SourceUser }

// eventData is the on-wire shape of a session/title event's data.
type eventData struct {
	Title       string  `json:"title"`
	MessageSeqs []int64 `json:"messageSeqs"`
	Source      Source  `json:"source"`
}

// EventData builds the data payload for one session/title append. Callers
// pass it straight to Session.Append; messageSeqs cites the human messages
// the title was derived from (empty for a user rename).
func EventData(title string, messageSeqs []int64, source Source) map[string]any {
	if messageSeqs == nil {
		messageSeqs = []int64{}
	}
	seqs := make([]any, 0, len(messageSeqs))
	for _, seq := range messageSeqs {
		seqs = append(seqs, seq)
	}
	src := map[string]any{"kind": source.Kind}
	if source.Provider != "" {
		src["provider"] = source.Provider
	}
	if source.Model != nil {
		src["model"] = map[string]any{"provider": source.Model.Provider, "model": source.Model.Model}
	}
	return map[string]any{"title": title, "messageSeqs": seqs, "source": src}
}

// decode renders one event's lossless data into v (the repo's established
// event-decode technique: losslessjson.Marshal then encoding/json).
func decode(ev session.Event, v any) bool {
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}

// FoldTitle folds the log to the current title (dsh foldSessionTitle):
// last-wins over session/title events. Returns false when the session has
// never been titled.
func FoldTitle(events []session.Event) (Snapshot, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Type != EventType {
			continue
		}
		var data eventData
		if !decode(ev, &data) || data.Title == "" {
			continue
		}
		return Snapshot{
			Title:       data.Title,
			MessageSeqs: data.MessageSeqs,
			Source:      data.Source,
			EventSeq:    ev.Seq,
			UpdatedAt:   ev.Time,
		}, true
	}
	return Snapshot{}, false
}

// TitleOf extracts the title from one session/title event, or "" for any
// other event or a malformed payload. This is the cheap single-event read
// used by the downlink frame broadcaster and the persistence checkpoint
// fold, neither of which needs the full snapshot.
func TitleOf(ev session.Event) string {
	if ev.Type != EventType {
		return ""
	}
	var data eventData
	if !decode(ev, &data) {
		return ""
	}
	return data.Title
}

// TitleOfLast scans a session event log for the last session/title event
// and returns its title (or "" if none). Used by the session/control
// stream baseline to seed the client's title projection without forcing
// a session.history round-trip.
func TitleOfLast(sess *session.Session) string {
	if sess == nil {
		return ""
	}
	var title string
	for _, ev := range sess.Events() {
		if t := TitleOf(ev); t != "" {
			title = t
		}
	}
	return title
}

// UserMessage is one eligible human message, reduced to what title
// generation needs.
type UserMessage struct {
	Seq  int64
	Text string
}

// CollectMessages returns the human messages eligible to derive a title
// from, in log order, up to and including throughSeq (dsh
// collectSessionTitleMessages). Pass 0 for throughSeq to take the whole log.
//
// The Source.Kind == user filter is load-bearing, not defensive. Several
// non-human events are also logged as `user/message`:
//
//   - the compaction checkpoint (core/compaction-basic/region.go appends one
//     with kind=plugin, plugin=compact) — titling a session after its own
//     compaction summary would be nonsense;
//   - tool results (kind=tool), subagent reports and settle notices
//     (kind=subagent-report / subagent-settled), coordinator relays.
func CollectMessages(events []session.Event, throughSeq int64) []UserMessage {
	out := make([]UserMessage, 0, 4)
	for _, ev := range events {
		if throughSeq > 0 && ev.Seq > throughSeq {
			break
		}
		if ev.Type != "user/message" {
			continue
		}
		var msg llm.Message
		if !decode(ev, &msg) || msg.Source.Kind != llm.SourceUser {
			continue
		}
		text := MessageText(msg)
		if CleanTitleText(text) == "" {
			continue
		}
		out = append(out, UserMessage{Seq: ev.Seq, Text: text})
	}
	return out
}

// MessageText joins a message's text blocks (reasoning and tool blocks are
// not title material).
func MessageText(msg llm.Message) string {
	parts := make([]string, 0, len(msg.Content))
	for _, block := range msg.Content {
		if block.Type == llm.BlockText && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}
