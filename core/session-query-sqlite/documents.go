// Semantic text extraction from session.Event slices. Produces the
// SessionEventSearchDocument rows that the FTS5 index stores, plus the
// session fingerprint that detects log changes for incremental reconcile.
//
// dsh parity (buildSessionEventSearchDocuments + observeSession +
// selectedDocumentsSql). Events that produce no semantic text (system/
// message, turn/*, session/title, compaction/*) are skipped — indexing
// them would flood every search query with the system prompt.

package sessionquerysqlite

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"go-harness/core/session"
	"go-harness/util/losslessjson"
)

// indexableEventTypes are the event types whose semantic text enters the
// FTS5 corpus. Aligns with dsh SessionEventSearchDocument.text
// extraction; everything else (system prompt, turn markers, compaction
// checkpoints, session/title) is excluded to keep search precision high.
var indexableEventTypes = map[string]bool{
	"user/message":      true,
	"assistant/message": true,
	"tool/call":         true,
	"tool/result":       true,
}

// extractDocuments folds one session's events into FTS5-indexable
// documents. Events whose Data cannot be losslessly parsed are skipped
// (defensive: surface fold already validated them, so this should not
// fire in practice — see session/session.go foldAppend).
func extractDocuments(header session.Header, events []session.Event) []SessionEventSearchDocument {
	docs := make([]SessionEventSearchDocument, 0, len(events))
	for _, ev := range events {
		if !indexableEventTypes[ev.Type] {
			continue
		}
		text := extractText(ev)
		if text == "" {
			continue
		}
		surface := surfaceOf(ev)
		docs = append(docs, SessionEventSearchDocument{
			SessionID: header.ID,
			Seq:       ev.Seq,
			Type:      ev.Type,
			Time:      ev.Time,
			Surface:   surface,
			Text:      text,
		})
	}
	return docs
}

// extractText returns the semantic text for one indexed event. Empty
// string means the event does not contribute to search. Failure modes
// (unknown type, empty content, decode error) all collapse to "" rather
// than panic — the surface fold already admitted the event, so this is
// best-effort.
func extractText(ev session.Event) string {
	switch ev.Type {
	case "user/message":
		// dsh shape: {turn, step, content: [...]}
		if m, ok := ev.Data.(map[string]any); ok {
			if content, ok := m["content"]; ok {
				return flattenContentBlocks(content)
			}
		}
		return ""
	case "assistant/message":
		// dsh shape: {turn, step, message: {content: [...]}}
		if m, ok := ev.Data.(map[string]any); ok {
			if msg, ok := m["message"].(map[string]any); ok {
				return flattenContentBlocks(msg["content"])
			}
		}
		return ""
	case "tool/call":
		// dsh shape: {name, arguments}; tool name + JSON of arguments
		// gives the model a searchable hint of what the tool did.
		if m, ok := ev.Data.(map[string]any); ok {
			name := stringOf(m["name"])
			args := stringifyArgs(m["arguments"])
			if name == "" {
				return args
			}
			if args == "" {
				return name
			}
			return name + " " + args
		}
		return ""
	case "tool/result":
		// dsh shape: {callId, message: {content: [...]}}
		if m, ok := ev.Data.(map[string]any); ok {
			if msg, ok := m["message"].(map[string]any); ok {
				return flattenContentBlocks(msg["content"])
			}
		}
		return ""
	}
	return ""
}

// flattenContentBlocks flattens an llm.ContentBlock array to a single
// whitespace-joined string. Mirrors core/session-query/search.go:
// flattenBlocks (single source of truth — keep these two in sync if
// either evolves).
func flattenContentBlocks(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case []any:
		return flattenAnySlice(t)
	case map[string]any:
		if s, ok := t["text"].(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func flattenAnySlice(t []any) string {
	var sb strings.Builder
	for _, b := range t {
		switch m := b.(type) {
		case map[string]any:
			if s, ok := m["text"].(string); ok && s != "" {
				sb.WriteString(s)
				sb.WriteByte(' ')
			}
		case string:
			if m != "" {
				sb.WriteString(m)
				sb.WriteByte(' ')
			}
		}
	}
	return strings.TrimSpace(sb.String())
}

// stringifyArgs JSON-marshals tool-call arguments; falls back to
// fmt.Sprintf on non-JSON types so unusual values don't crash indexing.
func stringifyArgs(v any) string {
	if v == nil {
		return ""
	}
	raw, err := losslessjson.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return strings.TrimSpace(string(raw))
}

// stringOf safely reads a string field from a map.
func stringOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// surfaceOf maps a session.Event onto the canonical surface tag (current
// / shadowed / log-only). go-harness's SurfaceOp is a struct of bool
// flags; Append=true means the event is on the visible model surface,
// Replace=true means it shadows a prior surface range, and the zero
// value (no surfaceOp marker) covers legacy events and non-surface types.
func surfaceOf(ev session.Event) string {
	if ev.SurfaceOp.Replace {
		return "shadowed"
	}
	if ev.SurfaceOp.Append {
		return "current"
	}
	// Fallback: events with no surfaceOp metadata (legacy seeds, internal
	// events that never reached the model surface) — still indexable, just
	// outside the model-visible fold.
	return "log-only"
}

// computeFingerprint returns a stable base64url sha256 of the canonical
// JSON of header + events + inheritedEventCount (dsh observeSession).
// Used by reconcile to detect log changes between two observations.
func computeFingerprint(header session.Header, inheritedEventCount int, events []session.Event) string {
	payload := struct {
		Header              session.Header  `json:"header"`
		InheritedEventCount int             `json:"inheritedEventCount"`
		Events              []session.Event `json:"events"`
	}{
		Header:              header,
		InheritedEventCount: inheritedEventCount,
		Events:              events,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		// Hash of empty JSON as last-resort fallback — caller treats
		// this as "fingerprint changed, must reconcile".
		return base64.RawURLEncoding.EncodeToString(emptySha256())
	}
	sum := sha256.Sum256(raw)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// emptySha256 returns the sha256 of an empty input. Only used as a
// fallback when JSON marshaling of the fingerprint payload fails.
func emptySha256() []byte {
	sum := sha256.Sum256(nil)
	return sum[:]
}
