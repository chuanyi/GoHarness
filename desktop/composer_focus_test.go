package main

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
	"go-harness/util/wire"
)

type focusTransport struct{ client.Transport }
type focusStream chan client.StreamItem

func (s focusStream) Items() <-chan client.StreamItem          { return s }
func (s focusStream) Close()                                   { close(s) }
func (focusTransport) Has(string) bool                         { return false }
func (focusTransport) Open(string, any) (client.Stream, error) { return make(focusStream), nil }
func (focusTransport) Call(_ string, _ any, out any) error {
	return json.Unmarshal([]byte(`{"sessionId":"A"}`), out)
}

func focusDesktop(t *testing.T) (*desktop, *ui.Tester, *string) {
	a := draftDesktop(t)
	a.store.Close()
	a.store = client.NewStore(focusTransport{}, a.cwd)
	a.statePath = ""
	var feedback string
	tt := ui.NewTester(func(c *ui.Context) {
		root := ui.Column(c).Fill()
		a.cancelComposerOnInteraction(c, root)
		root.Children(func() {
			ui.Row(c).Children(func() {
				for _, id := range []string{"A", "B", "C"} {
					if ui.Button(c, id).Clicked() {
						a.navigateSession(id, a.cwd)
					}
				}
			})
			ui.TextInput(c, &a.search).Label("搜索")
			ui.TextInput(c, &a.titleEdit).Label("标题")
			ui.TextArea(c, &feedback).Label("反馈").Height(50)
			if conv := a.conversation(); conv != nil && conv.Header.ID != "" {
				a.composer(c, conv)
			}
		})
	}, 800, 500)
	return a, tt, &feedback
}

func finishCreation(t *testing.T, a *desktop) {
	t.Helper()
	for a.creating {
		select {
		case u := <-a.store.Updates():
			a.store.Handle(u)
		case <-time.After(3 * time.Second):
			t.Fatal("session.create timeout")
		}
	}
}

func TestComposerNavigation(t *testing.T) {
	a, tt, _ := focusDesktop(t)
	ready := func() { a.store.Conv.Header.ID = a.focusID; tt.Frame() }
	click := func(id string) {
		t.Helper()
		if err := tt.Click(id); err != nil {
			t.Fatal(err)
		}
	}
	visit := func(id string) { click(id); ready() }
	typeCheck := func(text, want string) {
		t.Helper()
		tt.Type(text)
		tt.Frame()
		if a.input != want || a.views[a.focusID].Draft != want {
			t.Fatalf("%s: input %q, views %#v, want %q", a.focusID, a.input, a.views, want)
		}
	}
	a.create(a.cwd)
	finishCreation(t, a)
	ready()
	typeCheck("你🙂好", "你🙂好")
	tt.Key(ui.Shift, ui.KeyLeft)
	visit("B")
	typeCheck("abcd", "abcd")
	tt.Key(0, ui.KeyLeft)
	visit("A")
	typeCheck("X", "你🙂X")
	visit("B")
	typeCheck("Y", "abcYd")
	tt.Key(ui.Cmd, ui.KeyA)
	visit("C")
	typeCheck("短", "短")
	a.setDraft("B", "新")
	visit("B")
	typeCheck("Z", "新Z")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Compose("fen", 3)
	visit("C")
	typeCheck("文", "短文")
	visit("B")
	if a.input != "新Z" {
		t.Fatal(a.input)
	}
	tt.Key(0, ui.KeyEnd)
	typeCheck("!", "新Z!")
	// Remove B while its follow is still opening, before the editor exists.
	visit("C")
	click("B")
	if a.store.Conv.Header.ID != "" {
		t.Fatal("expected a pending follow")
	}
	a.onHostEvent(client.EventFrame{Event: "api-session/removed", Args: []json.RawMessage{json.RawMessage(`"B"`)}})
	ready()
	tt.Type("lost")
	if _, ok := a.positions["B"]; ok || a.input != "新Z!" || tt.Focused("消息输入") {
		t.Fatal(a.positions, a.input)
	}
}

func TestComposerFocusCancellation(t *testing.T) {
	for _, target := range []string{"搜索", "标题", "反馈"} {
		t.Run(target, func(t *testing.T) {
			a, tt, feedback := focusDesktop(t)
			a.create(a.cwd)
			tt.Frame()
			if err := tt.Click(target); err != nil {
				t.Fatal(err)
			}
			tt.Type("before")
			finishCreation(t, a)
			a.store.Conv.Header.ID = "A"
			tt.Frame()
			tt.Type("after")
			if !tt.Focused(target) || a.input != "" || a.search+a.titleEdit+*feedback != "beforeafter" {
				t.Fatal(tt.Texts(), a.input)
			}
			a.navigateSession("B", a.cwd)
			tt.Frame()
			a.store.Conv.Header.ID = "B"
			tt.Frame()
			tt.Type("!")
			if !tt.Focused(target) || a.input != "" {
				t.Fatal(tt.Texts())
			}
		})
	}
}

func TestComposerBackgroundAndReceipt(t *testing.T) {
	a, tt, _ := focusDesktop(t)
	a.navigateSession("A", a.cwd)
	a.store.Conv.Header.ID = "A"
	tt.Frame()
	tt.Type("sent")
	if err := tt.Click("搜索"); err != nil {
		t.Fatal(err)
	}
	a.clearSentDraft("A", "sent")
	for _, running := range []bool{true, false} {
		a.store.Conv.Running = running
		a.onHostEvent(client.EventFrame{Event: "api-session/status", Args: []json.RawMessage{json.RawMessage(`"A"`), json.RawMessage(strconv.FormatBool(running))}})
		tt.Frame()
		tt.Type("q")
	}
	if a.search != "qq" || a.input != "" {
		t.Fatal(a.search, a.input)
	}
}

func TestComposerLateFollow(t *testing.T) {
	a, tt, _ := focusDesktop(t)
	for _, id := range []string{"A", "B", "C"} {
		if err := tt.Click(id); err != nil {
			t.Fatal(err)
		}
	}
	a.store.Conv.Header.ID = "C"
	tt.Frame()
	// Closing the A and B streams each posts an End. Deliver both after C is editable.
	for range 2 {
		select {
		case u := <-a.store.Updates():
			if a.store.Handle(u) {
				t.Fatal("stale follow changed the active session")
			}
			tt.Frame()
		case <-time.After(3 * time.Second):
			t.Fatal("missing late follow end")
		}
	}
	tt.Type("only C")
	if a.views["C"].Draft != "only C" || a.views["A"].Draft != "" || a.views["B"].Draft != "" {
		t.Fatal(a.views)
	}
}

func TestComposerSameKeyAfterIME(t *testing.T) {
	a, tt, _ := focusDesktop(t)
	a.navigateSession("A", a.cwd)
	a.store.Conv.Header.ID = "A"
	tt.Frame()
	tt.Type("原文")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Compose("fen", 3)
	// Remove the widget, then rebuild the same key with changed content.
	a.store.Conv.Header.ID = ""
	tt.Frame()
	tt.Type("late")
	if a.input != "原文" {
		t.Fatal(a.input)
	}
	a.input = "新正文"
	a.setDraft("A", a.input)
	a.navigateSession("A", a.cwd)
	a.store.Conv.Header.ID = "A"
	tt.Frame()
	tt.Type("!")
	if a.input != "新正文!" || a.views["A"].Draft != a.input {
		t.Fatal(a.input, a.views)
	}
}

func TestComposerSendButtonFocus(t *testing.T) {
	a, tt, _ := focusDesktop(t)
	a.create(a.cwd)
	finishCreation(t, a)
	a.store.Conv.Header.ID = a.focusID
	tt.Frame()
	tt.Type("first")
	tt.Frame()
	if err := tt.Click("发送"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Type("next")
	tt.Frame()
	if a.input != "firstnext" {
		t.Fatalf("typing during submit: %q", a.input)
	}
}

func TestComposerCancelNotice(t *testing.T) {
	a, _, _ := focusDesktop(t)
	conv := client.NewConversation("A")
	conv.TurnOutcome = wire.Canceled
	for _, tc := range []struct{ message, want string }{
		{"turn canceled", "已停止"},
		{"connection refused", "执行失败"},
	} {
		data, _ := json.Marshal(tc.message)
		a.onHostEvent(client.EventFrame{Event: "api-session/error", Args: []json.RawMessage{json.RawMessage(`"A"`), data}})
		if got, _ := a.composerState(conv, time.Now()); got != tc.want {
			t.Fatalf("%s: %s", tc.message, got)
		}
	}
}

func TestNarrowComposerActions(t *testing.T) {
	a := draftDesktop(t)
	conv := client.NewConversation("A")
	conv.Permission.Options = []client.PermissionOption{{Name: "workspace-write"}}
	conv.Model.Model = "long-model-name-for-coding"
	tt := ui.NewTester(func(c *ui.Context) { a.composer(c, conv) }, 367, 300)
	tt.Frame()
	input, ok := tt.Find("消息输入")
	send, found := tt.Find("发送")
	if !ok || !found || send.W < 33 || send.X+send.W > input.X+input.W+0.5 {
		t.Fatalf("send %+v, input %+v", send, input)
	}
}

func TestComposerQueueFocus(t *testing.T) {
	a, tt, _ := focusDesktop(t)
	a.create(a.cwd)
	finishCreation(t, a)
	a.store.Conv.Header.ID = a.focusID
	tt.Frame()
	tt.Type("a")
	for _, q := range [][]string{{"pending"}, nil} {
		a.store.Conv.Queued = q
		tt.Frame()
		tt.Type("b")
		tt.Frame()
	}
	if a.input != "abb" {
		t.Fatalf("lost typing across queue change: %q", a.input)
	}
}

func TestAttachmentPickerPressPreservesEditor(t *testing.T) {
	_, tt, _ := referenceDesktop(t)
	tt.Type("草稿")
	tt.Key(0, ui.KeyLeft)
	r, ok := tt.Find("添加附件")
	if !ok {
		t.Fatal("missing picker")
	}
	tt.Press(r.X+10, r.Y+10)
	// Release outside the button so the test never opens a system dialog.
	tt.Move(1, 1)
	tt.Release(1, 1)
	if !tt.Focused("消息输入") {
		t.Fatal("picker stole editor focus")
	}
}

func TestSettingsReturnFocus(t *testing.T) {
	a, _, _ := focusDesktop(t)
	a.create(a.cwd)
	finishCreation(t, a)
	a.store.Conv.Header.ID = a.focusID
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			ui.TextInput(c, &a.search).Label("搜索")
			a.composer(c, a.conversation())
			if settingsButton(c).Clicked() {
				a.systemSettings = &settingsPanel{open: true, tab: settingsModels}
			}
		})
		a.renderSystemSettings(c)
	}, 1100, 720)
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
	}
	typeDraft := func(text, want string) {
		t.Helper()
		tt.Type(text)
		tt.Frame()
		if a.input != want || a.views[a.focusID].Draft != want {
			t.Fatalf("input %q draft %q want %q", a.input, a.views[a.focusID].Draft, want)
		}
	}
	tt.Frame()
	click("消息输入")
	typeDraft("before", "before")
	click("系统设置")
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	typeDraft("after", "beforeafter")
	tt.Key(ui.Shift, ui.KeyLeft)
	tt.Key(ui.Shift, ui.KeyLeft)
	click("系统设置")
	click("关闭系统设置")
	tt.Frame()
	typeDraft("你好", "beforeaft你好")
	tt.Key(0, ui.KeyLeft)
	click("系统设置")
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	typeDraft("X", "beforeaft你X好")
	click("搜索")
	tt.Type("ab")
	click("系统设置")
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	tt.Type("c")
	if a.search != "abc" || a.input != "beforeaft你X好" {
		t.Fatalf("search %q input %q", a.search, a.input)
	}
}

func (focusTransport) Answer(string, any) error { return nil }

func TestApprovalKeepsDraftFocus(t *testing.T) {
	for _, label := range []string{"允许一次", "拒绝"} {
		t.Run(label, func(t *testing.T) {
			a, _, _ := focusDesktop(t)
			a.create(a.cwd)
			finishCreation(t, a)
			a.store.Conv.Header.ID = a.focusID
			ask := &client.Ask{Kind: client.AskApproval, AgentID: a.focusID, EventID: "request", Approval: client.ApprovalRequest{ToolName: "bash"}}
			a.store.Asks = []*client.Ask{ask}
			tt := ui.NewTester(func(c *ui.Context) {
				a.composer(c, a.conversation())
			}, 1000, 640)
			tt.Frame()
			if err := tt.Click("消息输入"); err != nil {
				t.Fatal(err)
			}
			tt.Type("draft")
			if err := tt.Click(label); err != nil {
				t.Fatal(err)
			}
			for len(a.store.Asks) > 0 {
				select {
				case u := <-a.store.Updates():
					a.store.Handle(u)
				case <-time.After(3 * time.Second):
					t.Fatal("approval timeout")
				}
			}
			tt.Frame()
			tt.Type("x")
			tt.Frame()
			if a.input != "draftx" || a.views[a.focusID].Draft != a.input {
				t.Fatalf("input %q draft %q", a.input, a.views[a.focusID].Draft)
			}
		})
	}
}
