// Package sessionquery is the Go port of @deepseek-ai/dsh-session-query
// (Phase 2 #4 — Option A: substring, no SQLite).
//
// dsh's full session-query ships an SQLite FTS5 index plus a tracing
// store and a unicode-aware tokenizer; that work is deferred
// (docs/plugin-port-manifest.md §2.4). Option A trades correctness for shippability: a single linear
// scan over the live session store plus a cold-persistence fallback for
// durable sessions, with case-insensitive substring matching over the
// user/assistant message text. The corpus is small enough at this
// stage of Phase 2 that a naive scan is well under a second, and the
// model-facing tool can already exercise it.
package sessionquery

import (
	"sort"
	"strings"

	"go-harness/core/session"
)

// Role values are the wire-stable strings the front-end's session-query
// tool surface recognizes. We never invent new strings here — the dsh
// index.ts enums are the single source of truth.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// Hit is one matched message row (dsh session-query Observation shape
// subset). Snippet is the match window (snippetBefore + match +
// snippetAfter) clamped to 240 chars so the model can read it inline.
type Hit struct {
	SessionID string `json:"sessionId"`
	Role      string `json:"role"`
	Seq       int64  `json:"seq"`
	Snippet   string `json:"snippet"`
	Score     int    `json:"score"`
}

// SourceSession is one corpus entry — an id paired with the durable
// events list. We accept a pre-flattened shape (not a live
// *session.Session) so the search path is testable without spinning up
// a session.Store on disk, and so future SQLite or FTS5 backends slot
// in by populating Sources the same way.
type SourceSession struct {
	ID     string
	Events []session.Event
}

// Query is the Search input (in-process call; the tool layer maps the
// dsh JSON-schema args into these fields).
type Query struct {
	Text           string
	Limit          int    // default 10 when zero or negative
	Scope          string // "all" (default) or "current"
	CurrentSession string // session id of the calling agent when Scope=="current"
	Sources        []SourceSession
}

// Search runs the substring scan and returns up to q.Limit hits ordered
// by score then by recency. Empty Sources means an empty corpus; the
// caller (Service) is responsible for the live/cold merge.
//
// Returns nil (not an error) when nothing matches — the model just sees
// an empty hits array.
func Search(q Query) []Hit {
	if strings.TrimSpace(q.Text) == "" {
		return nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 10
	}
	needle := strings.ToLower(q.Text)

	hits := make([]Hit, 0, limit*2)
	for _, src := range q.Sources {
		if q.Scope == "current" && src.ID != q.CurrentSession {
			continue
		}
		scanEvents(src.ID, src.Events, needle, &hits)
	}
	// order by score desc, then seq desc (most recent first within equal
	// score groups — matches dsh observation sort)
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Seq > hits[j].Seq
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// scanEvents folds one session's events, appending any matching rows to
// *hits. We bail at one hit per (role, seq) row — the model is searching
// for conversation context, not counting word frequency. Score is the
// number of substring occurrences inside the row's message text (a
// longer message with more matches ranks higher than a short one).
func scanEvents(sessionID string, events []session.Event, needle string, hits *[]Hit) {
	for _, ev := range events {
		var role string
		switch ev.Type {
		case "user/message":
			role = RoleUser
		case "assistant/message":
			role = RoleAssistant
		default:
			continue
		}
		text := messageText(ev.Data)
		if text == "" {
			continue
		}
		lower := strings.ToLower(text)
		if !strings.Contains(lower, needle) {
			continue
		}
		score := strings.Count(lower, needle)
		*hits = append(*hits, Hit{
			SessionID: sessionID,
			Role:      role,
			Seq:       ev.Seq,
			Snippet:   makeSnippet(text, lower, needle, 240),
			Score:     score,
		})
	}
}

// messageText best-effort flattens the user/assistant message data to a
// single string. We accept whatever shape the agent-loop wrote: string
// content (user), or the typed assistant blocks ([]ContentBlock).
func messageText(data any) string {
	if data == nil {
		return ""
	}
	switch v := data.(type) {
	case string:
		return v
	case map[string]any:
		// dsh assistant/message: {turn, step, message: {content: [...]}}
		if msg, ok := v["message"].(map[string]any); ok {
			if content, ok := msg["content"]; ok {
				return flattenBlocks(content)
			}
		}
		// dsh user/message: {content: [{type:"text", text:"..."}]}
		if content, ok := v["content"]; ok {
			return flattenBlocks(content)
		}
		// fallthrough: best-effort stringify
	}
	return ""
}

func flattenBlocks(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var sb strings.Builder
		for _, b := range t {
			if m, ok := b.(map[string]any); ok {
				if s, ok := m["text"].(string); ok {
					sb.WriteString(s)
					sb.WriteByte(' ')
				}
			}
		}
		return strings.TrimSpace(sb.String())
	}
	return ""
}

// makeSnippet returns a window of at most maxLen chars centered on the
// first occurrence of needle in lower. Ellipses are added when the
// window is clamped. lower is the lower-cased text — needle is already
// lower-cased.
func makeSnippet(text, lower, needle string, maxLen int) string {
	idx := strings.Index(lower, needle)
	if idx < 0 {
		if len(text) <= maxLen {
			return text
		}
		return text[:maxLen] + "..."
	}
	// Center a window of maxLen around idx.
	half := maxLen / 2
	start := idx - half
	if start < 0 {
		start = 0
	}
	end := start + maxLen
	if end > len(text) {
		end = len(text)
	}
	// Try not to cut mid-rune; back up to the nearest byte that is the
	// start of a UTF-8 sequence (high two bits != 10).
	for start > 0 && (text[start]&0xC0) == 0x80 {
		start--
	}
	prefix := ""
	if start > 0 {
		prefix = "..."
	}
	suffix := ""
	if end < len(text) {
		suffix = "..."
	}
	return prefix + text[start:end] + suffix
}
