package typertgateway

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestApprovalReceiptCannotFallThrough(t *testing.T) {
	g := new(Gateway)
	id := mintAskID()
	f := GlobalEventForwarder()
	ch := make(chan askResult, 1)
	f.askMu.Lock()
	f.askWaiters[id] = ch
	f.askMu.Unlock()
	defer func() { f.askMu.Lock(); delete(f.askWaiters, id); f.askMu.Unlock() }()
	if f.AnswerEvent(id, "result", []byte(`"allowed-once"`), "failed") {
		t.Fatal("conflicting direct result")
	}
	payload := fmt.Sprintf(`{"args":{"eventId":"expired","clientId":%q,"outcome":{"kind":"result","value":"allowed-once"}}}`, id)
	if _, err := g.handleEventsResult(nil, []byte(payload)); err == nil {
		t.Fatal("stale event fell through to another waiter")
	}
	body := fmt.Sprintf(`{"type":"client-response","rpcId":%q,"result":{"ok":false,"value":"allowed-once"}}`, id)
	send := func() {
		g.Handler(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/respond", strings.NewReader(body)))
	}
	send()
	select {
	case v := <-ch:
		if v.Outcome != "rejected" {
			t.Fatalf("invalid grant %+v", v)
		}
	default:
		t.Fatal("missing rejection")
	}
	send()
	if len(ch) != 0 {
		t.Fatal("duplicate delivered")
	}
}

func TestReceiptEnvelope(t *testing.T) {
	g := NewForTest(nil)
	f := GlobalEventForwarder()
	const grant = `"allowed-once"`
	for _, tc := range []struct{ name, body, want string }{
		{"error", `{"kind":"result","error":{"message":"failed"},"value":"allowed-once"}`, ""},
		{"kind", `{"kind":"rejected","kind":"result","value":"allowed-once"}`, ""},
		{"case", `{"Kind":"rejected","kind":"result","value":"allowed-once"}`, ""},
		{"value", `{"kind":"result","value":"rejected","value":"allowed-once"}`, ""},
		{"id", `{"args":{"eventId":"old","eventId":"ID","outcome":{"kind":"result","value":"allowed-once"}}}`, ""},
		{"empty", `{"args":{"eventId":"","clientId":"ID","outcome":{"kind":"result","value":"allowed-once"}}}`, ""},
		{"alias", `{"args":{"clientId":"ID","outcome":{"kind":"result","value":"allowed-once"}}}`, grant},
		{"web", `{"args":{"clientId":"client","eventId":"ID","outcome":{"kind":"result","value":"allowed-once"}}}`, grant},
		{"modern", `{"kind":"result","value":"allowed-once"}`, grant},
		{"question", `{"kind":"result","value":[{"selected":["x"]}]}`, `[{"selected":["x"]}]`},
		{"skip", `{"kind":"result","value":[]}`, "[]"},
		{"next", `{"kind":"next"}`, "rejected"},
		{"cancel", `{"kind":"rejected","error":{"message":"stop","details":{}}}`, "rejected"},
		{"legacy-ok", `"rpcId":"ID","result":{"ok":true,"value":{"outcome":"allowed-once"}}`, `{"outcome":"allowed-once"}`},
		{"legacy-id", `"rpcId":"old","rpcId":"ID","result":{"ok":true,"value":"allowed-once"}`, ""},
		{"legacy-flag", `"rpcId":"ID","result":{"ok":false,"ok":true,"value":"allowed-once"}`, ""},
		{"legacy-result", `"rpcId":"ID","result":{"ok":false},"result":{"ok":true,"value":"allowed-once"}`, ""},
		{"legacy-error", `"rpcId":"ID","result":{"ok":true,"error":{"message":"failed"},"value":"allowed-once"}`, "rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := mintAskID()
			ch := make(chan askResult, 1)
			f.askMu.Lock()
			f.askWaiters[id] = ch
			f.askMu.Unlock()
			defer func() { f.askMu.Lock(); delete(f.askWaiters, id); f.askMu.Unlock() }()
			path, body := "$events/result", strings.ReplaceAll(tc.body, "ID", id)
			if strings.HasPrefix(tc.name, "legacy") {
				path = "respond"
				body = `{"type":"client-response",` + body + "}"
			} else {
				if !strings.HasPrefix(body, `{"args"`) {
					body = fmt.Sprintf(`{"args":{"eventId":%q,"outcome":%s}}`, id, body)
				}
				body = `{"type":"client-request","rpcId":"rpc","method":"$events/result","payload":` + body + "}"
			}
			for range 2 {
				g.Handler(httptest.NewRecorder(), httptest.NewRequest("POST", "http://localhost/api/"+path, strings.NewReader(body)))
				got := ""
				select {
				case r := <-ch:
					got = r.Outcome
					if got == "result" {
						got = string(r.Value)
					}
				default:
				}
				if got != tc.want {
					t.Fatalf("got %q want %q", got, tc.want)
				}
				tc.want = ""
			}
		})
	}
}
