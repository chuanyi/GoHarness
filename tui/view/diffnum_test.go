package view

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

func TestNumberedEditDiff(t *testing.T) {
	var before, after []string
	for i := 1; i <= 30; i++ {
		before = append(before, fmt.Sprintf("line %d", i))
	}
	after = append(after, before...)
	after[9] = "line ten"                                                      // change 10
	after = append(after[:20], append([]string{"inserted"}, after[20:]...)...) // add after 20
	value, _ := json.Marshal(map[string]any{"path": "a.txt", "before": strings.Join(before, "\n") + "\n", "after": strings.Join(after, "\n") + "\n"})
	it := &client.Item{Key: "e", Kind: client.ItemTool, Tool: &client.ToolCall{Name: "edit", Status: client.ToolDone,
		Args: `{"file_path":"/w/a.txt","old_string":"line 10","new_string":"line ten"}`, Value: value}}
	out := render([]*client.Item{it}, 60, true)
	mustContain(t, out,
		"Updated a.txt with 2 additions and 1 removal",
		" 7   line 7", "10 - line 10", "10 + line ten", "13   line 13",
		" ...",
		"18   line 18", "21 + inserted", "24   line 23",
	)
	for _, gone := range []string{"line 6\n", " 6   line 6", "14   line 14", "25   line 24"} {
		if strings.Contains(out, gone) {
			t.Fatalf("%q outside the hunks:\n%s", gone, out)
		}
	}

	// Code indentation survives (tabs as two cells) and wrapped text
	// continues under the text column, not under the number.
	value, _ = json.Marshal(map[string]any{"path": "f.go",
		"before": "func f() {\n\tif x {\n\t\treturn 1\n\t}\n}\n",
		"after":  "func f() {\n\tif x {\n\t\treturn 2 // a trailing comment long enough to wrap the row\n\t}\n}\n"})
	it.Tool = &client.ToolCall{Name: "edit", Status: client.ToolDone, Args: `{"file_path":"f.go"}`, Value: value}
	out = render([]*client.Item{it}, 50, true)
	mustContain(t, out, "2     if x {", "3 -     return 1", "3 +     return 2 // a trailing comment long", "enough to wrap the row")
	col := func(s string) int {
		for _, l := range strings.Split(out, "\n") {
			if i := strings.Index(l, s); i >= 0 {
				return i
			}
		}
		return -1
	}
	if col("return 2") != col("enough to wrap") {
		t.Fatalf("wrapped text not under the text column:\n%s", out)
	}

	// A created file numbers every line.
	value, _ = json.Marshal(map[string]any{"path": "b.txt", "before": nil, "after": "a\nb\n"})
	it.Tool = &client.ToolCall{Name: "write", Status: client.ToolDone, Args: `{"file_path":"/w/b.txt","content":"a\nb\n"}`, Value: value}
	mustContain(t, render([]*client.Item{it}, 60, true), "Wrote 2 lines to b.txt", "1 + a", "2 + b")
}

// Diff rows are syntax-highlighted by file type, keeping the add/remove
// background under every token; unknown file types stay plain.
func TestDiffSyntaxHighlight(t *testing.T) {
	ln := diffRow(2, 3, '+', "\topts := []int{1, 3} // c", syntaxLines("f.go", "\topts := []int{1, 3} // c\n")[0])
	if ln.Indent != 2 || len(ln.Spans) < 4 || ln.Spans[0].Text != "opts" {
		t.Fatalf("spans = %+v (indent %d)", ln.Spans, ln.Indent)
	}
	palette := tui.DefaultPalette()
	colored := map[string]tui.TokenKind{"int": tui.TokenType, "3": tui.TokenNumber, "// c": tui.TokenComment}
	for _, sp := range ln.Spans {
		if !sp.Style.Equal(sp.Style.Background(colAddedBg)) {
			t.Fatalf("span %q lost the added background", sp.Text)
		}
		if k, ok := colored[sp.Text]; ok {
			if !sp.Style.Equal(tui.NewStyle().Foreground(palette[k]).Background(colAddedBg)) {
				t.Fatalf("span %q style %+v", sp.Text, sp.Style)
			}
			delete(colored, sp.Text)
		}
	}
	if len(colored) > 0 {
		t.Fatalf("not highlighted: %v in %+v", colored, ln.Spans)
	}
	if syntaxLines("notes.unknownext", "plain text\n") != nil {
		t.Fatal("unknown file type highlighted")
	}
}
