package terminalbash

// BoundedBuffer is a UTF-8 byte-capped scrollback with optional line
// cap (dsh terminal-bash/src/session.ts BoundedTextBuffer).
//
// Reads are O(n) over retained bytes only; appends amortize text
// storage via coalesced chunks. The buffer is not goroutine-safe —
// callers must serialize access (LocalPtySession holds a single
// read goroutine).
type BoundedBuffer struct {
	maxBytes int
	maxLines int

	buf     []byte
	lines   int
	dropped bool
}

// NewBoundedBuffer creates a buffer capped at maxBytes bytes and
// (optionally) maxLines retained lines. maxLines <= 0 disables the
// line cap.
func NewBoundedBuffer(maxBytes, maxLines int) *BoundedBuffer {
	if maxBytes <= 0 {
		maxBytes = 4 * 1024 * 1024
	}
	return &BoundedBuffer{
		maxBytes: maxBytes,
		maxLines: maxLines,
	}
}

// Truncated reports whether any bytes were dropped from the head.
func (b *BoundedBuffer) Truncated() bool { return b.dropped }

// Bytes returns the current retained text.
func (b *BoundedBuffer) Bytes() []byte { return b.buf }

// Append appends text and evicts from the head when caps are exceeded.
func (b *BoundedBuffer) Append(text string) {
	if text == "" {
		return
	}
	b.buf = append(b.buf, text...)
	for _, c := range text {
		if c == '\n' {
			b.lines++
		}
	}
	b.evict()
}

// evict drops bytes from the head while over caps.
func (b *BoundedBuffer) evict() {
	for len(b.buf) > b.maxBytes || (b.maxLines > 0 && b.lines > b.maxLines) {
		// Drop up to and including the next newline (preserves line
		// boundaries when line cap is the binding constraint).
		nl := indexByte(b.buf, '\n')
		if nl < 0 {
			nl = len(b.buf) - 1
		} else {
			// include the newline
			nl++
		}
		b.buf = b.buf[nl:]
		if b.maxLines > 0 && b.lines > b.maxLines {
			b.lines--
		}
		b.dropped = true
		if len(b.buf) == 0 {
			break
		}
	}
}

// Lines returns the number of newlines in the retained text.
func (b *BoundedBuffer) Lines() int { return b.lines }

// Snapshot returns the retained text + truncated flag.
func (b *BoundedBuffer) Snapshot() (string, bool) {
	return string(b.buf), b.dropped
}

// indexByte is a small allocation-free helper.
func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}
