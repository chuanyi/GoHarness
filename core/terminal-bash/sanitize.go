package terminalbash

import (
	"strings"
)

// Sanitizer is a streaming terminal-control sanitizer (dsh terminal-bash/src/sanitize.ts).
//
// It strips CSI / OSC / short escape sequences while preserving
// split-sequence carry across chunks. Full terminal emulation is
// deliberately deferred (dsh parity); ordinary line output + the
// private prompt marker are the supported contract.
type Sanitizer struct {
	pending                string
	discardMode            string // "" | "osc" | "csi"
	discardOscEscape       bool
	trailingCarriageReturn bool
	trackingPromptTail     bool
}

// NewSanitizer creates a fresh sanitizer.
func NewSanitizer() *Sanitizer {
	return &Sanitizer{}
}

// PROMPT_MARKER_PREFIX is the OSC marker emitted by the controlled
// bash before each prompt (dsh sanitize.ts:6).
const PROMPT_MARKER_PREFIX = "133;D;"

// CONTROLLED_PROMPT is the exact printable prompt emitted after the
// private marker (dsh sanitize.ts:9).
const CONTROLLED_PROMPT = "dsh> "

// SanitizedChunk is one sanitized chunk plus whether it contained
// the owned prompt marker (dsh sanitize.ts:13-18).
type SanitizedChunk struct {
	Text       string
	Prompt     bool
	PromptTail string // printable text after the latest owned marker
}

// Push consumes one decoded chunk and returns printable text plus
// whether the private prompt marker completed.
func (s *Sanitizer) Push(chunk string) SanitizedChunk {
	s.pending += s.discardPrefix(chunk)
	text := ""
	prompt := false
	includePromptTail := s.trackingPromptTail
	promptTail := ""

	appendText := func(v string) {
		text += v
		if s.trackingPromptTail {
			promptTail += v
		}
	}

	pending := s.pending
	idx := 0
	for idx < len(pending) {
		esc := strings.IndexByte(pending[idx:], 0x1b)
		if esc < 0 {
			appendText(pending[idx:])
			idx = len(pending)
			break
		}
		esc += idx
		appendText(pending[idx:esc])
		if esc+1 >= len(pending) {
			idx = esc
			break
		}
		kind := pending[esc+1]
		if kind == ']' {
			bel := strings.IndexByte(pending[esc+2:], 0x07)
			strTerm := strings.Index(pending[esc+2:], "\x1b\\")
			belRel := -1
			strRel := -1
			if bel >= 0 {
				belRel = bel + 1
			}
			if strTerm >= 0 {
				strRel = strTerm + 2
			}
			end := -1
			switch {
			case belRel >= 0 && strRel >= 0:
				if belRel < strRel {
					end = belRel
				} else {
					end = strRel
				}
			case belRel >= 0:
				end = belRel
			case strRel >= 0:
				end = strRel
			}
			if end < 0 {
				idx = esc
				break
			}
			end += esc + 2
			content := pending[esc+2 : end]
			if strings.HasPrefix(content, PROMPT_MARKER_PREFIX) {
				prompt = true
				s.trackingPromptTail = true
				includePromptTail = true
				promptTail = ""
			}
			idx = end
			continue
		}
		if kind == '[' {
			end := esc + 2
			for end < len(pending) {
				c := pending[end]
				if c >= 0x40 && c <= 0x7e {
					break
				}
				end++
			}
			if end >= len(pending) {
				idx = esc
				break
			}
			idx = end + 1
			continue
		}
		idx = esc + 2
	}
	s.pending = pending[idx:]
	s.enforcePendingBound()

	out := SanitizedChunk{
		Text:   normalizeTerminalText(s.completeTrailingCR(text)),
		Prompt: prompt,
	}
	if includePromptTail {
		out.PromptTail = promptTail
	}
	return out
}

// Flush returns remaining printable text when the PTY exits.
func (s *Sanitizer) Flush() string {
	text := s.pending
	if strings.HasPrefix(text, "\x1b") {
		text = ""
	}
	s.pending = ""
	s.discardMode = ""
	s.discardOscEscape = false
	s.trackingPromptTail = false
	out := normalizeTerminalText(s.completeTrailingCR(text))
	if s.trailingCarriageReturn {
		out += "\n"
		s.trailingCarriageReturn = false
	}
	return out
}

func (s *Sanitizer) completeTrailingCR(text string) string {
	if s.trailingCarriageReturn {
		text = "\r" + text
	}
	s.trailingCarriageReturn = false
	if strings.HasSuffix(text, "\r") {
		text = text[:len(text)-1]
		s.trailingCarriageReturn = true
	}
	return text
}

func (s *Sanitizer) discardPrefix(chunk string) string {
	if s.discardMode == "" {
		return chunk
	}
	if s.discardMode == "csi" {
		for i := 0; i < len(chunk); i++ {
			c := chunk[i]
			if c >= 0x40 && c <= 0x7e {
				s.discardMode = ""
				return chunk[i+1:]
			}
		}
		return ""
	}
	// osc mode
	idx := 0
	if s.discardOscEscape {
		s.discardOscEscape = false
		if strings.HasPrefix(chunk, "\\") {
			s.discardMode = ""
			return chunk[1:]
		}
	}
	for idx < len(chunk) {
		c := chunk[idx]
		if c == 0x07 {
			s.discardMode = ""
			return chunk[idx+1:]
		}
		if c == 0x1b {
			if idx+1 < len(chunk) && chunk[idx+1] == '\\' {
				s.discardMode = ""
				return chunk[idx+2:]
			}
			if idx+1 == len(chunk) {
				s.discardOscEscape = true
			}
		}
		idx++
	}
	return ""
}

func (s *Sanitizer) enforcePendingBound() {
	// dsh uses Buffer.byteLength for the bound (maxPendingBytes).
	// We use a sane cap (default 64 KiB) to avoid unbounded growth.
	const maxPending = 64 * 1024
	if len(s.pending) > maxPending {
		if len(s.pending) > 1 && s.pending[1] == ']' {
			s.discardMode = "osc"
		} else {
			s.discardMode = "csi"
		}
		s.pending = ""
	}
}

// normalizeTerminalText collapses CRLF and lone CR to LF and strips BEL.
func normalizeTerminalText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.ReplaceAll(text, "\x07", "")
	return text
}

// BashPromptSetup is the bash PROMPT_COMMAND that emits the OSC 133;D
// marker before each prompt (dsh terminal-bash/src/index.ts:84-86).
const BashPromptSetup = `printf "\\033]133;D;%s\\007" "$?"; PS1='dsh> '`

// PwshPromptSetup is the pwsh prompt function equivalent (dsh
// terminal-bash/src/index.ts:97).
const PwshPromptSetup = "function prompt { [Console]::Write([char]27 + ']133;D;' + [int]$LASTEXITCODE + [char]7); 'dsh> ' }"

// ChildEnv returns the merged environment entries for a fresh PTY
// session (dsh terminal-bash/src/index.ts:64-89). Common entries
// (TERM=dumb / PAGER=cat / DSH_SHELL=1 / DSH_SESSION_ID /
// DSH_PTY_SESSION_ID) plus dialect-specific (PROMPT_COMMAND for
// bash, NO_COLOR=1 for pwsh).
func ChildEnv(ownerID string, sessionID string, dialect string) map[string]string {
	env := map[string]string{
		"TERM":               "dumb",
		"PAGER":              "cat",
		"GIT_PAGER":          "cat",
		"DSH_SHELL":          "1",
		"DSH_SESSION_ID":     ownerID,
		"DSH_PTY_SESSION_ID": string(sessionID),
	}
	if dialect == "pwsh" {
		env["NO_COLOR"] = "1"
	} else {
		env["PS1"] = "dsh> "
		env["PROMPT_COMMAND"] = BashPromptSetup
		env["BASH_SILENCE_DEPRECATION_WARNING"] = "1"
	}
	return env
}
