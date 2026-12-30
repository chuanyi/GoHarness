package acphost

import (
	"encoding/json"
	"testing"
	"time"

	"go-harness/tui/client"
)

// An approval ask can overtake the follow stream: waitCall holds it until
// the tool call is folded, then hands out its arguments.
func TestWaitCallWaitsForTheFollowStream(t *testing.T) {
	s := newSession(&Server{}, "s1", false)
	got := make(chan toolInfo, 1)
	go func() { got <- s.waitCall("call_1", 5*time.Second) }()
	time.Sleep(100 * time.Millisecond)
	data, _ := json.Marshal(map[string]any{"message": client.Message{Role: "assistant", Content: []client.Block{
		{Type: "tool-call", ID: "call_1", Name: "bash", Arguments: `{"command":"ls"}`}}}})
	s.mu.Lock()
	s.track(client.Event{Seq: 1, Type: "assistant/message", Data: data})
	s.mu.Unlock()
	select {
	case info := <-got:
		if info.name != "bash" || info.args != `{"command":"ls"}` {
			t.Fatalf("info = %+v", info)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitCall did not wake when the call arrived")
	}
	start := time.Now()
	if info := s.waitCall("call_unknown", 200*time.Millisecond); info.name != "" || time.Since(start) < 150*time.Millisecond {
		t.Fatalf("unknown call: %+v after %s", info, time.Since(start))
	}
}
