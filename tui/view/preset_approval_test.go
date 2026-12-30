package view

import (
	"strings"
	"testing"
	"time"

	tui "github.com/grindlemire/go-tui"
	"go-harness/tui/client"
)

type presetTransport struct {
	client.Transport
	replies chan string
}

func (p presetTransport) Answer(id string, v any) error {
	p.replies <- id + ":" + v.(string)
	return nil
}

func presetRoot(args string) (*Root, chan string) {
	replies := make(chan string, 2)
	s := client.NewStore(presetTransport{replies: replies}, ".")
	s.Conv = client.NewConversation("A")
	s.Conv.Items = []*client.Item{{Tool: &client.ToolCall{Name: "permission_preset", CallID: "shared", Args: `{"preset":"read-only"}`}}}
	s.Asks = []*client.Ask{{AgentID: "B", EventID: "request-B", Kind: client.AskApproval, Approval: client.ApprovalRequest{ToolName: "permission_preset", CallID: "shared", Arguments: []byte(args)}}}
	return NewRoot(s, Options{}), replies
}

func TestPresetDialogScope(t *testing.T) {
	for _, key := range []tui.KeyEvent{{Key: tui.KeyEnter}, keyRune('1'), keyRune('y'), {Key: tui.KeyEscape}} {
		r, replies := presetRoot(`{"preset":"workspace-write"}`)
		history := r.store.Conv.Items
		for _, id := range []string{"A", "B", "C"} {
			r.store.Conv.ID = id
			if id == "C" {
				r.store.Conv.Items = nil
			} else {
				r.store.Conv.Items = history
			}
			d, _ := r.currentDialog()
			out := plain(Dialog(d, 80), 80)
			mustContain(t, out, "Agent B", "workspace-write", "restart")
			if strings.Contains(out, "read-only") {
				t.Fatal(out)
			}
		}
		r.handleAskKey(key)
		want := client.ApprovalAllow
		if key.Key == tui.KeyEscape {
			want = client.ApprovalReject
		}
		select {
		case got := <-replies:
			if got != "request-B:"+want {
				t.Fatal(got)
			}
		case <-time.After(time.Second):
			t.Fatal("no answer")
		}
	}
}

func TestPresetDialogInvalid(t *testing.T) {
	for _, raw := range []string{"", "{}", `{"preset":"unknown"}`, `{"preset":"read-only","preset":"workspace-write"}`, `{"preset":"read-only","extra":true}`} {
		r, _ := presetRoot(raw)
		d, _ := r.currentDialog()
		if strings.Contains(plain(Dialog(d, 80), 80), "Yes") {
			t.Errorf("offered approval for %q", raw)
		}
		for _, k := range []tui.KeyEvent{{Key: tui.KeyEnter}, keyRune('1'), keyRune('y')} {
			r.handleAskKey(k)
		}
		if r.store.CurrentAsk() == nil {
			t.Errorf("accepted %q", raw)
		}
		r.handleAskKey(tui.KeyEvent{Key: tui.KeyEscape})
		if r.store.CurrentAsk() != nil {
			t.Fatal("cannot dismiss")
		}
	}
}

func TestPresetDialogChangedBeforeEnter(t *testing.T) {
	r, _ := presetRoot(`{"preset":"read-only"}`)
	r.currentDialog()
	a := r.store.CurrentAsk()
	a.Approval.Arguments = []byte(`{"preset":"danger-full-access"}`)
	r.handleAskKey(tui.KeyEvent{Key: tui.KeyEnter})
	if r.store.CurrentAsk() == nil {
		t.Fatal("unseen target accepted")
	}
	a.EventID = "next"
	r.handleAskKey(keyRune('y'))
	if r.store.CurrentAsk() == nil {
		t.Fatal("unseen request accepted")
	}
}
