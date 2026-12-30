package ui

import "testing"

func TestPreeditSelectionTransaction(t *testing.T) {
	for _, multi := range []bool{false, true} {
		for _, tc := range []struct {
			a, b int
			want string
		}{
			{4, 4, "A😀中文分析"}, {4, 0, "分析"}, {1, 3, "A分析文"},
		} {
			for _, early := range []bool{true, false} {
				s := "A😀中文"
				tt := inputTester(&s, multi)
				ed := tt.rt.states[tt.rt.focused].editor
				ed.anchor, ed.caret = tc.a, tc.b
				c := tt.h.ime.Client
				for _, p := range []string{"f", "fen", "fenxi"} {
					tt.Compose(p, len(p))
					if s != "A😀中文" || len(ed.undo) != 0 {
						t.Fatalf("published preview %q", s)
					}
				}
				tt.Compose("", 0)
				if ed.anchor != tc.a || ed.caret != tc.b || s != "A😀中文" || len(ed.undo) != 0 {
					t.Fatal("cancel", s, ed.editorSelection)
				}
				tt.Compose("fenxi", 5)
				if early {
					c.SetMarkedText(nil, "", TextInputRange{})
					tt.Frame()
				}
				c.ReplaceText(nil, "分析")
				c.SetMarkedText(nil, "", TextInputRange{})
				c.UnmarkText()
				tt.Frame()
				if s != tc.want || len(ed.undo) != 1 {
					t.Fatal("commit", s, len(ed.undo))
				}
				tt.Key(Cmd, KeyZ)
				if s != "A😀中文" {
					t.Fatal("undo", s)
				}
				tt.Compose("a", 1)
				tt.Compose("", 0)
				tt.Key(Cmd|Shift, KeyZ)
				if s != tc.want {
					t.Fatal("redo", s)
				}
				tt.Compose("b", 1)
				tt.Compose("", 0)
				tt.Key(Cmd, KeyZ)
				if s != "A😀中文" {
					t.Fatal("phantom step", s)
				}
				tt.Key(Cmd, KeyA)
				tt.Key(0, KeyDelete)
				if s != "" {
					t.Fatal("delete", s)
				}
				tt.rt.close()
			}
		}
	}
}

func TestPreeditExplicitRangeCancel(t *testing.T) {
	b := NewTextBuffer("A😀中文")
	tt := bufferTester(b, true)
	defer tt.rt.close()
	c := tt.h.ime.Client
	c.SetMarkedText(&TextInputRange{Start: 1, End: 3}, "x", TextInputRange{})
	tt.Frame()
	if got, _ := c.TextForRange(TextInputRange{End: 20}); got != "Ax中文" || b.String() != "A😀中文" {
		t.Fatal(got, b.String())
	}
	c.SetMarkedText(nil, "", TextInputRange{})
	tt.Frame()
	if got, _ := c.TextForRange(TextInputRange{End: 20}); got != b.String() || got != "A😀中文" {
		t.Fatal(got)
	}
}

func TestPreeditFocusIsolation(t *testing.T) {
	a, b := "原文", "other"
	tt := coreNewTester(func(c *context) {
		coreTextInput(c, &a).Label("a").AutoFocus()
		coreTextInput(c, &b).Label("b")
	}, 300, 120)
	defer tt.rt.close()
	old := tt.h.ime.Client
	tt.Key(Cmd, KeyA)
	tt.Compose("fen", 3)
	if err := tt.Click("b"); err != nil {
		t.Fatal(err)
	}
	old.ReplaceText(nil, "late")
	tt.Frame()
	if a != "原文" || b != "other" || old == tt.h.ime.Client {
		t.Fatal(a, b)
	}
}

func TestPreeditPasswordAndReadOnly(t *testing.T) {
	s := "secret"
	ro := false
	tt := coreNewTester(func(c *context) { coreTextInput(c, &s).AutoFocus().Password().ReadOnly(ro) }, 300, 120)
	defer tt.rt.close()
	tt.Key(Cmd, KeyA)
	client := tt.h.ime.Client
	client.SetMarkedText(nil, "abc", TextInputRange{})
	tt.Frame()
	if got, _ := client.TextForRange(TextInputRange{End: 20}); got != "abc" || s != "secret" {
		t.Fatal("password preview")
	}
	ro = true
	tt.Frame()
	client.ReplaceText(nil, "late")
	tt.Frame()
	if s != "secret" {
		t.Fatal("read-only transition")
	}
}
