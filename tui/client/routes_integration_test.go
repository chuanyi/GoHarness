package client_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go-harness/core/agent"
	"go-harness/tui/client"
	"gocordis/cordis"
)

func TestRestoredInteractiveRoutes(t *testing.T) {
	if testing.Short() {
		t.Skip("boots real plugin trees")
	}
	home, cwd := t.TempDir(), t.TempDir()
	hits := make(chan string, 32)
	release := make(chan struct{})
	server := func(name string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Model    string
				Messages []struct{ Content any }
				Tools    []any
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) == 0 {
				t.Errorf("invalid request: %v", err)
				return
			}
			if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test"+name {
				t.Errorf("wrong path or credential for %s", name)
			}
			if len(body.Tools) > 0 {
				last := body.Messages[len(body.Messages)-1].Content
				hits <- fmt.Sprint(name, "/", body.Model, ":", last)
				if last == "hold" {
					select {
					case <-release:
					case <-time.After(10 * time.Second):
						t.Error("timed out holding first request")
					}
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		t.Cleanup(srv.Close)
		t.Setenv("OS04_"+name, "test"+name)
		return srv.URL + "/v1"
	}
	a, b := server("A"), server("B")
	var inherited, explicit string
	phase := func(name, def, other string, run func(*testing.T, *client.Store, *agent.AgentRegistry)) {
		if !t.Run(name, func(t *testing.T) {
			patch := fmt.Sprintf(`config: {provider: %s, model: shared}
    - id: llm-pi-ai
      config:
        providers:
          A: {baseURL: %s, apiKeyEnv: OS04_A, models: [{id: shared}]}
%s`, def, a, other)
			host, ctx := bootRouteTree(t, home, patch)
			reg, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			if !ok {
				t.Fatal("agents missing")
			}
			s := client.NewStore(host.Transport(), cwd)
			if err := s.Start(); err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			run(t, s, reg)
		}) {
			t.FailNow()
		}
	}
	both := fmt.Sprintf("          B: {baseURL: %s, apiKeyEnv: OS04_B, models: [{id: shared}]}", b)
	open := func(t *testing.T, s *client.Store, id, want string) {
		if id == "" {
			s.NewSession(nil)
		} else if err := s.Attach(id); err != nil {
			t.Fatal(err)
		}
		pump(t, s, "open", func() bool { return s.Conv != nil && s.Conv.Header.ID != "" && (id != "" || s.Conv.ID != inherited) })
		if got := s.ModelLabel(); got != want+"/shared" {
			t.Fatalf("display %s, want %s/shared", got, want)
		}
	}
	send := func(t *testing.T, s *client.Store, reg *agent.AgentRegistry, body string) {
		done := errPending
		s.Submit(body, "", func(err error) { done = err })
		pump(t, s, "submit", func() bool { return done != errPending })
		if done != nil {
			t.Fatal(done)
		}
		select {
		case got := <-hits:
			if want := s.ModelLabel() + ":" + body; got != want {
				t.Fatalf("HTTP %q want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no HTTP request")
		}
		ag, _ := reg.Get(s.Conv.ID)
		select {
		case <-ag.WhenIdle():
		case <-time.After(5 * time.Second):
			t.Fatal("agent busy")
		}
	}
	phase("create", "A", both, func(t *testing.T, s *client.Store, r *agent.AgentRegistry) {
		open(t, s, "", "A")
		inherited = s.Conv.ID
		send(t, s, r, "first")
		open(t, s, "", "A")
		explicit = s.Conv.ID
		if err := s.Transport().Call("session.selectModel", map[string]any{"sessionId": explicit, "provider": "B", "model": "shared", "sessionOnly": true}, nil); err != nil {
			t.Fatal(err)
		}
		pump(t, s, "override", func() bool { return s.ModelLabel() == "B/shared" })
		send(t, s, r, "override")
		if err := r.Dispose(explicit); err != nil {
			t.Fatal(err)
		}
		if err := s.Transport().Call("commands.execute", map[string]any{"agentId": explicit, "line": "/plan"}, nil); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.Get(explicit); !ok {
			t.Fatal("slash did not recreate agent")
		}
		send(t, s, r, "slash")
		open(t, s, inherited, "A")
		send(t, s, r, "isolated")
	})
	phase("changed default", "B", both, func(t *testing.T, s *client.Store, r *agent.AgentRegistry) {
		open(t, s, inherited, "B")
		// Simulate stale client state while the live server has B.
		s.SetDefaultModel(client.ModelRef{Provider: "A", Model: "shared"})
		rejected := errPending
		s.Submit("stale", "", func(err error) { rejected = err })
		pump(t, s, "stale route", func() bool { return rejected != errPending && s.ModelLabel() == "B/shared" })
		if rejected == nil || !strings.Contains(rejected.Error(), "model-changed") {
			t.Fatal(rejected)
		}
		send(t, s, r, "cold")
	})
	phase("restore override", "A", both, func(t *testing.T, s *client.Store, r *agent.AgentRegistry) {
		open(t, s, explicit, "B")
		send(t, s, r, "restored")
	})
	phase("queued before switch", "A", both, func(t *testing.T, s *client.Store, r *agent.AgentRegistry) {
		open(t, s, inherited, "A")
		submit := func(text string) {
			done := errPending
			s.Submit(text, "", func(err error) { done = err })
			pump(t, s, "queued submission", func() bool { return done != errPending })
			if done != nil {
				t.Fatal(done)
			}
		}
		submit("hold")
		select {
		case got := <-hits:
			if got != "A/shared:hold" {
				t.Fatal(got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing first request")
		}
		submit("must stay private")
		if err := s.Transport().Call("session.selectModel", map[string]any{"sessionId": inherited, "provider": "B", "model": "shared", "sessionOnly": true}, nil); err != nil {
			t.Fatal(err)
		}
		ag, _ := r.Get(inherited)
		close(release)
		select {
		case <-ag.WhenIdle():
		case <-time.After(5 * time.Second):
			t.Fatal("agent busy")
		}
		if len(hits) > 0 {
			t.Fatal("redirected queued text", <-hits)
		}
		surface, _ := json.Marshal(ag.Session().Surface())
		if strings.Contains(string(surface), "must stay private") {
			t.Fatal("rejected text entered history")
		}
	})
	for name, other := range map[string]string{"removed provider": "", "removed model": strings.Replace(both, "id: shared", "id: other", 1)} {
		phase(name, "A", other, func(t *testing.T, s *client.Store, r *agent.AgentRegistry) {
			open(t, s, explicit, "B")
			done := errPending
			s.Submit("blocked", "", func(err error) { done = err })
			pump(t, s, "reject", func() bool { return done != errPending })
			if done == nil || !strings.Contains(done.Error(), "model-unavailable") {
				t.Fatalf("unexpected result %v", done)
			}
			if len(hits) != 0 {
				t.Fatal("unexpected request", <-hits)
			}
		})
	}
}
