package view

import (
	"sort"
	"unsafe"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// vlist virtualizes the transcript: only rows near the viewport get
// element trees; the rest are stood in for by two fixed-height spacers, so
// the scroll box keeps the full content height (scroll offsets, the
// scrollbar and follow-bottom work unchanged) while a frame's layout cost
// tracks the viewport instead of the whole conversation.
//
// Row heights are measured once per row signature (content identity,
// width, expanded) by laying the row out alone at the transcript width,
// exactly as the full column would.
type vlist struct {
	rows map[string]vRow
	seen map[string]bool
}

type vRow struct {
	sig vSig
	h   int // border box + vertical margins
}

// strID identifies a string by its backing array: Go strings are
// immutable, so the same pointer and length means the same content.
type strID struct {
	p *byte
	n int
}

func sid(s string) strID { return strID{unsafe.StringData(s), len(s)} }

type vSig struct {
	kind              client.ItemKind
	text, detail      strID
	streaming, failed bool
	expanded          bool
	width             int
	toolName          string
	toolStatus        client.ToolStatus
	toolArgs, toolOut strID
	toolValue         *byte
	toolValueLen      int
}

func newVList() *vlist {
	return &vlist{rows: map[string]vRow{}, seen: map[string]bool{}}
}

// volatile rows render state outside the item (a subagent's child
// conversation) and are re-measured every frame.
func volatileItem(it *client.Item) bool {
	return it.Kind == client.ItemTool && it.Tool != nil && it.Tool.Name == "subagent"
}

func itemSig(it *client.Item, width int, expanded bool) vSig {
	s := vSig{
		kind: it.Kind, text: sid(it.Text), detail: sid(it.Detail),
		streaming: it.Streaming, failed: it.Failed, expanded: expanded, width: width,
	}
	if t := it.Tool; t != nil {
		s.toolName, s.toolStatus = t.Name, t.Status
		s.toolArgs, s.toolOut = sid(t.Args), sid(t.Output)
		if len(t.Value) > 0 {
			s.toolValue, s.toolValueLen = &t.Value[0], len(t.Value)
		}
	}
	return s
}

// measureRow is measure plus the row's vertical margins: the space it
// takes in the transcript column.
func measureRow(el *tui.Element, width int) int {
	return measure(el, width) + el.LayoutStyle().Margin.Vertical()
}

// window builds the virtualized scroll content: head (the welcome banner,
// always built), then the rows. scrollY is the scroll box's requested
// offset (may exceed the max: follow-bottom) and viewH the viewport
// height. Rows within one viewport above / below the visible
// range are built too, so small viewport or offset errors never show gaps.
func (v *vlist) window(head *tui.Element, items []*client.Item, width int, expanded bool, rc *renderCtx, scrollY, viewH int) *tui.Element {
	before := measureRow(head, width)
	vis := visibleItems(items)
	offs := make([]int, len(vis)+1)
	built := map[int]*tui.Element{}
	for i, it := range vis {
		if it.Kind == client.ItemAssistant {
			rc.md.seen[it.Key] = true // keep offscreen markdown renderers cached
		}
		sig := itemSig(it, width, expanded)
		row, ok := v.rows[it.Key]
		if !ok || row.sig != sig || volatileItem(it) {
			el := ItemView(it, width, expanded, rc).Root
			row = vRow{sig: sig, h: measureRow(el, width)}
			v.rows[it.Key] = row
			built[i] = el
		}
		v.seen[it.Key] = true
		offs[i+1] = offs[i] + row.h
	}
	total := offs[len(vis)]

	viewH = max(viewH, 1)
	y := min(max(scrollY, 0), max(0, before+total-viewH)) - before
	lo, hi := y-viewH, y+2*viewH
	first := sort.Search(len(vis), func(i int) bool { return offs[i+1] > lo })
	last := sort.Search(len(vis), func(i int) bool { return offs[i] >= hi }) // exclusive

	col := tui.New(tui.WithDirection(tui.Column), tui.WithFlexShrink(0))
	col.AddChild(head)
	col.AddChild(tui.New(tui.WithHeight(offs[first]), tui.WithFlexShrink(0)))
	for i := first; i < last; i++ {
		el := built[i]
		if el == nil {
			el = ItemView(vis[i], width, expanded, rc).Root
		}
		col.AddChild(el)
	}
	col.AddChild(tui.New(tui.WithHeight(total-offs[last]), tui.WithFlexShrink(0)))
	return col
}

// sweep forgets heights of rows that left the transcript.
func (v *vlist) sweep() {
	for k := range v.rows {
		if !v.seen[k] {
			delete(v.rows, k)
		}
	}
	v.seen = map[string]bool{}
}

// transcript is the content of Root's scroll box: the welcome banner and
// the virtualized transcript rows. The terminal height stands in for
// the viewport: it is never smaller than the scroll box, and window's
// one-viewport overscan then always covers what is on screen. Without an
// App (tests printing the view) every row is built.
func (r *Root) transcript() *tui.Element {
	cw := r.contentWidth()
	head := Welcome(r.cwdLabel(), r.sessionLabel(), cw).Root
	viewH := 1 << 20
	if r.app != nil {
		_, viewH = r.app.Size()
	}
	return r.vl.window(head, r.items(), cw, r.expanded, r.renderCtx(), r.scrollY.Get(), viewH)
}

// VirtualTranscript mounts Root's scroll box content as a component (a
// GSX method templ can only embed component calls and literal elements).
func VirtualTranscript(r *Root) tui.Component { return virtualTranscript{r} }

type virtualTranscript struct{ r *Root }

func (v virtualTranscript) Render(*tui.App) *tui.Element { return v.r.transcript() }
