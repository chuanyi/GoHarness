package shell

import (
	"io"
	"log/slog"
	"os"
	"sync"
	"unicode/utf8"
)

// OutputCollector captures a stream into a tail-keep buffer up to
// maxBytes, with overflow spilling to a private temp file (mode 0o600
// on POSIX, default Windows DACL on TEMP). The tail buffer always
// holds the LAST maxBytes of the stream; the spill file holds the
// FULL output from byte 0, written lazily when overflow begins. The
// overlap (last maxBytes are in both) is intentional and matches dsh
// packages/subprocess/subprocess-local/src/spawn.ts OutputCollector.
//
// The contract: Write is safe for concurrent use from cmd.Stdout /
// cmd.Stderr goroutines; Finalize must be called exactly once after
// the writer is closed (i.e. after cmd.Wait returns).
//
// decode, when non-nil, converts the accumulated tail bytes into the
// Text field at Finalize time. On Windows, LocalRuntime passes the
// OEM-codepage-aware decoder from ConsoleDecodeFunc so that bash →
// Windows PE builtin output (`where.exe`, `taskkill.exe`, etc.) on a
// non-English Windows is rescued from garbled UTF-8 mojibake. When
// nil (the default for tests and non-Windows), bytes are converted
// as-is — UTF-8 on POSIX, possibly garbled on Windows without a
// decoder.
type OutputCollector struct {
	mu            sync.Mutex
	maxBytes      int
	maxSpillBytes int64
	logger        *slog.Logger
	decode        func([]byte) string

	tail      []byte // last maxBytes of stream
	totalIn   int64  // total bytes seen
	spill     *os.File
	spillN    int64
	spillPath string

	// Observation window (dsh SubprocessOutputReader.readFrom): the last
	// obsCap raw bytes at absolute offsets, read without consuming by
	// background-job pumps. obsStart is the offset of obs[0]; closed is
	// set by Finalize so a trailing partial rune is flushed.
	obs      []byte
	obsStart int64
	obsCap   int
	closed   bool
}

// DefaultObserveBytes is the observation window a collector retains for
// offset readers (the job ring's live cap).
const DefaultObserveBytes = 256 * 1024

// StreamRead is one non-consuming offset read (dsh SubprocessOutputRead).
type StreamRead struct {
	// Text captured since the requested offset (the retained tail when
	// Lossy).
	Text string
	// Next is the whole-stream offset to resume from.
	Next int64
	// Lossy is true when the requested offset slid out of the window.
	Lossy bool
	// SpillPath names the file holding the complete stream, when one
	// exists.
	SpillPath string
}

// ReadFrom returns the bytes captured since `from` without consuming
// them. While the stream is open a trailing incomplete UTF-8 sequence is
// held back so a rune is never split across reads.
func (c *OutputCollector) ReadFrom(from int64) StreamRead {
	c.mu.Lock()
	defer c.mu.Unlock()
	res := StreamRead{Next: from, SpillPath: c.spillPath}
	if from >= c.totalIn {
		return res
	}
	if from < c.obsStart {
		res.Lossy = true
		from = c.obsStart
	}
	raw := c.obs[from-c.obsStart:]
	if !c.closed {
		raw = raw[:completeUTF8Prefix(raw)]
	}
	if len(raw) == 0 {
		res.Next = from
		return res
	}
	res.Next = from + int64(len(raw))
	if c.decode != nil && !utf8.Valid(raw) {
		res.Text = c.decode(raw)
	} else {
		res.Text = string(raw)
	}
	return res
}

// completeUTF8Prefix is the length of b without a trailing incomplete
// UTF-8 sequence (at most 3 bytes are held back).
func completeUTF8Prefix(b []byte) int {
	n := len(b)
	for i := 1; i <= 3 && i <= n; i++ {
		c := b[n-i]
		if c < 0x80 {
			return n
		}
		if utf8.RuneStart(c) {
			if !utf8.FullRune(b[n-i:]) {
				return n - i
			}
			return n
		}
	}
	return n
}

// NewOutputCollector builds a collector. maxBytes and maxSpillBytes
// must both be > 0. decode is optional; pass nil for the historical
// "bytes as UTF-8" behavior (matches what dsh does; safe on POSIX).
func NewOutputCollector(maxBytes int, maxSpillBytes int64, logger *slog.Logger) *OutputCollector {
	return NewOutputCollectorWithDec(maxBytes, maxSpillBytes, nil, logger)
}

// NewOutputCollectorWithDec builds a collector with an explicit
// byte→string decoder (see OutputCollector.decode field). LocalRuntime
// uses this on Windows to pass the OEM-codepage fallback decoder.
func NewOutputCollectorWithDec(maxBytes int, maxSpillBytes int64, decode func([]byte) string, logger *slog.Logger) *OutputCollector {
	return &OutputCollector{
		maxBytes:      maxBytes,
		maxSpillBytes: maxSpillBytes,
		decode:        decode,
		logger:        logger,
	}
}

// Write implements io.Writer. Always returns (len(p), nil) so a write
// failure to spill never aborts the parent command; we log and drop
// the surplus bytes.
func (c *OutputCollector) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := int64(len(p))
	if n == 0 {
		return 0, nil
	}

	preTotal := c.totalIn
	preTail := append([]byte(nil), c.tail...) // copy: appendTail may share backing array
	newTotal := preTotal + n

	// Update tail to last maxBytes of (preTail ++ p).
	c.tail = appendTail(c.tail, p, c.maxBytes, preTotal, newTotal)
	// Observation window: append, then drop the head past obsCap.
	obsCap := c.obsCap
	if obsCap <= 0 {
		obsCap = DefaultObserveBytes
	}
	c.obs = append(c.obs, p...)
	// Compact lazily (window between obsCap and 2*obsCap) so a chatty
	// stream does not copy the whole window on every write.
	if len(c.obs) > 2*obsCap {
		over := len(c.obs) - obsCap
		c.obs = append([]byte(nil), c.obs[over:]...)
		c.obsStart += int64(over)
	}
	c.totalIn = newTotal

	// Just-crossed overflow: open spill, dump preTail + leading chunk
	// of p up to byte maxBytes, then continue appending future bytes.
	if c.spill == nil && newTotal > int64(c.maxBytes) {
		f, path, err := openSpill()
		if err != nil {
			if c.logger != nil {
				c.logger.Warn("shell: spill open failed; overflow dropped", "error", err)
			}
			return int(n), nil
		}
		c.spill = f
		c.spillPath = path
		// First write: preTail (the bytes we kept before this Write).
		w, _ := f.Write(preTail)
		c.spillN += int64(w)
		// Plus enough of p to reach the first maxBytes total bytes
		// (= the original tail's content, which is now in the spill).
		needFromP := int64(c.maxBytes) - preTotal
		if needFromP > 0 {
			if needFromP > n {
				needFromP = n
			}
			w, _ := f.Write(p[:needFromP])
			c.spillN += int64(w)
		}
	}

	// Append the rest of p (past what we already wrote on the
	// just-crossed branch).
	if c.spill != nil {
		fromP := int64(0)
		if preTotal < int64(c.maxBytes) {
			fromP = int64(c.maxBytes) - preTotal
			if fromP < 0 {
				fromP = 0
			}
			if fromP > n {
				fromP = n
			}
		}
		if fromP < n {
			chunk := p[fromP:]
			allowed := c.maxSpillBytes - c.spillN
			if allowed > 0 {
				if int64(len(chunk)) > allowed {
					chunk = chunk[:allowed]
				}
				w, _ := c.spill.Write(chunk)
				c.spillN += int64(w)
			}
		}
	}
	return int(n), nil
}

// Finalize closes the spill file (if any) and returns the bounded
// snapshot. After Finalize the collector is dead; further Writes
// remain safe but accumulate into the now-closed file handle (best
// effort, typically a no-op).
func (c *OutputCollector) Finalize() CollectedOutput {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.spill != nil {
		_ = c.spill.Close()
		c.spill = nil
	}
	truncated := c.totalIn > int64(c.maxBytes)
	text := string(c.tail)
	if c.decode != nil {
		text = c.decode(c.tail)
	}
	return CollectedOutput{
		Text:      text,
		Truncated: truncated,
		SpillPath: c.spillPath,
	}
}

// appendTail returns the last maxBytes of (old ++ p). Old may be nil
// or shorter than maxBytes (during the pre-overflow phase). The
// returned slice is fresh (always make([]byte, ...)) so callers may
// safely mutate the receiver afterward.
func appendTail(old, p []byte, maxBytes int, oldTotal, newTotal int64) []byte {
	if maxBytes <= 0 {
		return nil
	}
	if newTotal <= int64(maxBytes) {
		// Pre-overflow: keep everything.
		out := make([]byte, int64(len(old))+int64(len(p)))
		copy(out, old)
		copy(out[len(old):], p)
		return out
	}
	// Post-overflow (or crossing): keep last maxBytes of newTotal.
	if oldTotal < int64(maxBytes) {
		// Crossing: combine old and p, take last maxBytes.
		keep := int64(maxBytes)
		start := (oldTotal + int64(len(p))) - keep
		if start < 0 {
			start = 0
		}
		if start >= oldTotal {
			pStart := start - oldTotal
			out := make([]byte, int64(len(p))-pStart)
			copy(out, p[pStart:])
			return out
		}
		out := make([]byte, int64(len(old))-start+int64(len(p)))
		copy(out, old[start:])
		copy(out[int64(len(old))-start:], p)
		return out
	}
	// Already overflowed: old is already maxBytes; ring-buffer-style.
	if int64(len(p)) >= int64(maxBytes) {
		out := make([]byte, maxBytes)
		copy(out, p[int64(len(p))-int64(maxBytes):])
		return out
	}
	out := make([]byte, maxBytes)
	copy(out, old[int64(len(p)):])
	copy(out[maxBytes-int(len(p)):], p)
	return out
}

// DrainTo is a convenience helper for callers that want to consume the
// tail bytes directly (e.g. tests). It returns the current tail after
// locking; concurrent Writes continue to accumulate.
func (c *OutputCollector) DrainTo() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]byte, len(c.tail))
	copy(out, c.tail)
	return out
}

var _ io.Writer = (*OutputCollector)(nil)
