package client_test

import (
	"strings"
	"testing"
	"time"

	"go-harness/tui/client"
)

// The WS transport (-attach) drives the same flows over the browser's
// wire: HTTP RPC envelopes + /api/remote.mux streams + $events.
func TestWSTransportTurnAndApproval(t *testing.T) {
	bootTUITree(t)
	srv := lastServer
	if srv == nil {
		t.Fatal("webServer not provided")
	}
	select {
	case <-srv.Ready():
	case <-time.After(10 * time.Second):
		t.Fatal("web server not ready")
	}
	ws, err := client.DialWS(srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ws.Close)

	s := client.NewStore(ws, t.TempDir())
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.NewSession(nil)
	pump(t, s, "snapshot over ws", func() bool { return s.Conv != nil && s.Conv.Header.ID != "" })

	s.Prompt("你好")
	pump(t, s, "reply over ws", func() bool {
		a := lastOf(s, client.ItemAssistant)
		return a != nil && strings.Contains(a.Text, "我收到了：你好") && !s.Conv.Running
	})

	s.Prompt("执行")
	pump(t, s, "approval over $events", func() bool { return s.CurrentAsk() != nil })
	s.AnswerApproval(s.CurrentAsk(), client.ApprovalReject)
	pump(t, s, "denied over $events/result", func() bool {
		tool := lastOf(s, client.ItemTool)
		return tool != nil && tool.Tool.Status == client.ToolFailed && !s.Conv.Running
	})

	s.Execute("/plan")
	pump(t, s, "projection push over ws", func() bool { return s.Conv.Plan.Active })
}
