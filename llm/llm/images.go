package llm

// Request image budget and offloaded-image projection (dsh
// packages/llm/llm/src/content.ts requiredImageOffload /
// projectOffloadedImages / offloadedImageText, llm-pi-ai
// maxRequestImageBytes).
//
// Images stay in history once read (read_image, attachments), so every
// request resends them. A route bounds the accumulated base64 image payload;
// a request over the bound fails with IMAGE_OFFLOAD_REQUIRED naming how many
// of the oldest retained occurrences must be offloaded. The recovery
// (compaction-image-offload) records a durable image/offload decision and
// retries; offloaded occurrences reach every later request as placeholder
// text naming the attachment and its read-only path.

import "fmt"

// CodeImageOffloadRequired is dsh IMAGE_OFFLOAD_REQUIRED_CODE.
const CodeImageOffloadRequired = "IMAGE_OFFLOAD_REQUIRED"

// DefaultMaxRequestImageBytes is the llm-pi-ai route default: the
// accumulated base64 image payload of one request (20 MiB).
const DefaultMaxRequestImageBytes = 20 * 1024 * 1024

// ImageBudgetAdapter is implemented by adapters whose routes declare their
// own request image bound (llm-pi-ai maxRequestImageBytes). A non-positive
// result means unbounded; adapters that do not implement it get the default.
type ImageBudgetAdapter interface {
	MaxRequestImageBytes(provider, model string) int
}

// MaxRequestImageBytes resolves one route's base64 image budget.
func (rt *LlmRuntime) MaxRequestImageBytes(provider, model string) int {
	if a, ok := rt.Resolve(provider); ok {
		if b, ok := a.(ImageBudgetAdapter); ok {
			return b.MaxRequestImageBytes(provider, model)
		}
	}
	return DefaultMaxRequestImageBytes
}

func base64Length(n int) int {
	return (n + 2) / 3 * 4
}

// visitImages walks image blocks depth-first (nested tool-result content
// included), the order dsh image indexes and budgets use.
func visitImages(blocks []ContentBlock, fn func(b *ContentBlock)) {
	for i := range blocks {
		if blocks[i].Type == BlockImage {
			fn(&blocks[i])
		}
		if len(blocks[i].Content) > 0 {
			visitImages(blocks[i].Content, fn)
		}
	}
}

// RequiredImageOffload is dsh requiredImageOffload for a base64 byte bound:
// how many of the oldest retained (not yet offloaded) occurrences must be
// offloaded before the request fits; zero when it already fits or the budget
// is unbounded.
func RequiredImageOffload(messages []Message, maxBytes int) int {
	if maxBytes <= 0 {
		return 0
	}
	var lengths []int
	total := 0
	for i := range messages {
		visitImages(messages[i].Content, func(b *ContentBlock) {
			if b.Offloaded {
				return
			}
			n := base64Length(b.Bytes)
			lengths = append(lengths, n)
			total += n
		})
	}
	excess := total - maxBytes
	if excess <= 0 {
		return 0
	}
	count, removed := 0, 0
	for _, n := range lengths {
		if removed >= excess {
			break
		}
		removed += n
		count++
	}
	return count
}

// ImageOffloadFailure is the failure a route reports when count more
// occurrences must be offloaded.
func ImageOffloadFailure(count, maxBytes int) *LlmFailure {
	return &LlmFailure{
		Code:          CodeImageOffloadRequired,
		Message:       fmt.Sprintf("request images exceed the route budget of %d base64 bytes; offload %d more image occurrence(s)", maxBytes, count),
		OffloadImages: count,
	}
}

// OffloadOldestInRequest marks the oldest count retained occurrences of a
// request-only message list as offloaded, copying the messages it changes.
// Used where the request is not a durable session surface (compaction
// summaries), so there is no decision to record.
func OffloadOldestInRequest(messages []Message, count int) []Message {
	if count <= 0 {
		return messages
	}
	out := make([]Message, len(messages))
	for i, m := range messages {
		if count > 0 && hasRetainedImage(m.Content) {
			m.Content = cloneBlocks(m.Content)
			visitImages(m.Content, func(b *ContentBlock) {
				if count > 0 && !b.Offloaded {
					b.Offloaded = true
					count--
				}
			})
		}
		out[i] = m
	}
	return out
}

func hasRetainedImage(blocks []ContentBlock) bool {
	found := false
	visitImages(blocks, func(b *ContentBlock) {
		if !b.Offloaded {
			found = true
		}
	})
	return found
}

func cloneBlocks(blocks []ContentBlock) []ContentBlock {
	out := make([]ContentBlock, len(blocks))
	copy(out, blocks)
	for i := range out {
		if len(out[i].Content) > 0 {
			out[i].Content = cloneBlocks(out[i].Content)
		}
	}
	return out
}

func imageIdentity(b ContentBlock) string {
	if b.Name == "" {
		return b.AttachmentID
	}
	return fmt.Sprintf("%s (%s)", quoted(b.Name), b.AttachmentID)
}

func imageExtension(mediaType string) string {
	switch mediaType {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	}
	return ""
}

// OffloadedImageText is dsh offloadedImageText: the per-occurrence
// placeholder naming the attachment and, when the execution world can read
// it, its normalized read-only path.
func OffloadedImageText(b ContentBlock, readonlyPath string, ok bool) string {
	identity := "image omitted to fit request image limits; " + imageIdentity(b) + "."
	if !ok {
		return "[" + identity + " No local normalized image path is available; ask the user to attach it again if needed.]"
	}
	access := fmt.Sprintf(" Normalized copy (read-only; may be resized or re-encoded): %s (%dx%dpx, %s).", quoted(readonlyPath), b.Width, b.Height, b.MediaType) +
		" Source dimensions, format, and byte size may differ." +
		" Copy to a writable path ending in " + imageExtension(b.MediaType) + " before editing."
	return "[" + identity + access + "]"
}

// ProjectOffloadedImages is dsh projectOffloadedImages: every offloaded
// occurrence becomes its placeholder text; messages without one are
// returned as-is.
func ProjectOffloadedImages(messages []Message, resolvePath func(b ContentBlock) (string, bool)) []Message {
	var out []Message
	for i, m := range messages {
		if !hasOffloaded(m.Content) {
			if out != nil {
				out = append(out, m)
			}
			continue
		}
		if out == nil {
			out = append(make([]Message, 0, len(messages)), messages[:i]...)
		}
		m.Content = replaceOffloaded(m.Content, resolvePath)
		out = append(out, m)
	}
	if out == nil {
		return messages
	}
	return out
}

func hasOffloaded(blocks []ContentBlock) bool {
	found := false
	visitImages(blocks, func(b *ContentBlock) {
		if b.Offloaded {
			found = true
		}
	})
	return found
}

func replaceOffloaded(blocks []ContentBlock, resolvePath func(b ContentBlock) (string, bool)) []ContentBlock {
	out := make([]ContentBlock, len(blocks))
	for i, b := range blocks {
		switch {
		case b.Type == BlockImage && b.Offloaded:
			path, ok := "", false
			if resolvePath != nil {
				path, ok = resolvePath(b)
			}
			out[i] = NewTextBlock(OffloadedImageText(b, path, ok))
		case len(b.Content) > 0:
			b.Content = replaceOffloaded(b.Content, resolvePath)
			out[i] = b
		default:
			out[i] = b
		}
	}
	return out
}
