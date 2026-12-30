package view

import (
	"fmt"
	"strings"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// dialogBody is a dialog's body laid out for the screen: its rendered
// tree in a fixed-height scroll box, so a long body (a plan, a big diff)
// scrolls inside the dialog while the choices below stay visible.
type dialogBody struct {
	content   *tui.Element
	contentH  int
	boxH      int // scroll box height, frame included
	scroll    int
	maxScroll int
	ref       *tui.Ref
}

func (d dialog) hasBody() bool { return d.Markdown != "" || len(d.Body) > 0 }

// frameRows is the body box's border height.
func (d dialog) frameRows() int {
	if d.Framed {
		return 2
	}
	return 0
}

// bodyWidth is the body column width inside a dialog of width cells:
// dialog border and padding, the body frame, one scrollbar column.
func bodyWidth(d dialog, width int) int {
	return inner(width, 5+d.frameRows())
}

// bodyContent renders the body (markdown through the row cache when md is
// set, so the parse survives frames).
func bodyContent(d dialog, width int, md *mdCache) *tui.Element {
	cw := bodyWidth(d, width)
	if d.Markdown != "" {
		col := tui.New(tui.WithDirection(tui.Column), tui.WithFlexShrink(0), tui.WithWidth(cw), tui.WithPaddingTRBL(0, 1, 0, 1))
		mw := inner(cw, 2)
		if md != nil {
			col.AddChild(md.element(&client.Item{Key: "dialog:" + d.Key, Kind: client.ItemAssistant, Text: d.Markdown}, mw))
		} else {
			col.AddChild(tui.NewMarkdown(tui.WithMarkdownSource(d.Markdown), tui.WithMarkdownWidth(mw), tui.WithMarkdownTheme(mdTheme())).Render(nil))
		}
		return col
	}
	col := tui.New(tui.WithDirection(tui.Column), tui.WithFlexShrink(0), tui.WithWidth(cw), tui.WithPaddingTRBL(0, 0, 0, 2))
	for _, ln := range d.Body {
		col.AddChild(lineElement(ln))
	}
	return col
}

// measure lays el out at width with unbounded height and returns its
// height (wrapping included).
func measure(el *tui.Element, width int) int {
	wrap := tui.New(tui.WithDirection(tui.Column), tui.WithWidth(width))
	wrap.AddChild(el)
	tui.Calculate(wrap, width, 1<<15)
	return el.Rect().Height
}

// sizeBody fits the box into avail rows (avail <= 0: unbounded) and
// clamps the scroll offset.
func sizeBody(b dialogBody, frame, avail, scroll int) dialogBody {
	b.boxH, b.maxScroll = b.contentH+frame, 0
	if avail > 0 && b.boxH > avail {
		b.boxH = max(avail, frame+3)
		b.maxScroll = max(0, b.contentH-(b.boxH-frame))
	}
	b.scroll = min(max(scroll, 0), b.maxScroll)
	return b
}

// attachBody adds the body's scroll box to parent and returns the
// "more lines" hint shown under it ("" when everything fits). A dialog
// that was not fitted to a screen gets an unbounded box.
func attachBody(parent *tui.Element, d dialog, width int) string {
	if !d.hasBody() {
		return ""
	}
	b := d.body
	if b.content == nil {
		b.content = bodyContent(d, width, nil)
		b.contentH = measure(b.content, width)
		b = sizeBody(b, d.frameRows(), 0, 0)
	}
	// go-tui reports a scrollable element's intrinsic height as 0 even
	// with an explicit height, so the parent dialog would claim too few
	// rows (and the transcript take the rest): the height lives on a plain
	// wrapper the scroll box fills.
	wrap := tui.New(tui.WithDirection(tui.Column), tui.WithFlexShrink(0), tui.WithHeight(b.boxH))
	opts := []tui.Option{
		tui.WithDirection(tui.Column),
		tui.WithFlexGrow(1),
		tui.WithScrollable(tui.ScrollVertical),
		tui.WithScrollOffset(0, b.scroll),
		tui.WithScrollbarHidden(b.maxScroll == 0),
	}
	if d.Framed {
		opts = append(opts, tui.WithBorder(tui.BorderRounded), tui.WithBorderStyle(styleDim()))
	}
	box := tui.New(opts...)
	box.AddChild(b.content)
	if b.ref != nil {
		b.ref.Set(box)
	}
	wrap.AddChild(box)
	parent.AddChild(wrap)
	return moreHint(b)
}

func moreHint(b dialogBody) string {
	if b.maxScroll == 0 {
		return ""
	}
	var parts []string
	if b.scroll > 0 {
		parts = append(parts, fmt.Sprintf("↑ %d more lines", b.scroll))
	}
	if below := b.maxScroll - b.scroll; below > 0 {
		parts = append(parts, fmt.Sprintf("↓ %d more lines", below))
	}
	return strings.Join(append(parts, "pgup/pgdn to scroll"), " · ")
}

// dialogOnScreen is the pending dialog fitted to the screen (ok=false:
// none, and the body scroll state is dropped).
func (r *Root) dialogOnScreen() (dialog, bool) {
	d, ok := r.currentDialog()
	if !ok {
		r.dlg = dialogScroll{}
		return d, false
	}
	return r.fitDialog(d), true
}

// fitDialog sizes the dialog body so the whole dialog, with the status
// rows around it, fits the terminal: the transcript gives up its space
// first, then the body scrolls.
func (r *Root) fitDialog(d dialog) dialog {
	if d.Key != r.dlg.key {
		r.dlg = dialogScroll{key: d.Key}
	}
	r.dlg.max = 0
	if !d.hasBody() {
		return d
	}
	w := r.width()
	b := dialogBody{content: bodyContent(d, w, r.md), ref: r.dlgRef}
	b.contentH = measure(b.content, w)
	avail := r.height() - r.chromeRows()
	frame := d.frameRows()

	// The rest of the dialog, measured around a 1-row placeholder body;
	// the "more lines" hint costs a row once the body overflows.
	probe := d
	probe.body = dialogBody{content: tui.New(), boxH: 1}
	fixed := measure(Dialog(probe, w).Root, w) - 1
	if b.contentH+frame > avail-fixed {
		probe.body.maxScroll = 1
		fixed = measure(Dialog(probe, w).Root, w) - 1
	}
	d.body = sizeBody(b, frame, avail-fixed, r.dlg.scroll)
	r.dlg.scroll, r.dlg.max = d.body.scroll, d.body.maxScroll
	r.dlg.page = max(1, d.body.boxH-frame-1)
	return d
}

// dialogScroll is the scroll state of the dialog body on screen.
type dialogScroll struct {
	key    string
	scroll int
	max    int // from the last fit; 0 = body fits
	page   int
}

// chromeRows counts the rows below the transcript other than the dialog.
func (r *Root) chromeRows() int {
	n := 1 // status line
	if r.running() {
		n++
	}
	n += len(r.todoLinesForPanel()) + len(r.queued())
	if r.goalLine() != "" {
		n++
	}
	if r.showJump() {
		n++
	}
	return n
}

func (r *Root) height() int {
	if r.app == nil {
		return 30
	}
	_, h := r.app.Size()
	return h
}

// dialogScrollKey scrolls an overflowing dialog body (the choices keep
// ↑/↓ and the number keys).
func (r *Root) dialogScrollKey(ke tui.KeyEvent) bool {
	if r.dlg.max == 0 || r.ask.typing {
		return false
	}
	switch {
	case ke.Key == tui.KeyPageUp:
		r.scrollDialog(-r.dlg.page)
	case ke.Key == tui.KeyPageDown:
		r.scrollDialog(r.dlg.page)
	case isCtrl(ke, 'u'):
		r.scrollDialog(-max(1, r.dlg.page/2))
	case isCtrl(ke, 'd'):
		r.scrollDialog(max(1, r.dlg.page/2))
	case ke.Key == tui.KeyHome:
		r.scrollDialog(-r.dlg.max)
	case ke.Key == tui.KeyEnd:
		r.scrollDialog(r.dlg.max)
	default:
		return false
	}
	return true
}

func (r *Root) scrollDialog(delta int) {
	r.dlg.scroll = min(max(r.dlg.scroll+delta, 0), r.dlg.max)
}

// dialogWheel scrolls the dialog body under the mouse.
func (r *Root) dialogWheel(me tui.MouseEvent) bool {
	if r.dlg.max == 0 || (me.Button != tui.MouseWheelUp && me.Button != tui.MouseWheelDown) {
		return false
	}
	el := r.dlgRef.El()
	if el == nil {
		return false
	}
	b := el.Rect()
	if me.X < b.X || me.X >= b.X+b.Width || me.Y < b.Y || me.Y >= b.Y+b.Height {
		return false
	}
	if me.Button == tui.MouseWheelUp {
		r.scrollDialog(-3)
	} else {
		r.scrollDialog(3)
	}
	return true
}
