package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// quoted is dsh quoted (JSON.stringify of a string).
func quoted(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

// FileHandleText is dsh fileHandleText: the only representation a
// provider ever receives for a file block — its name, size, digest, and
// the read-only path the model should read on demand.
func FileHandleText(attachmentID, name string, bytes int, readonlyPath string, ok bool) string {
	digest := strings.TrimPrefix(attachmentID, "sha256:")
	if len(digest) > 8 {
		digest = digest[:8]
	}
	identity := fmt.Sprintf("File %s (%d bytes, sha256:%s)", quoted(name), bytes, digest)
	if !ok {
		return "[" + identity + " was uploaded, but the current execution environment cannot access a readable path. Report that limitation if its contents are needed; do not claim to have read it.]"
	}
	return "[" + identity + ": verbatim read-only copy saved at " + quoted(readonlyPath) +
		". Read that path with your file tools when its contents are needed; copy it to a writable location before modifying it. " +
		"When delegating file work, include this saved path in the delegation prompt; only subagents sharing this execution environment can read it.]"
}

// ProjectFilesToText is dsh projectFilesToText: every file block becomes
// handle text; messages without files are returned as-is (no copy).
func ProjectFilesToText(messages []Message, resolve func(attachmentID, name string, bytes int) (string, bool)) []Message {
	var out []Message
	for i, m := range messages {
		if !hasFileBlock(m.Content) {
			if out != nil {
				out = append(out, m)
			}
			continue
		}
		if out == nil {
			out = append(make([]Message, 0, len(messages)), messages[:i]...)
		}
		content := make([]ContentBlock, len(m.Content))
		for j, b := range m.Content {
			if b.Type == BlockFile {
				path, ok := "", false
				if resolve != nil {
					path, ok = resolve(b.AttachmentID, b.Name, b.Bytes)
				}
				b = NewTextBlock(FileHandleText(b.AttachmentID, b.Name, b.Bytes, path, ok))
			}
			content[j] = b
		}
		m.Content = content
		out = append(out, m)
	}
	if out == nil {
		return messages
	}
	return out
}

func hasFileBlock(blocks []ContentBlock) bool {
	for _, b := range blocks {
		if b.Type == BlockFile {
			return true
		}
	}
	return false
}
