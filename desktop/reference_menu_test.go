package main

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

type referenceTransport struct{ focusTransport }

func (referenceTransport) Has(method string) bool { return method == "fileReferences.list" }
func (referenceTransport) Call(method string, req, out any) error {
	if method != "fileReferences.list" {
		panic("unexpected call: " + method)
	}
	q := req.(map[string]any)
	var paths []client.FileCandidate
	switch {
	case q["agentId"] == "B":
		paths = []client.FileCandidate{{Path: "only-B.md"}}
	case q["query"] == "":
		paths = []client.FileCandidate{{Path: "a.md"}, {Path: "dir", Kind: "directory"}, {Path: "中 文.go"}, {Path: "x"}, {Path: "y"}, {Path: "z"}, {Path: "hidden"}}
	case q["query"] == "中文":
		paths = []client.FileCandidate{{Path: "中文目录/带 空格🙂.md"}}
	}
	*out.(*[]client.FileCandidate) = paths
	return nil
}

func referenceDesktop(t *testing.T) (*desktop, *ui.Tester, func()) {
	a := newDesktop(t.TempDir(), "")
	a.win = &mygo.Window{} // Tester drives frames instead of a native window.
	a.store = client.NewStore(referenceTransport{}, a.cwd)
	t.Cleanup(a.close)
	a.focusID = "A"
	a.store.Conv = client.NewConversation("A")
	a.store.Commands = []client.CommandInfo{{Name: "plan"}}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			if ui.Button(c, "B").Clicked() {
				a.navigateSession("B", a.cwd)
			}
			ui.Spacer(c)
			a.composer(c, a.store.Conv)
		})
	}, 800, 540)
	if err := tt.Click("消息输入"); err != nil {
		t.Fatal(err)
	}
	// Apply replies explicitly so each test controls when a pending query resolves.
	reply := func() {
		t.Helper()
		select {
		case u := <-a.store.Updates():
			a.store.Handle(u)
			tt.Frame()
		case <-time.After(3 * time.Second):
			t.Fatal("missing file search reply")
		}
	}
	return a, tt, reply
}

func TestReferencePickerEdit(t *testing.T) {
	for _, k := range []ui.Key{ui.KeyEnter, ui.KeyTab} {
		a, tt, reply := referenceDesktop(t)
		tt.Type("前缀\npre tail")
		for range 4 {
			tt.Key(0, ui.KeyLeft)
		}
		tt.Type("@")
		if !tt.HasText("正在查找项目文件…") {
			t.Fatal(tt.Texts())
		}
		reply()
		if len(a.references.rows) != 7 || !tt.HasText("dir/") {
			t.Fatal(tt.Texts())
		}
		tt.Key(0, ui.KeyUp)
		if a.references.selected != 6 {
			t.Fatal(a.references.selected)
		}
		tt.Compose("zhong", 5)
		if a.input != "前缀\npre @tail" || a.references.query != "" || !a.references.composing {
			t.Fatal(a.input, a.references)
		}
		tt.Key(0, ui.KeyEnter)
		if a.input != "前缀\npre @tail" || a.references.insert != "" || a.sending["A"] {
			t.Fatal(a.input)
		}
		tt.Type("中文")
		reply()
		if a.references.selected != 0 || !tt.HasText("中文目录/带 空格🙂.md") {
			t.Fatal(tt.Texts(), a.references)
		}
		tt.Key(0, k)
		tt.Type("X")
		if a.input != "前缀\npre @\"中文目录/带 空格🙂.md\" Xtail" || a.sending["A"] || !tt.Focused("消息输入") || a.references.open {
			t.Fatal(a.input, tt.Texts())
		}
	}
}

func TestReferenceDismissAndMouse(t *testing.T) {
	a, tt, reply := referenceDesktop(t)
	tt.Type("@none")
	reply()
	if !tt.HasText("没有匹配的项目文件") {
		t.Fatal(tt.Texts())
	}
	tt.Key(0, ui.KeyEnter)
	tt.Key(0, ui.KeyEscape)
	if a.input != "@none" || a.references.open || a.sending["A"] {
		t.Fatal(a.input)
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("/")
	if !a.slash.open || a.references.open {
		t.Fatal(tt.Texts())
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("@")
	reply()
	if a.slash.open || !a.references.open {
		t.Fatal(tt.Texts())
	}
	tt.Key(0, ui.KeyDown)
	tt.Compose("ni", 2)
	tt.Compose("", 0)
	if a.references.selected != 1 || a.input != "@" {
		t.Fatal(a.references)
	}
	if err := tt.Click("中 文.go"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Type("next")
	if a.input != "@\"中 文.go\" next" || !tt.Focused("消息输入") {
		t.Fatal(a.input)
	}
}

func TestReferenceLateResult(t *testing.T) {
	a, tt, reply := referenceDesktop(t)
	tt.Type("@")
	if err := tt.Click("B"); err != nil {
		t.Fatal(err)
	}
	reply()
	if a.input != "" || a.references.open || !tt.Focused("消息输入") {
		t.Fatal(tt.Texts())
	}
	tt.Type("@")
	reply()
	if !tt.HasText("only-B.md") || tt.HasText("a.md") {
		t.Fatal(tt.Texts())
	}
	tt.Key(0, ui.KeyTab)
	if a.input != "@only-B.md " || a.views["A"].Draft != "@" {
		t.Fatal(a.input, a.views)
	}
}

func TestReferencePlacement(t *testing.T) {
	for _, size := range [][3]int{{800, 540, 1}, {480, 435, 3}, {420, 400, 6}, {360, 365, 9}} {
		a, tt, reply := referenceDesktop(t)
		tt.SetSize(size[0], size[1])
		tt.Type(strings.Repeat("line\n", size[2]-1) + "pre ")
		tt.Frame()
		before, _ := tt.Find("消息输入")
		tt.Type("@")
		reply()
		tt.Compose("zhong", 5)
		tt.Frame()
		editor, ok := tt.Find("消息输入")
		row, visible := tt.Find("a.md")
		if !ok || !visible || before.Y != editor.Y || row.Y < 0 || row.X < 0 || row.X+row.W > float32(size[0]) || row.Y+row.H > editor.Y-55 {
			t.Fatalf("%v before=%v input=%v row=%v", size, before, editor, row)
		}
		tt.Compose("", 0)
		tt.Key(0, ui.KeyUp)
		tt.Frame()
		tt.Key(0, ui.KeyEnter)
		if !strings.HasSuffix(a.input, "pre @hidden ") || !tt.Focused("消息输入") {
			t.Fatal(size, a.input)
		}
	}
}
