package sessionreference

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"go-harness/core/compaction"
	"go-harness/llm/llm"
)

// ConversationItem is one text-only projected message (dsh
// ReferencedConversationItem).
type ConversationItem struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// SessionData is the snapshot serialized inside the untrusted prompt (dsh
// ReferencedSessionData). Field order is the dsh wire order.
type SessionData struct {
	SessionID          string             `json:"sessionId"`
	Label              string             `json:"label"`
	Cwd                *string            `json:"cwd"`
	CapturedThroughSeq *int64             `json:"capturedThroughSeq"`
	Conversation       []ConversationItem `json:"conversation"`
}

// RetentionStats are the retention facts stored beside the durable context
// (dsh ReferenceRetentionStats).
type RetentionStats struct {
	Compacted        bool `json:"compacted"`
	OriginalMessages int  `json:"originalMessages"`
	RetainedMessages int  `json:"retainedMessages"`
	OmittedMessages  int  `json:"omittedMessages"`
	OmittedBytes     int  `json:"omittedBytes"`
	Truncated        bool `json:"truncated"`
}

// Snapshot is one current-surface observation of a source session (dsh
// SessionSurfaceSnapshot, reduced to what projection reads).
type Snapshot struct {
	SessionID          string
	Cwd                string
	FormatVersion      int
	CapturedThroughSeq *int64
	Surface            []llm.Message
}

type projectedItem struct {
	ConversationItem
	checkpoint   bool
	originalText string
	omittedBytes int
}

// project keeps current user/assistant conversation text, excluding tools,
// reasoning, and injected context (dsh projectSessionConversation). Human
// user messages and compaction checkpoints count as user text.
func project(surface []llm.Message) []projectedItem {
	var out []projectedItem
	for _, m := range surface {
		switch m.Role {
		case llm.RoleUser:
			checkpoint := compaction.IsCheckpointSource(m.Source)
			if !checkpoint && m.Source.Kind != llm.SourceUser {
				continue
			}
			if text := textContent(m.Content); text != "" {
				out = append(out, projectedItem{ConversationItem{Role: "user", Text: text}, checkpoint, text, 0})
			}
		case llm.RoleAssistant:
			if text := textContent(m.Content); text != "" {
				out = append(out, projectedItem{ConversationItem{Role: "assistant", Text: text}, false, text, 0})
			}
		}
	}
	return out
}

func textContent(content []llm.ContentBlock) string {
	var parts []string
	for _, b := range content {
		if b.Type == llm.BlockText {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// tagSafe serializes JSON while preventing source data from spelling an
// XML-like opening tag (dsh stringifyTagSafeJson).
func tagSafe(v any) string {
	return string(bytes.ReplaceAll(stringify(v), []byte("<"), []byte(`\`+"u003c")))
}

// Retained is one fitted snapshot: the preview, the full projection from the
// same capture, and the retention facts.
type Retained struct {
	Data     SessionData
	FullData SessionData
	Stats    RetentionStats
}

// Retain fits one projected snapshot into an exact rendered JSON-object byte
// cap (dsh retainReferencedSession): drop the oldest non-checkpoint messages
// (never the newest) first, then shorten the longest remaining message
// head+tail with an omission notice. ok is false when fixed data cannot fit.
func Retain(snap Snapshot, label string, maxBytes int) (Retained, bool) {
	original := project(snap.Surface)
	retained := append([]projectedItem(nil), original...)
	omittedMessages, droppedBytes := 0, 0
	var cwd *string
	if snap.Cwd != "" {
		c := snap.Cwd
		cwd = &c
	}
	data := func() SessionData {
		conv := make([]ConversationItem, 0, len(retained))
		for _, it := range retained {
			conv = append(conv, it.ConversationItem)
		}
		return SessionData{SessionID: snap.SessionID, Label: label, Cwd: cwd, CapturedThroughSeq: snap.CapturedThroughSeq, Conversation: conv}
	}
	full := data()
	size := func() int { return len(tagSafe(data())) }

	for size() > maxBytes {
		newest := len(retained) - 1
		drop := -1
		for i, it := range retained {
			if !it.checkpoint && i != newest {
				drop = i
				break
			}
		}
		if drop < 0 {
			break
		}
		omittedMessages++
		droppedBytes += len(retained[drop].originalText)
		retained = append(retained[:drop], retained[drop+1:]...)
	}

	for size() > maxBytes {
		longest, longestBytes := -1, 0
		for i, it := range retained {
			if n := len(it.Text); n > longestBytes {
				longest, longestBytes = i, n
			}
		}
		if longest < 0 || longestBytes == 0 {
			return Retained{}, false
		}
		target := max(0, longestBytes-(size()-maxBytes))
		text, omitted := truncateWithNotice(retained[longest].originalText, target)
		if text == retained[longest].Text {
			return Retained{}, false
		}
		retained[longest].Text = text
		retained[longest].omittedBytes = omitted
	}

	compacted := false
	for _, it := range original {
		compacted = compacted || it.checkpoint
	}
	omittedBytes := droppedBytes
	for _, it := range retained {
		omittedBytes += it.omittedBytes
	}
	return Retained{
		Data:     data(),
		FullData: full,
		Stats: RetentionStats{
			Compacted:        compacted,
			OriginalMessages: len(original),
			RetainedMessages: len(retained),
			OmittedMessages:  omittedMessages,
			OmittedBytes:     omittedBytes,
			Truncated:        omittedMessages > 0 || omittedBytes > 0,
		},
	}, true
}

// truncateWithNotice binary-searches the largest head+tail retention whose
// rendering with the omission notice fits maxOutputBytes (dsh
// truncateWithNotice).
func truncateWithNotice(text string, maxOutputBytes int) (string, int) {
	if len(text) <= maxOutputBytes {
		return text, 0
	}
	low, high := 0, maxOutputBytes
	bestText, bestOmitted := "", len(text)
	for low <= high {
		kept := (low + high) / 2
		retained, omitted := headTail(text, (kept+1)/2, kept/2)
		candidate := retained + "\n[… omitted " + itoa(omitted) + " UTF-8 bytes …]"
		if len(candidate) <= maxOutputBytes {
			bestText, bestOmitted = candidate, omitted
			low = kept + 1
		} else {
			high = kept - 1
		}
	}
	return bestText, bestOmitted
}

// headTail keeps up to headBytes from the start and tailBytes from the end,
// each trimmed to a UTF-8 boundary (dsh TextRetainer{kind:'headTail'}).
func headTail(text string, headBytes, tailBytes int) (string, int) {
	if headBytes+tailBytes >= len(text) {
		return text, 0
	}
	head := text[:headBytes]
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	tail := text[len(text)-tailBytes:]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return head + tail, len(text) - len(head) - len(tail)
}

func itoa(n int) string { return string(stringify(n)) }
