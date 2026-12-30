package toolterminal

import (
	"fmt"
	"unicode/utf8"
)

// BoundTermBytes writes one complete terminal acknowledgement while
// preserving UTF-8 cuts (dsh render.ts:boundTerminalText).
//
// text is the rendered payload; maxBytes is the final result cap.
// Returns the same text if it fits; otherwise truncates from the
// head and appends "[output truncated]" up to the cap.
func BoundTermBytes(text string, maxBytes int) string {
	if maxBytes <= 0 {
		return text
	}
	if len(text) <= maxBytes {
		return text
	}
	const marker = "[output truncated]"
	if len(marker) >= maxBytes {
		// The marker alone doesn't fit; keep tail of the marker.
		return retainBytes(marker, maxBytes, false)
	}
	body := retainBytes(text, maxBytes-len(marker), false)
	return body + marker
}

// RenderSpawn returns the model-facing spawn acknowledgement
// (dsh render.ts:renderSpawn).
type RenderedSpawn struct {
	SessionID string
	Name      string
	Type      string
	Motd      string
}

func RenderSpawn(r RenderedSpawn, maxBytes int) string {
	label := r.SessionID
	if r.Name != "" {
		label = fmt.Sprintf("%s (%s)", r.SessionID, r.Name)
	}
	prefix := fmt.Sprintf("started terminal session %s [type: %s]\n", label, r.Type)
	motd := r.Motd
	if motd == "" {
		motd = "(no startup output)"
	}
	complete := prefix + motd
	if len(complete) <= maxBytes {
		return complete
	}
	// Truncate motd to fit.
	tailMax := maxBytes - len(prefix) - len("[output truncated]")
	if tailMax <= 0 {
		return retainBytes(complete, maxBytes, false)
	}
	body := retainBytes(motd, tailMax, false)
	return prefix + body + "[output truncated]"
}

// RenderSend returns the model-facing send acknowledgement.
type RenderedSend struct {
	Viewport      string
	WaitReason    string // stdin_read | inferred_idle | timeout | session_exit
	SessionStatus struct {
		Kind     string // running | exited
		ExitCode *int
		Signal   string
	}

	Truncated bool
}

func RenderSend(r RenderedSend, maxBytes int) string {
	output := r.Viewport
	if output == "" {
		output = "(no new output)"
	}
	var statusStr string
	if r.SessionStatus.Kind == "running" {
		statusStr = "running"
	} else {
		ec := "null"
		if r.SessionStatus.ExitCode != nil {
			ec = fmt.Sprintf("%d", *r.SessionStatus.ExitCode)
		}
		sg := r.SessionStatus.Signal
		if sg == "" {
			sg = "null"
		}
		statusStr = fmt.Sprintf("exited code=%s signal=%s", ec, sg)
	}
	suffix := fmt.Sprintf("\n[wait: %s]\n[session: %s]", r.WaitReason, statusStr)
	if r.Truncated {
		suffix += "\n[output truncated]"
	}
	return boundBodyWithSuffix(output, suffix, maxBytes)
}

// RenderRead returns the model-facing read acknowledgement.
type RenderedRead struct {
	Text       string
	TotalLines int
	LineBegin  int
	LineEnd    int
	Truncated  bool
}

func RenderRead(r RenderedRead, maxBytes int) string {
	output := r.Text
	if output == "" {
		output = "(no retained output)"
	}
	suffix := fmt.Sprintf("\n[lines: %d-%d of %d]", r.LineBegin, r.LineEnd, r.TotalLines)
	return boundBodyWithSuffix(output, suffix, maxBytes)
}

// RenderList returns the owner-visible live sessions (dsh
// render.ts:renderList).
type RenderedSessionSnapshot struct {
	SessionID string
	Name      string
	Type      string
	Status    string // "running" | formatted exited
	PID       *int
}

func RenderList(sessions []RenderedSessionSnapshot, maxBytes int) string {
	if len(sessions) == 0 {
		return "(no terminal sessions)"
	}
	out := ""
	for i, s := range sessions {
		if i > 0 {
			out += "\n"
		}
		name := ""
		if s.Name != "" {
			name = fmt.Sprintf(" (%s)", s.Name)
		}
		pid := ""
		if s.PID != nil {
			pid = fmt.Sprintf(" pid=%d", *s.PID)
		}
		out += fmt.Sprintf("%s%s [%s] %s%s", s.SessionID, name, s.Type, s.Status, pid)
	}
	return boundBodyWithSuffix(out, "", maxBytes)
}

// RenderSendRead formats one incremental background operation read.
type RenderedSendRead struct {
	Delta     string
	Truncated bool
}

func RenderSendRead(r RenderedSendRead) string {
	sep := ""
	if r.Delta != "" && r.Delta[len(r.Delta)-1] != '\n' {
		sep = "\n"
	}
	if r.Truncated {
		return r.Delta + sep + "[output truncated]"
	}
	return r.Delta
}

// --- helpers ---

// retainBytes returns up to maxBytes bytes from the head of s while
// preserving UTF-8 boundaries (dsh render.ts:97).
func retainBytes(s string, maxBytes int, _ bool) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	// Walk back to a UTF-8 boundary that fits in maxBytes.
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// boundBodyWithSuffix returns content+suffix if it fits; otherwise
// truncates content and preserves suffix.
func boundBodyWithSuffix(content, suffix string, maxBytes int) string {
	if maxBytes <= 0 {
		return content + suffix
	}
	if len(content)+len(suffix) <= maxBytes {
		return content + suffix
	}
	tailMax := maxBytes - len(suffix) - len("[output truncated]")
	if tailMax <= 0 {
		return retainBytes(suffix, maxBytes, false)
	}
	body := retainBytes(content, tailMax, false)
	return body + suffix + "[output truncated]"
}
