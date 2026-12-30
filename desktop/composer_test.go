package main

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

func TestComposerSlashPickerKeepsFocusAndDistinguishesSkills(t *testing.T) {
	a := newDesktop(t.TempDir(), "")
	a.focusID = "test-session"
	a.store = client.NewStore(nil, a.cwd)
	a.store.Commands = []client.CommandInfo{{Name: "plan"}, {Name: "sample"}}
	a.slash.skills = []slashCandidate{{name: "sample", skill: true}, {name: "sample-skill", skill: true}}
	conv := client.NewConversation(a.focusID)
	tester := ui.NewTester(func(c *ui.Context) { a.composer(c, conv) }, 800, 360)
	if err := tester.Click("消息输入"); err != nil {
		t.Fatal(err)
	}
	tester.Type("/")
	if _, ok := tester.Find("/plan 命令"); !ok {
		t.Fatalf("slash did not open command picker: %v", tester.Texts())
	}
	tester.Type("sam")
	if _, ok := tester.Find("/plan 命令"); ok {
		t.Fatal("search did not filter out /plan")
	}
	tester.Key(0, ui.KeyDown)
	tester.Key(0, ui.KeyTab)
	if a.input != "/sample " || !tester.Focused("消息输入") || a.isComposerCommand(strings.TrimSpace(a.input)) {
		t.Fatalf("skill selection: text=%q focus=%v command=%v", a.input, tester.Focused("消息输入"), a.isComposerCommand(strings.TrimSpace(a.input)))
	}

	tester.Key(ui.Ctrl, ui.KeyA)
	tester.Type("/plan")
	tester.Key(0, ui.KeyEscape)
	if _, ok := tester.Find("/plan 命令"); ok {
		t.Fatal("Escape did not dismiss the picker")
	}
	if a.input != "/plan" || !a.isComposerCommand(a.input) {
		t.Fatalf("a registered handwritten command was not preserved: %q", a.input)
	}
	tester.Key(ui.Ctrl, ui.KeyA)
	tester.Type("/src/file.go")
	if a.slash.open || a.isComposerCommand(a.input) {
		t.Fatal("a file path was treated as a command")
	}
}

func TestSlashKeywordSearch(t *testing.T) {
	a, tt, _ := referenceDesktop(t)
	a.store.Commands = []client.CommandInfo{{Name: "plan", Description: "Review goal"}, {Name: "explain", Description: "审查计划"}}
	a.slash.skills = []slashCandidate{{name: "review-plus", skill: true}, {name: "review", description: "审查代码", skill: true}, {name: "pre-review", skill: true}}
	for _, s := range []struct{ query, want string }{
		{"/REVIEW", "review review-plus pre-review plan"}, {"/审查", "explain review"}, {"/lai", "explain"}, {"/GOAL", "plan"},
	} {
		tt.Key(ui.Ctrl, ui.KeyA)
		tt.Type(s.query)
		var names []string
		for _, r := range a.slash.rows {
			names = append(names, r.name)
		}
		if !a.slash.open || strings.Join(names, " ") != s.want {
			t.Errorf("%s: %v", s.query, names)
		}
	}
	tt.Key(0, ui.KeyTab)
	if a.input != "/plan " || !tt.Focused("消息输入") {
		t.Fatal(a.input)
	}
	tt.Key(ui.Ctrl, ui.KeyA)
	tt.Type("/审查")
	tt.Key(0, ui.KeyDown)
	tt.Key(0, ui.KeyEnter)
	if a.input != "/review " || a.sending["A"] {
		t.Fatal(a.input)
	}
}

func TestSlashReopen(t *testing.T) {
	a, tt, _ := referenceDesktop(t)
	for _, name := range strings.Fields("one two three four five six seven eight nine") {
		a.slash.skills = append(a.slash.skills, slashCandidate{name: name, skill: true})
	}
	tt.Type("/")
	tt.Key(0, ui.KeyUp)
	if a.slash.selected != 9 {
		t.Fatal(a.slash.selected)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Key(0, ui.KeyBackspace)
	tt.Type("/")
	tt.Key(0, ui.KeyTab)
	if a.input != "/plan " {
		t.Fatal(a.input)
	}
}

func TestSlashPlacement(t *testing.T) {
	_, tt, _ := referenceDesktop(t)
	tt.SetSize(360, 365)
	tt.Type("/")
	tt.Frame()
	editor, _ := tt.Find("消息输入")
	row, ok := tt.Find("/plan 命令")
	if !ok || row.X+row.W > editor.X+editor.W {
		t.Errorf("editor=%v row=%v", editor, row)
	}
	tt.Compose("zhong", 5)
	tt.Frame()
	row, ok = tt.Find("/plan 命令")
	if !ok || row.Y+row.H > editor.Y-55 {
		t.Errorf("composition: editor=%v row=%v", editor, row)
	}
}

func TestSlashHintKeepsCommandName(t *testing.T) {
	a, tt, _ := referenceDesktop(t)
	tt.SetSize(360, 365)
	a.store.Commands = []client.CommandInfo{{Name: "goal", Input: &struct {
		Hint string `json:"hint"`
	}{Hint: "[<objective>|clear|edit <objective>|pause|resume]"}}}
	tt.Type("/")
	tt.Frame()
	name, ok := tt.Find("/goal")
	if !ok || name.W < 30 {
		t.Fatal(name, tt.Texts())
	}
}
