package view

import (
	"fmt"
	"strings"
	"testing"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// scrollRoot is a Root whose scrollRef / jumpRef point at a hand-built
// tree shaped like Root.Render's (Render itself needs a live App to mount
// the composer): an 80-row padded scroll view over a jump bar, 100x30.
func scrollRoot(t *testing.T) *Root {
	t.Helper()
	r := NewRoot(client.NewStore(nil, t.TempDir()), Options{})
	r.showScrollbar = true
	r.followBottom()
	layout(r)
	return r
}

// layout rebuilds and lays out the tree like one App frame would.
func layout(r *Root) {
	root := tui.New(tui.WithDirection(tui.Column), tui.WithHeight(30), tui.WithWidth(100))
	sv := tui.New(
		tui.WithDirection(tui.Column),
		tui.WithScrollable(tui.ScrollVertical),
		tui.WithFlexGrow(1),
		tui.WithPaddingTRBL(0, 1, 0, 1),
		tui.WithScrollOffset(0, r.scrollY.Get()),
		tui.WithScrollbarHidden(!r.showScrollbar),
	)
	for i := 0; i < 80; i++ {
		sv.AddChild(tui.New(tui.WithText(fmt.Sprintf("line %02d", i)), tui.WithFlexShrink(0)))
	}
	r.scrollRef.Set(sv)
	root.AddChild(sv)
	if r.showJump() {
		bar := tui.New(tui.WithText(" Jump to bottom (ctrl+end) ↓ "), tui.WithFlexShrink(0))
		r.jumpRef.Set(bar)
		root.AddChild(bar)
	}
	root.AddChild(tui.New(tui.WithText("composer"), tui.WithHeight(3), tui.WithFlexShrink(0)))
	root.Render(tui.NewBuffer(100, 30), 100, 30) // layout + scroll content size + clamp
}

func press(x, y int) tui.MouseEvent {
	return tui.MouseEvent{Button: tui.MouseLeft, Action: tui.MousePress, X: x, Y: y}
}

// thumb returns the scrollbar column and the thumb's first/last row,
// using the same geometry go-tui draws with.
func thumb(t *testing.T, r *Root) (x, top, bottom int) {
	t.Helper()
	el := r.scrollRef.El()
	vp := el.ContentRect()
	_, contentH := el.ContentSize()
	_, maxY := el.MaxScroll()
	if maxY <= 0 {
		t.Fatalf("transcript does not overflow (content %d, viewport %d)", contentH, vp.Height)
	}
	h := max(1, vp.Height*vp.Height/contentH)
	_, y := el.ScrollOffset()
	y = min(max(y, 0), maxY)
	top = vp.Y + y*(vp.Height-h)/maxY
	return vp.Right() - 1, top, top + h - 1
}

func TestScrollbarDragAndJumpBar(t *testing.T) {
	r := scrollRoot(t)
	if r.showJump() {
		t.Fatal("jump bar visible while following the bottom")
	}
	x, top, _ := thumb(t, r)

	// Drag the thumb from the bottom to the top of the track.
	if !r.HandleMouse(press(x, top)) || !r.dragActive {
		t.Fatal("press on thumb did not start a drag")
	}
	for y := top - 1; y >= 0; y-- {
		r.HandleMouse(tui.MouseEvent{Button: tui.MouseLeft, Action: tui.MouseDrag, X: x + 5, Y: y})
	}
	r.HandleMouse(tui.MouseEvent{Button: tui.MouseLeft, Action: tui.MouseRelease, X: x, Y: 0})
	if r.dragActive || r.scrollY.Get() != 0 || r.sticky.Get() {
		t.Fatalf("after drag up: drag=%v y=%d sticky=%v", r.dragActive, r.scrollY.Get(), r.sticky.Get())
	}

	// Off the bottom: the jump bar sits on screen above the composer.
	layout(r)
	if !r.showJump() || r.jumpRef.El() == nil {
		t.Fatal("jump bar not rendered")
	}
	if b := r.jumpRef.El().Rect(); b.Y <= 0 || b.Y >= 30 || b.Width == 0 {
		t.Fatalf("jump bar rect %+v", b)
	}
	if _, y := r.scrollRef.El().ScrollOffset(); y != 0 {
		t.Fatalf("scroll element offset %d, want 0", y)
	}

	// Clicking the bar jumps to the end and re-arms stickiness.
	b := r.jumpRef.El().Rect()
	if !r.HandleMouse(press(b.X+2, b.Y)) || !r.sticky.Get() {
		t.Fatal("clicking the jump bar did not jump to the bottom")
	}
	layout(r)

	// A track click below the thumb pages there; ctrl+end returns.
	r.scrollBy(-1000)
	layout(r)
	x, _, _ = thumb(t, r)
	vp := r.scrollRef.El().ContentRect()
	r.HandleMouse(press(x, vp.Y+vp.Height/2))
	if y := r.scrollY.Get(); y <= 0 || r.sticky.Get() {
		t.Fatalf("track click: y=%d sticky=%v", y, r.sticky.Get())
	}
	r.HandleKey(tui.KeyEvent{Key: tui.KeyEnd, Mod: tui.ModCtrl})
	if !r.sticky.Get() || r.showJump() {
		t.Fatal("ctrl+end did not jump to the bottom")
	}
	r.HandleKey(tui.KeyEvent{Key: tui.KeyHome, Mod: tui.ModCtrl})
	if r.scrollY.Get() != 0 || !r.showJump() {
		t.Fatal("ctrl+home did not go to the top")
	}
}

func TestDragToBottomRearmsSticky(t *testing.T) {
	r := scrollRoot(t)
	r.scrollBy(-1000)
	layout(r)
	x, top, _ := thumb(t, r)
	r.HandleMouse(press(x, top))
	for y := top + 1; y < 40; y++ {
		r.HandleMouse(tui.MouseEvent{Button: tui.MouseLeft, Action: tui.MouseDrag, X: x, Y: y})
	}
	r.HandleMouse(tui.MouseEvent{Button: tui.MouseLeft, Action: tui.MouseRelease, X: x, Y: 39})
	if !r.sticky.Get() {
		t.Fatalf("dragging to the bottom should follow again (y=%d)", r.scrollY.Get())
	}
}

func TestScrollbarHiddenByDefault(t *testing.T) {
	r := NewRoot(client.NewStore(nil, t.TempDir()), Options{})
	if r.showScrollbar {
		t.Fatal("scrollbar should start hidden")
	}
	r.showScrollbar = true
	r.followBottom()
	layout(r)
	x, top, _ := thumb(t, r)

	// ctrl+s hides it: the right column no longer grabs presses.
	r.HandleKey(tui.KeyEvent{Key: tui.KeyRune, Rune: 's', Mod: tui.ModCtrl})
	layout(r)
	if r.showScrollbar || r.HandleMouse(press(x, top)) || r.dragActive {
		t.Fatal("hidden scrollbar still handles presses")
	}
	// ctrl+s shows it again.
	r.HandleKey(tui.KeyEvent{Key: tui.KeyRune, Rune: 's', Mod: tui.ModCtrl})
	layout(r)
	x, top, _ = thumb(t, r)
	if !r.HandleMouse(press(x, top)) || !r.dragActive {
		t.Fatal("shown scrollbar does not start a drag")
	}
}

// Scrolled to the end, the last row of a multi-turn transcript with
// wrapping replies is on screen. go-tui's HeightForWidth used to drop child
// margins (UserRow's mb-1), so the content height came up one row short per
// user prompt and the tail of the last reply sat below the scroll range.
func TestTranscriptBottomReachable(t *testing.T) {
	const w, h = 100, 12
	reply := "para 这是一段很长的中文文本，用来测试换行时高度计算是否正确，包含 mixed English words and 一些标点符号。再来一些内容让它折行。\n\n"
	var items []*client.Item
	for i := range 4 {
		items = append(items,
			&client.Item{Key: fmt.Sprint("u", i), Kind: client.ItemUser, Text: "hello"},
			&client.Item{Key: fmt.Sprint("a", i), Kind: client.ItemAssistant, Text: reply + fmt.Sprintf("END-%d", i)})
	}
	root := tui.New(tui.WithDirection(tui.Column), tui.WithWidth(w), tui.WithHeight(h))
	sv := tui.New(
		tui.WithDirection(tui.Column),
		tui.WithScrollable(tui.ScrollVertical),
		tui.WithFlexGrow(1),
		tui.WithPaddingTRBL(0, 1, 0, 1),
		tui.WithScrollOffset(0, 1<<31-1),
		tui.WithScrollbarHidden(true),
	)
	cw := inner(w, 3)
	sv.AddChild(Welcome("cwd", "s", cw).Root, Transcript(items, cw, false, &renderCtx{md: newMDCache()}).Root)
	root.AddChild(sv, tui.New(tui.WithText("composer"), tui.WithFlexShrink(0)))
	buf := tui.NewBuffer(w, h)
	root.Render(buf, w, h)

	lines := strings.Split(ansiRE.ReplaceAllString(buf.String(), ""), "\n")
	// Rows above the composer: "END-3", then the reply's pb-1 blank row.
	if got := strings.TrimSpace(lines[h-3]); got != "END-3" {
		t.Fatalf("row above the trailing blank = %q, want END-3; screen:\n%s", got, strings.Join(lines, "\n"))
	}
	if got := strings.TrimSpace(lines[h-2]); got != "" {
		t.Fatalf("reply's trailing blank row = %q; screen:\n%s", got, strings.Join(lines, "\n"))
	}
}
