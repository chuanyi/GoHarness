package tui

import "sync/atomic"

// Layout memoization.
//
// The flex engine asks every child for IntrinsicSize / HeightForWidth
// several times per level, and both recurse through the whole subtree
// (re-wrapping text each time), so an uncached pass costs roughly
// nodes × depth × calls-per-level. Element content cannot change while a
// layout pass runs, so results are cached for the duration of one pass:
// each Calculate starts a new generation, and the cache is only consulted
// while some pass is active (callers outside layout always recompute and
// so never see a value from before a mutation).

var (
	layoutGen    atomic.Uint64
	layoutActive atomic.Int32
)

func beginLayoutPass() {
	layoutGen.Add(1)
	layoutActive.Add(1)
}

func endLayoutPass() { layoutActive.Add(-1) }

// layoutMemo caches one pass's IntrinsicSize and the last HeightForWidth.
type layoutMemo struct {
	isGen      uint64
	isW, isH   int
	hfwGen     uint64
	hfwW, hfwH int
}

// IntrinsicSize returns the natural content-based dimensions of this element.
// For text elements, returns the text width and height (1 line).
// For containers, returns the computed intrinsic size based on children.
func (e *Element) IntrinsicSize() (width, height int) {
	if layoutActive.Load() == 0 {
		return e.intrinsicSize()
	}
	gen := layoutGen.Load()
	if e.memo.isGen == gen {
		return e.memo.isW, e.memo.isH
	}
	w, h := e.intrinsicSize()
	e.memo.isGen, e.memo.isW, e.memo.isH = gen, w, h
	return w, h
}

// HeightForWidth returns the height this element needs given an assigned width.
// For text elements with wrapping enabled, computes the wrapped text height.
// For column containers with Auto height, recursively computes from children.
// Scrollable elements and elements with explicit heights are not affected.
func (e *Element) HeightForWidth(width int) int {
	if layoutActive.Load() == 0 {
		return e.heightForWidth(width)
	}
	gen := layoutGen.Load()
	if e.memo.hfwGen == gen && e.memo.hfwW == width {
		return e.memo.hfwH
	}
	h := e.heightForWidth(width)
	e.memo.hfwGen, e.memo.hfwW, e.memo.hfwH = gen, width, h
	return h
}
