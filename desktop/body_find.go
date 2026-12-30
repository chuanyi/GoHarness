package main

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"go-harness/tui/client"
)

var findUpIcon = lineIcon("M6 15l6-6 6 6")
var findDownIcon = lineIcon("M6 9l6 6 6-6")

// The reader stays mounted in desktop.thread logically, even while the
// transient search list is on screen. Only the reader is ever persisted.
type bodyFind struct {
	list            ui.ListState
	focus, started  bool
	query, indexed  string
	needle          string
	pending, reveal bool
	projection      *transcriptRow
	failed          bool
	revision        uint64
	history         int
	cache           map[string]bodyMatch
	hits            []int
	current, step   int
	active          string
}

type bodyMatch struct {
	text, needle string
	streaming    bool
	parts        []markdown.TextPart
	first        [2]int
	ranges       map[[2]int][][2]int
}

func (a *desktop) openBodyFind() {
	conv := a.conversation()
	if conv == nil || conv.Header.ID == "" || a.child != nil || a.modalOpen() || a.shellInputFocused || a.shellFocus || a.composerComposing || a.restoreAnchor != "" {
		return
	}
	if a.searchOpen {
		a.closeSearch()
	}
	a.pendingComposer = nil
	if a.find == nil {
		a.find = &bodyFind{}
	}
	a.find.focus = true
}

func (a *desktop) closeBodyFind(restoreFocus bool) {
	if a.find == nil {
		return
	}
	a.find = nil
	if !a.thread.AtEnd() {
		a.thread.HoldPlace()
	}
	if restoreFocus {
		a.pendingComposer = &composerRequest{id: a.focusID, fromSearch: true}
	}
}

// Pages contain no query results. Reuse a valid page if the term changed
// in flight, but never deliver it to a closed or replacement search.
func (f *bodyFind) acceptPage(current *bodyFind, before int64, page historyPage, err error) bool {
	if current != f || f.indexed == "" {
		return false
	}
	stalled := page.HasMore && len(page.Records) == 0
	if len(page.Records) > 0 {
		seq := page.Records[0].Event.Seq
		stalled = seq >= before || (seq <= 0 && page.HasMore)
	}
	f.failed = err != nil || stalled
	return !f.failed
}

// Rebuild the ordered row indexes only on projection changes. Unchanged
// messages keep their rune ranges across prepends and streaming revisions.
func (f *bodyFind) update(rows []transcriptRow, rev uint64, history int) {
	q := strings.TrimSpace(f.query)
	changed := q != f.indexed
	if changed {
		f.indexed = q
		f.needle = foldBodyText(q)
		f.hits = nil
		f.active = ""
		f.failed = false
		f.current, f.step = 0, 0
	}
	if q == "" {
		f.cache = nil
		return
	}
	var first *transcriptRow
	if len(rows) > 0 {
		first = &rows[0]
	}
	if !changed && f.cache != nil && f.revision == rev && f.history == history && first == f.projection {
		return
	}
	f.revision, f.history, f.projection = rev, history, first
	if f.cache == nil {
		f.cache = make(map[string]bodyMatch)
	}
	f.hits = f.hits[:0]
	f.current = 0
	for i, r := range rows {
		it := r.item
		if it == nil || it.Compaction || (it.Kind != client.ItemUser && it.Kind != client.ItemAssistant) {
			continue
		}
		m, ok := f.cache[it.Key]
		fresh := !ok || m.text != it.Text || m.streaming != it.Streaming
		if fresh {
			m = bodyMatch{text: it.Text, streaming: it.Streaming}
			if it.Kind == client.ItemAssistant {
				m.parts = markdown.VisibleText(it.Text, it.Streaming)
			} else {
				m.parts = []markdown.TextPart{{Line: -1, Text: it.Text}}
			}
			for j := range m.parts {
				m.parts[j].Text = foldBodyText(m.parts[j].Text)
			}
		}
		if fresh || m.needle != f.needle {
			m.needle = f.needle
			m.ranges = nil
			for _, part := range m.parts {
				if ranges := bodyRanges(part.Text, f.needle); len(ranges) > 0 {
					if m.ranges == nil {
						m.ranges = make(map[[2]int][][2]int)
						m.first = [2]int{part.Block, part.Line}
					}
					m.ranges[[2]int{part.Block, part.Line}] = ranges
				}
			}
			f.cache[it.Key] = m
		}
		if len(m.ranges) > 0 {
			if r.key() == f.active {
				f.current = len(f.hits)
			}
			f.hits = append(f.hits, i)
		}
	}
	if len(f.hits) == 0 {
		f.active = ""
	}
}

func (f *bodyFind) navigate(rows []transcriptRow) {
	// A row can be measured more than once as the virtual list opens it.
	// Reveal the text on the next build, after the row request has landed.
	f.reveal, f.pending = f.pending, false
	n := len(f.hits)
	if n > 0 {
		f.current = (f.current + n + f.step) % n
		i := f.hits[f.current]
		if f.active != rows[i].key() || f.step != 0 {
			f.active = rows[i].key()
			f.list.ScrollTo(i, ui.Center)
			f.reveal, f.pending = false, true
		}
	}
	f.step = 0
}

// Unicode simple folding preserves one rune per input rune, even when
// the folded representation changes its UTF-8 length.
func foldBodyText(s string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, s)
}

// Adjacent occurrences share a single painted range. No hit objects are
// allocated for each repetition of a common character.
func bodyRanges(s, q string) [][2]int {
	var out [][2]int
	if q == "" {
		return nil
	}
	offset, width := 0, utf8.RuneCountInString(q)
	for {
		i := strings.Index(s, q)
		if i < 0 {
			return out
		}
		start := offset + utf8.RuneCountInString(s[:i])
		offset = start + width
		if n := len(out); n > 0 && out[n-1][1] == start {
			out[n-1][1] = offset
		} else {
			out = append(out, [2]int{start, offset})
		}
		s = s[i+len(q):]
	}
}

func (f *bodyFind) decorate(t *ui.Theme, key string, el ui.Element, block, line int) {
	if f == nil {
		return
	}
	ranges := f.cache[key].ranges[[2]int{block, line}]
	if len(ranges) == 0 {
		return
	}
	bg := ui.Hex("#ffe6a6")
	if t.Dark {
		bg = ui.Hex("#715522")
	}
	if key == f.active {
		bg = ui.Hex("#ffd073")
		if t.Dark {
			bg = ui.Hex("#945618")
		}
	}
	reveal := key == f.active && f.reveal && f.cache[key].first == [2]int{block, line}
	ui.HighlightText(el, ranges, bg, reveal)
}

func (a *desktop) findBar(c *ui.Context, conv *client.Conversation, rows []transcriptRow, width float32) {
	f := a.find
	if !f.started {
		f.started = true
		if k, d, ok := a.thread.Anchor(); ok && !a.thread.AtEnd() {
			for i, r := range rows {
				if r.key() == k {
					f.list.ScrollToInset(i, d)
					break
				}
			}
		} else {
			f.list.ScrollToEnd()
		}
	}
	ui.Row(c.Key("body find")).FillWidth().Shrink(0).Padding(4, 16).Gap(5).AlignItems(ui.Center).Children(func() {
		if width >= 570 {
			small(c, tr("本会话"))
		}
		field := ui.TextInput(c, &f.query).Search().Label(tr("查找正文")).Placeholder(tr("查找消息和回复")).Grow(1).MinWidth(0)
		if f.focus {
			field.Focus()
			f.focus = false
		}
		a.shortcutEditor(field)
		composing := field.Composing()
		field.OnTextKey(func(k ui.TextKey) bool {
			if composing {
				return false
			}
			if a.find != f || a.modalOpen() || a.shellInputFocused {
				return false
			}
			switch {
			case k.Key == ui.KeyEscape && k.Mods == 0:
				a.closeBodyFind(true)
			case k.Key == ui.KeyEnter && (k.Mods == 0 || k.Mods == ui.Shift):
				f.step = 1
				if k.Mods == ui.Shift {
					f.step = -1
				}
			default:
				return false
			}
			if a.win != nil {
				a.win.Invalidate()
			}
			return true
		})
		f.update(rows, conv.Revision(), len(a.history))
		f.navigate(rows)
		if f.pending {
			c.Invalidate()
		}
		n := len(f.hits)
		status := ""
		if f.indexed != "" {
			status = tr("无匹配")
			if n > 0 {
				status = fmt.Sprintf(tr("%d / %d 条"), f.current+1, n)
			}
			if a.more && a.before <= 0 {
				f.failed = true
			}
			if f.failed {
				status = fmt.Sprintf(tr("部分结果 · %d 条"), n)
			} else if a.more || a.paging {
				if n == 0 {
					status = tr("查找中…")
				} else {
					status += tr(" · 查找中…")
				}
				if !a.paging && !composing {
					a.loadHistoryPage(f)
				}
			}
		}
		small(c, status)
		if f.failed && a.before > 0 && ghost(c, tr("重试")).Clicked() {
			f.failed = false
			f.focus = true
			c.Invalidate()
		}
		for _, b := range []struct {
			icon  *ui.SVG
			label string
			step  int
		}{{findUpIcon, tr("上一条 (Shift+Enter)"), -1}, {findDownIcon, tr("下一条 (Enter)"), 1}} {
			if desktopIconButton(c, b.icon, b.label, 28, 28).Disabled(n == 0).Clicked() {
				f.step = b.step
				f.focus = true
				c.Invalidate()
			}
		}
		if desktopIconButton(c, closeIcon, tr("返回原位 (Esc)"), 28, 28).Clicked() {
			a.closeBodyFind(true)
			c.Invalidate()
		}
	})
}
