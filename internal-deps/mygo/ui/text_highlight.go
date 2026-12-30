package ui

import (
	"sort"

	"github.com/egoist/mygo/internal/text"
)

type textHighlights struct {
	ranges [][2]int
	color  Color
	reveal bool
}

// HighlightText paints sorted, disjoint half-open rune ranges over the
// backgrounds of a Text or RichText, behind selection and glyphs. The
// ranges are borrowed for the frame. Reveal centers the first match's
// first visual line in its scrolling containers after layout.
func HighlightText(el Element, ranges [][2]int, color Color, reveal bool) {
	if len(ranges) == 0 {
		return
	}
	if e := el.node(); e != nil && e.kind == kindText {
		e.highlights = &textHighlights{ranges, color, reveal}
		if reveal {
			el.ScrollIntoView(ScrollIntoViewOptions{Block: ScrollCenter})
		}
	}
}

// Walk the visible glyphs once, even when every other character matches.
// Paint whole shaping clusters and merge touching backgrounds in visual
// order. Do not split style runs or change the layout's selection model.
func (h *textHighlights) paint(p *Painter, l *text.Layout, x, y float32) {
	if l == nil {
		return
	}
	for i := range l.Lines {
		line := &l.Lines[i]
		if line.End <= h.ranges[0][0] || line.Start >= h.ranges[len(h.ranges)-1][1] || !p.visible(Rect{x + line.X, y + line.Y, line.Width, line.Height}, 0) {
			continue
		}
		var box Rect
		for _, g := range line.Glyphs {
			if g.Advance <= 0 || g.Runes == 0 {
				continue
			}
			j := sort.Search(len(h.ranges), func(j int) bool { return h.ranges[j][1] > g.Cluster })
			if j == len(h.ranges) || h.ranges[j][0] >= g.Cluster+g.Runes {
				continue
			}
			left := x + g.X
			if box.W > 0 && left <= box.X+box.W+0.01 {
				box.W = max(box.W, left+g.Advance-box.X)
				continue
			}
			if box.W > 0 {
				p.Fill(box, h.color, 0)
			}
			box = Rect{left, y + line.Y, g.Advance, line.Height}
		}
		if box.W > 0 {
			p.Fill(box, h.color, 0)
		}
	}
}
