package view

import (
	"crypto/rand"
	"fmt"
	"strings"
	"testing"
	"time"

	tui "github.com/grindlemire/go-tui"
	"go-harness/tui/client"
)

func TestSecretEditorNeverRendersInput(t *testing.T) {
	r := newTestRoot(client.NewConversation("local"))
	r.composer.SetText("原草稿")
	p := &connectDialog{step: enterKey, setup: &client.Setup{}, draft: client.Connection{Compatible: true}}
	r.connection = p
	secret := rand.Text()
	for _, ch := range secret {
		r.route(tui.KeyEvent{Key: tui.KeyRune, Rune: ch})
		for _, width := range []int{20, 100} {
			d, _ := r.currentDialog()
			if strings.Trim(d.Custom, "*") != "" || strings.Contains(fmt.Sprint(p.dialog(width)), secret) {
				t.Fatal("unsafe dialog")
			}
		}
	}
	if p.draft.Key != secret || r.composer.Text() != "原草稿" || len(r.composer.history) > 0 {
		t.Fatal("secret isolation")
	}
	r.route(tui.KeyEvent{Key: tui.KeyEscape})
	if r.connection != nil || p.draft.Key != "" || r.composer.Text() != "原草稿" {
		t.Fatal("cancel")
	}
}
func TestConnectRejectsArgumentsAndRemote(t *testing.T) {
	r := NewRoot(client.NewStore(&client.WS{}, "."), Options{})
	for _, ch := range "/connect " + rand.Text() {
		r.route(tui.KeyEvent{Key: tui.KeyRune, Rune: ch})
	}
	if r.connection == nil || r.connection.step != rejectArgs || r.composer.Text() != "" {
		t.Fatal("arguments entered composer")
	}
	r.route(tui.KeyEvent{Key: tui.KeyEnter})
	r.submit("/connect")
	if r.connection != nil || !strings.Contains(r.hint, "attach") || len(r.composer.history) != 0 {
		t.Fatal("remote entry")
	}
}

type rejectTransport struct{ fakeTransport }

func (rejectTransport) Call(string, any, any) error {
	return &client.RemoteError{Code: "session/model-unavailable", Message: "credential missing"}
}
func TestAdmissionRecovery(t *testing.T) {
	for _, changed := range []bool{true, false} {
		s := client.NewStore(rejectTransport{}, ".")
		s.Conv = client.NewConversation("local")
		s.DefaultModel = client.ModelRef{Provider: "p", Model: "m"}
		r := NewRoot(s, Options{})
		r.submit("旧消息")
		want := "旧消息"
		if changed {
			r.route(tui.KeyEvent{Key: tui.KeyRune, Rune: '新'})
			want = "新"
		}
		select {
		case u := <-s.Updates():
			s.Handle(u)
		case <-time.After(3 * time.Second):
			t.Fatal("timeout")
		}
		if r.composer.Text() != want || !strings.Contains(s.Status, "/connect") {
			t.Fatal("recovery")
		}
		s.Close()
	}
}

func TestConnectBufferedFields(t *testing.T) {
	r := newTestRoot(client.NewConversation("local"))
	p := &connectDialog{setup: &client.Setup{}, step: enterAddress, draft: client.Connection{Compatible: true}}
	r.connection = p
	secret := rand.Text()
	for _, field := range []string{"http://localhost:8080/v1", secret, "test-model"} {
		for _, ch := range field {
			r.route(tui.KeyEvent{Key: tui.KeyRune, Rune: ch})
			if strings.Contains(fmt.Sprint(p.dialog(80)), secret) {
				t.Fatal("credential in frame")
			}
		}
		r.route(tui.KeyEvent{Key: tui.KeyEnter})
	}
	r.route(tui.KeyEvent{Key: tui.KeyEnter})
	if p.busy || p.note != "" {
		t.Fatal("request before review")
	}
	if p.step != reviewConnection || p.draft.Key != secret || p.draft.Model != "test-model" || p.draft.Address != "http://localhost:8080/v1" || strings.Contains(fmt.Sprint(p.dialog(80)), secret) {
		t.Fatal("buffered fields mixed")
	}
}
