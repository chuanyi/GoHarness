package markdown

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
)

func TestVisibleTextMatchesDecoratedView(t *testing.T) {
	src := sample + "\n\n跨**格式** *中文* `API` &amp; [可见](#hide-753)\n普通换行\n\n~~~go\n" + strings.Repeat("var x = 1\n", chunkLines+2) + "~~~"
	parts := VisibleText(src, false)
	seen := map[[2]int]bool{}
	var visible strings.Builder
	for _, p := range parts {
		visible.WriteString(p.Text + "\n")
		seen[[2]int{p.Block, p.Line}] = false
	}
	s := visible.String()
	for _, want := range []string{"跨格式 中文 API & 可见 普通换行", "Some bold and a link, code.", "one\ntwo", "a\nb\n1\n2", "func main() {}"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in %q", want, s)
		}
	}
	for _, hide := range []string{"https://go.dev", "hide-753", "~~~", "**", "&amp;"} {
		if strings.Contains(s, hide) {
			t.Fatalf("syntax leaked: %s", hide)
		}
	}
	var url string
	o := &Options{OnLink: func(dest string) { url = dest }}
	tt := ui.NewTester(func(c *ui.Context) { View(c, src, o) }, 390, 2200)
	label := "Some bold and a link, code."
	before, ok := tt.Find(label)
	if !ok {
		t.Fatal(tt.Texts())
	}
	o.DecorateText = func(el ui.Element, b, l int) {
		k := [2]int{b, l}
		seen[k] = true
		ui.HighlightText(el, [][2]int{{0, 5}}, ui.Hex("#ffd073"), false)
	}
	tt.Frame()
	for _, p := range parts {
		if !seen[[2]int{p.Block, p.Line}] {
			t.Errorf("unrendered part %+v", p)
		}
	}
	if after, ok := tt.Find(label); !ok || before != after {
		t.Fatalf("geometry changed %v %v", before, after)
	}
	if err := tt.Click("link"); err != nil || url != "https://go.dev" {
		t.Fatalf("click %v %q", err, url)
	}
}

func TestHighlightRevealWrappedText(t *testing.T) {
	var scroll ui.ScrollState
	s := strings.Repeat("some text 测试 ", 250)
	last := utf8.RuneCountInString(s) - 4
	show := false
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Scroll(c).Fill().TrackScroll(&scroll).Children(func() {
			el := ui.Text(c, s)
			if show {
				ui.HighlightText(el, [][2]int{{last, last + 2}}, ui.Hex("#ffaa22"), true)
			}
		})
	}, 300, 200)
	old := scroll.MaxY
	show = true
	tt.Frame()
	if old < 500 || scroll.MaxY != old || scroll.Y < old-50 {
		t.Fatalf("extent %v -> %v, y %v", old, scroll.MaxY, scroll.Y)
	}
}
