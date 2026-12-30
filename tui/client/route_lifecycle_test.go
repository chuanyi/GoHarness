package client_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go-harness/core/agent"
	loop "go-harness/core/agent-loop"
	"go-harness/core/session"
	reference "go-harness/core/session-reference"
	"go-harness/llm/llm"
	"go-harness/tui/client"
	"gocordis/cordis"
)

type routeBarrier struct{ entered, release chan struct{} }

func newBarrier() *routeBarrier { return &routeBarrier{make(chan struct{}), make(chan struct{})} }
func (b *routeBarrier) wait(t *testing.T) {
	t.Helper()
	select {
	case <-b.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("barrier not reached")
	}
}
func (b *routeBarrier) pause() {
	close(b.entered)
	select {
	case <-b.release:
	case <-time.After(15 * time.Second):
	}
}

type gatedReferences struct {
	*reference.Service
	gate *routeBarrier
}

func (g gatedReferences) PrepareMessages(ctx context.Context, a agent.Agent, ms []llm.Message) ([]llm.Message, error) {
	out, err := g.Service.PrepareMessages(ctx, a, ms)
	if err == nil && len(out) > len(ms) {
		g.gate.pause()
	}
	return out, err
}

// TestInteractiveLifecycle uses real RPC, the real reference resolver,
// persistence, and two independent OpenAI-compatible HTTP endpoints.
func TestInteractiveLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("real plugin trees")
	}
	const rejectedPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII="
	home, cwd := t.TempDir(), t.TempDir()
	gates := map[string]*routeBarrier{}
	for _, key := range []string{"holdSingle", "holdQueue", "holdSteer", "holdStop", "holdTool", "holdSame", "holdFile", "holdDispose"} {
		gates[key] = newBarrier()
	}
	var mu sync.Mutex
	var requests []string
	server := func(p string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var d struct {
				Model    string
				Messages []struct{ Content any }
				Tools    []any
			}
			if json.Unmarshal(raw, &d) != nil || len(d.Messages) == 0 {
				t.Error("invalid HTTP")
				return
			}
			last := fmt.Sprint(d.Messages[len(d.Messages)-1].Content)
			if r.Header.Get("Authorization") != "Bearer test"+p || r.URL.Path != "/v1/chat/completions" || d.Model != "same" {
				t.Errorf("bad route %s/%s", p, d.Model)
			}
			for _, secret := range []string{"REJECT_BODY", "REF_SECRET", "FILE_SECRET", "OLD_QUEUE", "OLD_STEER", "UPLOAD_CHANGED", rejectedPNG, "data:image/"} {
				if strings.Contains(string(raw), secret) {
					t.Errorf("%s reached %s in complete HTTP body", secret, p)
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if len(d.Tools) > 0 {
				mu.Lock()
				requests = append(requests, p+"/"+last)
				mu.Unlock()
				t.Logf("HTTP %s %s/same credential=true last=%s", r.Host, p, last)
				if last == "two" {
					n := len(d.Messages)
					if n < 2 || d.Messages[n-2].Content != "one" {
						t.Error("first steer missing from batch")
					}
				}
				if b := gates[last]; b != nil {
					b.pause()
				}
				if last == "holdTool" || last == "afterTool" {
					fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"testcall","type":"function","function":{"name":"unknown_noop","arguments":"{}"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`)
					return
				}
			}
			fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"stop"}]}

data: [DONE]

`)
		}))
		t.Cleanup(srv.Close)
		t.Setenv("ROUTE_"+p, "test"+p)
		return srv.URL + "/v1"
	}
	a, b := server("A"), server("B")
	id := ""
	for _, phase := range []string{"create", "reopen", "restart"} {
		if !t.Run(phase, func(t *testing.T) {
			def := "A"
			if phase != "create" {
				def = "B"
			}
			host, ctx := bootRouteTree(t, home, fmt.Sprintf(`config: {provider: %s, model: same}
    - id: session-reference
      disabled: true
    - id: llm-pi-ai
      config:
        providers:
          A: {baseURL: %s, apiKeyEnv: ROUTE_A, models: [{id: same}]}
          B: {baseURL: %s, apiKeyEnv: ROUTE_B, models: [{id: same}]}`, def, a, b))
			sessions, _ := cordis.GetAs[*session.Store](ctx, "sessions")
			gate := newBarrier()
			if _, err := ctx.Provide(agent.MessagePreparerService, gatedReferences{reference.New(ctx, sessions, nil, reference.Config{}), gate}, nil); err != nil {
				t.Fatal(err)
			}
			reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			s := client.NewStore(host.Transport(), cwd)
			if err := s.Start(); err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if id == "" {
				s.NewSession(nil)
			} else if err := s.Attach(id); err != nil {
				t.Fatal(err)
			}
			pump(t, s, "snapshot", func() bool { return s.Conv != nil && s.Conv.Header.ID != "" })
			id = s.Conv.ID
			rpc := func(method string, req any, out any) {
				t.Helper()
				if err := s.Transport().Call(method, req, out); err != nil {
					t.Fatal(err)
				}
			}
			pick := func(p string) {
				rpc("session.selectModel", map[string]any{"sessionId": id, "sessionOnly": true, "provider": p, "model": "same", "inheritDefault": p == ""}, nil)
				if p == "" {
					p = def
				}
				pump(t, s, "selected "+p, func() bool { return s.ModelLabel() == p+"/same" })
			}
			send := func(text, mode string) {
				t.Helper()
				before := s.ModelLabel()
				parts := []client.PromptPart{{Type: "text", Text: text}}
				if text == "REJECT_BODY" || text == "retryFile" {
					var up struct{ ReceiptID string }
					name := "resend.txt"
					if text == "REJECT_BODY" {
						name = "FILE_SECRET.txt"
						parts = append(parts, client.PromptPart{Type: "image", MediaType: "image/png", Data: rejectedPNG})
						parts[0].Text += " " + reference.FormatMention(reference.Input{SessionID: "source", Label: "REF_SECRET"})
					}
					rpc("fileUploads.upload", map[string]any{"agentId": id, "data": "YWJj", "name": name}, &up)
					parts = append(parts, client.PromptPart{Type: "file", ReceiptID: up.ReceiptID})
				}
				done := errPending
				s.SubmitContent(id, mode, func() ([]client.PromptPart, error) { return parts, nil }, func(e error) { done = e })
				pump(t, s, "ack "+text, func() bool { return done != errPending })
				if done != nil || s.ModelLabel() != before {
					t.Fatalf("submit %s %s -> %s: %v", text, before, s.ModelLabel(), done)
				}
				if g := gates[text]; g != nil {
					g.wait(t)
				}
			}
			idle := func(want ...string) {
				t.Helper()
				ag, _ := reg.Get(id)
				select {
				case <-ag.WhenIdle():
				case <-time.After(8 * time.Second):
					t.Fatal("busy")
				}
				if n := len(ag.(*loop.ReactLoopAgent).InboxSnapshot()); n != 0 {
					t.Fatalf("pending %d", n)
				}
				mu.Lock()
				got := requests
				requests = nil
				mu.Unlock()
				if fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("HTTP got %q want %q", got, want)
				}
				surface, _ := json.Marshal(ag.Session().Surface())
				for _, v := range []string{"REJECT_BODY", "REF_SECRET", "FILE_SECRET", "OLD_QUEUE", "OLD_STEER"} {
					if strings.Contains(string(surface), v) {
						t.Fatal("leaked into surface", v)
					}
				}
			}
			held := func(n int) {
				pump(t, s, "held", func() bool { return len(s.Conv.Held) == n })
				for _, m := range s.Conv.Held {
					if m.Source.RpcID == "" || m.ID == "" {
						t.Fatal("missing held identity")
					}
					t.Log("held", m.Source.RpcID, m.Source.Metadata.Provider, m.Text())
				}
			}
			if s.ModelLabel() != def+"/same" {
				t.Fatal("snapshot model", s.ModelLabel())
			}
			switch phase {
			case "create":
				send("normal", "")
				idle("A/normal")
				// Simulate an upload pending while a real selection RPC completes.
				up := newBarrier()
				done := errPending
				s.SubmitContent(id, "", func() ([]client.PromptPart, error) {
					up.pause()
					return []client.PromptPart{{Type: "text", Text: "UPLOAD_CHANGED"}}, nil
				}, func(e error) { done = e })
				up.wait(t)
				pick("B")
				close(up.release)
				pump(t, s, "stale upload", func() bool { return done != errPending })
				if done == nil || !strings.Contains(done.Error(), "model-changed") {
					t.Fatal(done)
				}
				pick("A")
				// At the old late-check window swap the live ref synchronously.
				// No blocking RPC inside Cordis's event scheduler.
				ag, _ := reg.Get(id)
				remove, err := cordis.On(ctx, session.SessionEvent, func(ev session.EventPayload) {
					if ev.SessionID == id && ev.Event.Type == "user/message" {
						ag.Selection().Set(agent.ModelSelection{Provider: "B", Model: "same"})
					}
				})
				if err != nil {
					t.Fatal(err)
				}
				send("atCommit", "")
				idle("A/atCommit")
				remove()
				if ag.Selection().Current().Provider != "B" {
					t.Fatal("late switch was not exercised")
				}
				pick("A")
				sessions.Prepare("source", session.PrepareOptions{Cwd: cwd}).Append("user/message", llm.NewUserMessage("REF_SECRET"))
				send("REJECT_BODY", "")
				gate.wait(t)
				pick("B")
				close(gate.release)
				idle()
				held(1)
				if len(s.Conv.Held[0].Content) != 3 {
					t.Fatal("lost attachment")
				}
				send("nextB", "")
				idle("B/nextB")
				if err := reg.Dispose(id); err != nil {
					t.Fatal(err)
				}
				rpc("commands.execute", map[string]any{"agentId": id, "line": "/plan"}, nil)
				send("rebuilt", "")
				idle("B/rebuilt")
				pick("A")
				pick("B")
				pick("A")
				pick("")
			case "reopen":
				held(1)
				send("afterRestart", "")
				idle("B/afterRestart")
				s.ResolveHeld(false)
				held(0)
				send("holdQueue", "")
				send("valid1", "")
				pick("A")
				send("OLD_QUEUE1", "")
				send("OLD_QUEUE2", "")
				pick("B")
				send("valid3", "")
				close(gates["holdQueue"].release)
				idle("B/holdQueue", "B/valid1", "B/valid3")
				held(2)
				send("holdSteer", "")
				send("OLD_STEER", "steer")
				pick("A")
				send("newSteer", "steer")
				send("nextTurn", "")
				close(gates["holdSteer"].release)
				idle("B/holdSteer", "A/newSteer", "A/nextTurn")
				held(3)
				send("holdSingle", "")
				send("single", "steer")
				close(gates["holdSingle"].release)
				idle("A/holdSingle", "A/single")
				send("holdSame", "")
				send("one", "steer")
				send("two", "steer")
				send("q1", "")
				send("q2", "")
				send("q3", "")
				close(gates["holdSame"].release)
				idle("A/holdSame", "A/two", "A/q1", "A/q2", "A/q3")
				for n := 2; n >= 0; n-- {
					s.ResolveHeld(false)
					held(n)
				}
				send("holdTool", "")
				pick("B")
				close(gates["holdTool"].release)
				idle("A/holdTool")
				ag, _ := reg.Get(id)
				log, _ := json.Marshal(ag.Session().Events())
				if !strings.Contains(string(log), "工具可能已执行") || !strings.Contains(string(log), "tool/result") {
					t.Fatal("no tool warning/result")
				}
				// Also move the selection at the exact tool/result boundary.
				pick("A")
				remove, err := cordis.On(ctx, session.SessionEvent, func(ev session.EventPayload) {
					if ev.SessionID == id && ev.Event.Type == "tool/result" {
						ag.Selection().Set(agent.ModelSelection{Provider: "B", Model: "same"})
					}
				})
				if err != nil {
					t.Fatal(err)
				}
				send("afterTool", "")
				idle("A/afterTool")
				remove()
				if ag.Selection().Current().Provider != "B" {
					t.Fatal("tool/result not reached")
				}
				pick("B")
				send("holdFile", "")
				send("retryFile", "")
				pick("A")
				close(gates["holdFile"].release)
				idle("B/holdFile")
				held(1)
				pick("")
			case "restart":
				held(1)
				original := s.Conv.Held[0]
				if original.Text() != "retryFile" || len(original.Content) != 2 {
					t.Fatal(original)
				}
				s.ResolveHeld(true)
				held(0)
				pump(t, s, "retry response", func() bool {
					return !s.Conv.Running && lastOf(s, client.ItemUser) != nil && strings.Contains(lastOf(s, client.ItemUser).Text, "retryFile")
				})
				ag, _ := reg.Get(id)
				<-ag.WhenIdle()
				mu.Lock()
				got := requests
				requests = nil
				mu.Unlock()
				if len(got) != 1 || !strings.HasPrefix(got[0], "B/") || !strings.Contains(got[0], "retryFile") {
					t.Fatal("bad retry", got)
				}
				count := 0
				for _, m := range ag.Session().Surface() {
					if m.Source.RpcID == original.Source.RpcID {
						count++
						if len(m.Content) != 2 {
							t.Fatal("retry lost file")
						}
					}
				}
				if count != 1 {
					t.Fatal("retry count", count)
				}
				send("holdStop", "")
				send("parked", "")
				rpc("session.cancel", map[string]string{"sessionId": id}, nil)
				close(gates["holdStop"].release)
				<-ag.WhenIdle()
				if len(ag.(*loop.ReactLoopAgent).InboxSnapshot()) != 1 {
					t.Fatal("stop did not park queue")
				}
				pump(t, s, "parked", func() bool { return s.Conv.QueueHead != "" && !s.Conv.Running })
				s.ResumeQueue()
				pump(t, s, "resumed", func() bool { return s.Conv.QueueHead == "" && lastOf(s, client.ItemUser).Text == "parked" })
				idle("B/holdStop", "B/parked")
				send("holdDispose", "")
				send("released", "")
				if err := reg.Dispose(id); err != nil {
					t.Fatal(err)
				}
				close(gates["holdDispose"].release)
				<-ag.WhenIdle()
				held(1)
				if s.Conv.Held[0].Text() != "released" {
					t.Fatal(s.Conv.Held)
				}
				duplicate := map[string]any{"sessionId": id, "requestId": s.Conv.Held[0].Source.RpcID, "content": []client.PromptPart{{Type: "text", Text: "duplicate"}}, "expectedRoute": s.Conv.Model}
				if err := s.Transport().Call("session.prompt", duplicate, nil); err == nil {
					t.Fatal("duplicate accepted after rebuild")
				}
				s.ResolveHeld(true)
				held(0)
				pump(t, s, "retry after dispose", func() bool { return lastOf(s, client.ItemUser).Text == "released" })
				idle("B/holdDispose", "B/released")
				live, _ := reg.Get(id)
				auditRouteEvents(t, live.Session())
			}
		}) {
			t.FailNow()
		}
	}
}

// Correlate durable splices across all three boots with the final surface.
// Only the three explicitly discarded queue items and the rejected reference
// must have no committed user message. Steers may share an HTTP request.
func auditRouteEvents(t *testing.T, s *session.Session) {
	t.Helper()
	seen := map[string]string{}
	counts := map[string]int{}
	for _, ev := range s.Events() {
		if ev.Type != loop.InboxSplicedEvent {
			continue
		}
		data, err := json.Marshal(ev.Data)
		var sp loop.InboxSplice
		if err != nil || json.Unmarshal(data, &sp) != nil {
			t.Fatal("invalid inbox event")
		}
		for _, m := range sp.Inserted {
			id := m.Source.RpcID
			if id == "" || len(m.Content) == 0 {
				t.Fatal("missing prompt identity")
			}
			text := m.Content[0].Text
			if prev := seen[id]; prev != "" && prev != text {
				t.Fatalf("id %s reused", id)
			}
			seen[id] = text
			t.Logf("splice %s %s/same %s %s", id, m.Source.Metadata["expectedProvider"], sp.Target, text)
		}
	}
	for _, m := range s.Surface() {
		if id := m.Source.RpcID; id != "" {
			counts[id]++
		}
	}
	for id, text := range seen {
		want := 1
		if strings.HasPrefix(text, "OLD_") || strings.HasPrefix(text, "REJECT_BODY") {
			want = 0
		}
		if counts[id] != want {
			t.Errorf("%s %s surface=%d want=%d", id, text, counts[id], want)
		}
	}
}
