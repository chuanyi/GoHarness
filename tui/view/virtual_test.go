package view

import (
	"fmt"
	"slices"
	"testing"
	"time"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

const vtAssistant = `## Analysis of the module

The function ` + "`parseFrame`" + ` walks every byte of the input and **allocates** a new slice per record, which shows up in the profile as a hot path when the session grows beyond a few hundred turns of conversation.

- first point about the layout engine and how it recomputes everything
- second point, with *emphasis* and a [link](https://example.com)
- 第三点：中文内容也要正确折行，这一行足够长，可以在一百二十列的终端里折成两行以上来验证宽字符的处理

` + "```go" + `
func parseFrame(b []byte) (Frame, error) {
	var f Frame
	for i := 0; i < len(b); i++ {
		f.buf = append(f.buf, b[i])
	}
	return f, nil
}
` + "```" + `

Finally a closing paragraph explaining the tradeoffs: virtualizing the list keeps per-frame cost proportional to the viewport instead of the transcript.`

const vtToolOut = "total 48\ndrwxr-xr-x  5 user  staff   160 Oct 15 20:00 .\n-rw-r--r--  1 user  staff  1203 Oct 15 20:00 main.go\n-rw-r--r--  1 user  staff   887 Oct 15 20:00 parse.go\n-rw-r--r--  1 user  staff   412 Oct 15 20:00 parse_test.go"

// vtItems is a synthetic transcript: per turn a user prompt, a bash call
// with output and a markdown answer, plus the odd error / command row.
func vtItems(turns int) []*client.Item {
	var items []*client.Item
	for i := 0; i < turns; i++ {
		items = append(items,
			&client.Item{Key: fmt.Sprintf("u%d", i), Kind: client.ItemUser, Text: fmt.Sprintf("question %d: 请看一下 parser 为什么这么慢，并给出改进建议", i)},
			&client.Item{Key: fmt.Sprintf("t%d", i), Kind: client.ItemTool, Tool: &client.ToolCall{
				CallID: fmt.Sprintf("c%d", i), Name: "bash", Args: `{"command":"ls -la"}`, Status: client.ToolDone, Output: vtToolOut,
			}},
			&client.Item{Key: fmt.Sprintf("a%d", i), Kind: client.ItemAssistant, Text: vtAssistant},
		)
		if i%10 == 3 {
			items = append(items, &client.Item{Key: fmt.Sprintf("e%d", i), Kind: client.ItemError, Text: "request failed: 400 bad request"})
		}
		if i%10 == 7 {
			items = append(items, &client.Item{Key: fmt.Sprintf("x%d", i), Kind: client.ItemCommand, Text: "/model", Detail: "switched to deepseek-chat"})
		}
	}
	return items
}

const vtH = 40

// vtView renders frames shaped like Root.Render's scroll box (welcome +
// transcript in a padded scroll view over a 3-row composer), either with
// the full Transcript template or virtualized.
type vtView struct {
	virtual  bool
	w        int
	expanded bool
	md       *mdCache
	vl       *vlist
}

func newVTView(virtual bool, w int) *vtView {
	return &vtView{virtual: virtual, w: w, md: newMDCache(), vl: newVList()}
}

func (v *vtView) frame(items []*client.Item, scrollY int) (*tui.Buffer, *tui.Element) {
	cw := v.w - 2
	root := tui.New(tui.WithDirection(tui.Column), tui.WithHeight(vtH), tui.WithWidth(v.w))
	sv := tui.New(tui.WithDirection(tui.Column), tui.WithScrollable(tui.ScrollVertical), tui.WithFlexGrow(1),
		tui.WithPaddingTRBL(0, 1, 0, 1), tui.WithScrollOffset(0, scrollY), tui.WithScrollbarHidden(true))
	welcome := Welcome("E:/work", "s-123", cw).Root
	rc := &renderCtx{md: v.md}
	if v.virtual {
		sv.AddChild(v.vl.window(welcome, items, cw, v.expanded, rc, scrollY, vtH))
	} else {
		sv.AddChild(welcome, Transcript(items, cw, v.expanded, rc).Root)
	}
	root.AddChild(sv)
	root.AddChild(tui.New(tui.WithText("composer"), tui.WithHeight(3), tui.WithFlexShrink(0)))
	buf := tui.NewBuffer(v.w, vtH)
	root.Render(buf, v.w, vtH)
	v.md.sweep()
	v.vl.sweep()
	return buf, sv
}

// TestVirtualTranscriptMatchesFull: the virtualized transcript paints the
// same cells, with the same content height and clamped offset, as the
// full one at every scroll position.
func TestVirtualTranscriptMatchesFull(t *testing.T) {
	items := vtItems(60)
	for _, c := range []struct {
		w        int
		expanded bool
	}{{120, false}, {120, true}, {61, false}} {
		full, virt := newVTView(false, c.w), newVTView(true, c.w)
		full.expanded, virt.expanded = c.expanded, c.expanded
		_, sv := full.frame(items, 0)
		_, maxY := sv.MaxScroll()
		positions := []int{0, 1, 5, 13, 37, 100, maxY / 3, maxY / 2, maxY - 1, maxY, 1 << 30}
		for y := 0; y < maxY; y += 97 {
			positions = append(positions, y)
		}
		for _, y := range positions {
			fb, fsv := full.frame(items, y)
			vb, vsv := virt.frame(items, y)
			_, fy := fsv.ScrollOffset()
			_, vy := vsv.ScrollOffset()
			_, fh := fsv.ContentSize()
			_, vh := vsv.ContentSize()
			if fy != vy || fh != vh {
				t.Fatalf("w=%d expanded=%v scrollY=%d: offset/height full=%d/%d virtual=%d/%d", c.w, c.expanded, y, fy, fh, vy, vh)
			}
			for row := 0; row < vtH; row++ {
				for x := 0; x < c.w; x++ {
					if fb.Cell(x, row) != vb.Cell(x, row) {
						t.Fatalf("w=%d expanded=%v scrollY=%d: cell (%d,%d) differs\nfull:\n%s\nvirtual:\n%s",
							c.w, c.expanded, y, x, row, fb.StringTrimmed(), vb.StringTrimmed())
					}
				}
			}
		}
	}
}

// TestVirtualTranscriptRemeasuresChangedRows: a row whose content changes
// (streaming text, a tool finishing) is re-measured even while it is off
// screen, where only its cached height (a spacer) stands in for it.
func TestVirtualTranscriptRemeasuresChangedRows(t *testing.T) {
	items := vtItems(60)
	full, virt := newVTView(false, 120), newVTView(true, 120)
	virt.frame(items, 1<<30)
	virt.frame(items, 0)
	last := items[len(items)-1]
	last.Text += "\n\nanother paragraph\n\n- and\n- a\n- list"
	items[1].Tool.Output += "\nmore\noutput"
	for _, y := range []int{0, 1 << 30} { // each edit is off screen in one of these
		fb, fsv := full.frame(items, y)
		vb, vsv := virt.frame(items, y)
		_, fh := fsv.ContentSize()
		_, vh := vsv.ContentSize()
		if fh != vh || fb.String() != vb.String() {
			t.Fatalf("scrollY=%d after edits: height full=%d virtual=%d\nfull:\n%s\nvirtual:\n%s",
				y, fh, vh, fb.StringTrimmed(), vb.StringTrimmed())
		}
	}
}

// TestVirtualTranscriptFrameBudget guards the point of virtualizing: with
// a 1000-turn transcript a frame (idle, scrolling, streaming) stays far
// below the 33 ms frame budget. The full layout takes ~140 ms here.
func TestVirtualTranscriptFrameBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("timing")
	}
	items := vtItems(1000)
	v := newVTView(true, 120)
	_, sv := v.frame(items, 1<<30) // cold: measures every row once
	_, maxY := sv.MaxScroll()
	last := items[len(items)-1]
	var samples []time.Duration
	for i := 0; i < 30; i++ {
		y := 1 << 30
		switch i % 3 {
		case 1:
			y = maxY * i / 30
		case 2:
			last.Text += fmt.Sprintf(" token%d", i)
		}
		t0 := time.Now()
		v.frame(items, y)
		samples = append(samples, time.Since(t0))
	}
	slices.Sort(samples)
	if med := samples[len(samples)/2]; med > 15*time.Millisecond {
		t.Fatalf("median frame %v with 1000 turns, want < 15ms (virtualization regressed?)", med)
	}
}

func BenchmarkTranscriptFrame(b *testing.B) {
	for _, turns := range []int{50, 1000} {
		for _, virtual := range []bool{false, true} {
			name := fmt.Sprintf("turns=%d/full", turns)
			if virtual {
				name = fmt.Sprintf("turns=%d/virtual", turns)
			}
			b.Run(name, func(b *testing.B) {
				items := vtItems(turns)
				v := newVTView(virtual, 120)
				v.frame(items, 1<<30)
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					v.frame(items, 1<<30)
				}
			})
		}
	}
}
