package main

import (
	"math"
	"sync"
)

// ── Scroll constants mirroring Claude Code's drainAdaptive / drainProportional ──

const (
	// Adaptive (xterm.js-style) thresholds
	scrollInstantThreshold = 5   // |pending| ≤ this → apply instantly
	scrollHighPending      = 12  // |pending| > this → high-speed mode
	scrollStepMed          = 2   // step in medium-speed mode
	scrollStepHigh         = 3   // step in high-speed mode
	scrollMaxPending       = 30  // clamp accumulator

	// Proportional (native terminal) parameters
	scrollMinPerFrameNative = 4 // minimum step per drain tick

	// Virtual scroll quantum (matches Claude Code's SCROLL_QUANTUM)
	ScrollQuantum = 40
	OverscanRows  = 80
)

// ── ScrollController ─────────────────────────────────────────────────────────

// ScrollController accumulates wheel/key deltas and drains them
// proportionally each frame, producing the smooth scroll feel of Claude Code.
type ScrollController struct {
	mu           sync.Mutex
	pendingDelta int
	xtermMode    bool // true → use adaptive (xterm.js) curve; false → proportional
}

// NewScrollController creates a ScrollController.
// xtermMode mirrors isXtermJs detection in Claude Code.
func NewScrollController(xtermMode bool) *ScrollController {
	return &ScrollController{xtermMode: xtermMode}
}

// AddDelta accumulates a raw scroll delta (positive = down, negative = up).
func (sc *ScrollController) AddDelta(dy int) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.pendingDelta += dy
	// Clamp to max pending
	if sc.pendingDelta > scrollMaxPending {
		sc.pendingDelta = scrollMaxPending
	} else if sc.pendingDelta < -scrollMaxPending {
		sc.pendingDelta = -scrollMaxPending
	}
}

// HasPending reports whether there is unprocessed scroll delta.
func (sc *ScrollController) HasPending() bool {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.pendingDelta != 0
}

// Drain consumes one frame's worth of pending delta and returns the step
// to actually apply to the scroll offset. viewportH is used for the
// proportional curve's maximum step.
func (sc *ScrollController) Drain(viewportH int) int {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	if sc.pendingDelta == 0 {
		return 0
	}

	var step int
	if sc.xtermMode {
		step = sc.drainAdaptive()
	} else {
		step = sc.drainProportional(viewportH)
	}

	return step
}

// drainAdaptive applies Claude Code's adaptive curve for xterm.js.
// Small queues apply instantly; large queues step at scrollStepHigh per frame.
// Must be called with mu held.
func (sc *ScrollController) drainAdaptive() int {
	abs := sc.pendingDelta
	if abs < 0 {
		abs = -abs
	}

	var step int
	if abs <= scrollInstantThreshold {
		step = sc.pendingDelta // apply all at once
	} else if abs > scrollHighPending {
		step = scrollStepHigh
	} else {
		step = scrollStepMed
	}

	// Match sign
	if sc.pendingDelta < 0 && step > 0 {
		step = -step
	}

	sc.pendingDelta -= step
	return step
}

// drainProportional applies Claude Code's native-terminal proportional curve.
// step = max(4, floor(|pending| * 3/4)), capped at viewportH-1.
// Must be called with mu held.
func (sc *ScrollController) drainProportional(viewportH int) int {
	abs := sc.pendingDelta
	if abs < 0 {
		abs = -abs
	}

	step := int(math.Floor(float64(abs) * 3.0 / 4.0))
	if step < scrollMinPerFrameNative {
		step = scrollMinPerFrameNative
	}
	if step > abs {
		step = abs
	}
	maxStep := viewportH - 1
	if maxStep < 1 {
		maxStep = 1
	}
	if step > maxStep {
		step = maxStep
	}

	if sc.pendingDelta < 0 {
		step = -step
	}
	sc.pendingDelta -= step
	return step
}

// ── HeightCache ───────────────────────────────────────────────────────────────

// HeightCache stores per-message row heights and their cumulative offsets,
// enabling O(log n) binary search for virtual scroll window computation.
type HeightCache struct {
	heights []int // heights[i] = row count for message i
	offsets []int // offsets[i] = sum of heights[0..i-1] (prefix sum)
	total   int
}

// NewHeightCache creates an empty HeightCache.
func NewHeightCache() *HeightCache {
	return &HeightCache{}
}

// Update replaces the cached heights for all messages.
// Call this whenever the message list or terminal width changes.
func (hc *HeightCache) Update(msgs []ChatMessage, viewportWidth int) {
	hc.heights = make([]int, len(msgs))
	hc.offsets = make([]int, len(msgs)+1)
	for i, m := range msgs {
		h := m.LineCount(viewportWidth)
		if h < 1 {
			h = 1
		}
		hc.heights[i] = h
		hc.offsets[i+1] = hc.offsets[i] + h
	}
	if len(msgs) > 0 {
		hc.total = hc.offsets[len(msgs)]
	} else {
		hc.total = 0
	}
}

// TotalHeight returns the total row count for all messages.
func (hc *HeightCache) TotalHeight() int {
	return hc.total
}

// FindRange returns the [start, end) indices of messages whose rows overlap
// the viewport window [scrollTop, scrollTop+viewportH). Overscan is applied.
func (hc *HeightCache) FindRange(scrollTop, viewportH int) (start, end int) {
	n := len(hc.heights)
	if n == 0 {
		return 0, 0
	}

	overscanTop := scrollTop - OverscanRows
	overscanBot := scrollTop + viewportH + OverscanRows

	// Binary search for first message whose bottom > overscanTop
	start = hc.lowerBound(overscanTop)
	// Binary search for first message whose top >= overscanBot
	end = hc.upperBound(overscanBot)

	if start < 0 {
		start = 0
	}
	if end > n {
		end = n
	}
	if start > end {
		start = end
	}
	return start, end
}

// TopOffset returns the cumulative row offset before message index i.
func (hc *HeightCache) TopOffset(i int) int {
	if i <= 0 || len(hc.offsets) == 0 {
		return 0
	}
	if i >= len(hc.offsets) {
		return hc.total
	}
	return hc.offsets[i]
}

// BotOffset returns how many rows exist after message index end.
func (hc *HeightCache) BotOffset(end int) int {
	if end >= len(hc.heights) {
		return 0
	}
	return hc.total - hc.offsets[end]
}

// lowerBound returns the first index i where offsets[i+1] > target (i.e., message i's bottom > target).
func (hc *HeightCache) lowerBound(target int) int {
	lo, hi := 0, len(hc.heights)
	for lo < hi {
		mid := (lo + hi) / 2
		if hc.offsets[mid+1] <= target {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// upperBound returns the first index i where offsets[i] >= target (i.e., message i's top >= target).
func (hc *HeightCache) upperBound(target int) int {
	lo, hi := 0, len(hc.heights)
	for lo < hi {
		mid := (lo + hi) / 2
		if hc.offsets[mid] < target {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// UpdateOne recalculates the height for a single message and rebuilds the
// prefix-sum from that index onwards. O(1) when idx is the last message
// (the common case during streaming), O(N-idx) in the general case.
// No-op if the height is unchanged.
func (hc *HeightCache) UpdateOne(idx int, msg ChatMessage, viewportWidth int) {
	if idx < 0 || idx >= len(hc.heights) {
		return
	}
	h := msg.LineCount(viewportWidth)
	if h < 1 {
		h = 1
	}
	if hc.heights[idx] == h {
		return
	}
	hc.heights[idx] = h
	for i := idx; i < len(hc.heights); i++ {
		hc.offsets[i+1] = hc.offsets[i] + hc.heights[i]
	}
	hc.total = hc.offsets[len(hc.heights)]
}
