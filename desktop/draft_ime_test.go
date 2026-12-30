package main

import (
	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
	"testing"
)

func TestDraftIMEComposerPersistence(t *testing.T) {
	a := draftDesktop(t)
	a.focusID = "A"
	a.setDraft("B", "other")
	conv := client.NewConversation("A")
	tt := ui.NewTester(func(c *ui.Context) { a.composer(c, conv) }, 800, 360)
	if err := tt.Click("消息输入"); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		tt.Frame()
		if a.input != want || a.views["A"].Draft != want || a.views["B"].Draft != "other" {
			t.Fatalf("input %q views %#v", a.input, a.views)
		}
		// Force a full workbench snapshot, just as on navigation. Drain the
		// writer and reopen from disk without letting a later edit hide a loss.
		a.saveWorkbench()
		a.workbench.finish()
		a.workbench = workbenchSaver{}
		b := newDesktop(a.cwd, "")
		b.readWorkbench(a.cwd)
		if b.views["A"].Draft != want || b.views["B"].Draft != "other" {
			t.Fatalf("disk %#v", b.views)
		}
	}
	tt.Type("你好中文")
	check("你好中文")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Compose("fenxi", 5)
	check("你好中文")
	tt.Compose("", 0)
	check("你好中文")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Compose("fen", 3)
	tt.Type("分析")
	check("分析")
	tt.Key(ui.Cmd, ui.KeyZ)
	check("你好中文")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Key(0, ui.KeyBackspace)
	check("")
	tt.Type("sent")
	a.clearSentDraft("A", "sent")
	check("")
}
