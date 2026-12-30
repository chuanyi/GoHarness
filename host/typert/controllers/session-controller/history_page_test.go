package sessioncontroller

// Regression for the restored-session collapse: opening a session after a
// backend restart rendered only the trailing assistant/message.
//
// The client opens with maxMessages=50 (PAGE_MESSAGES). The old window
// took the last 50 LOG EVENTS, but one assistant turn emits ~150 events
// (request/header, step/start, assistant/chunk×N, step/end, turn/end), so
// the window never reached back to the user's prompt at seq 4.
//
// The shape below mirrors a real captured log
// (~/.go-harness/sessions/web-*.jsonl.zst): 159 events, exactly two
// messages — user at seq 4, assistant at seq 156.

import (
	"testing"

	"go-harness/core/session"
)

// realisticLog builds a one-turn log with `chunks` filler chunk events
// between the user prompt and the assistant reply.
func realisticLog(chunks int) []session.Event {
	var events []session.Event
	add := func(typ string, op session.SurfaceOp) {
		events = append(events, session.Event{Seq: int64(len(events)), Type: typ, SurfaceOp: op})
	}
	add("permission/preset", session.SurfaceOp{})
	add("sandbox/mode", session.SurfaceOp{})
	add("approval/policy", session.SurfaceOp{})
	add("turn/start", session.SurfaceOp{})
	add("user/message", session.SurfaceOp{Append: true})
	add("session/title", session.SurfaceOp{})
	add("step/start", session.SurfaceOp{})
	add("request/header", session.SurfaceOp{})
	for range chunks {
		add("assistant/chunk", session.SurfaceOp{})
	}
	add("assistant/message", session.SurfaceOp{Append: true})
	add("step/end", session.SurfaceOp{})
	add("turn/end", session.SurfaceOp{})
	return events
}

func hasType(events []session.Event, typ string) bool {
	for _, ev := range events {
		if ev.Type == typ {
			return true
		}
	}
	return false
}

// TestPaginate_KeepsUserPromptAcrossLongTurn is the bug itself: a single
// turn longer than maxMessages must not push the user's prompt out of the
// page. maxMessages counts messages, not events.
func TestPaginate_KeepsUserPromptAcrossLongTurn(t *testing.T) {
	events := realisticLog(148) // 159 events total, like the captured log
	if len(events) != 159 {
		t.Fatalf("fixture drifted: %d events", len(events))
	}
	window, hasMore := paginateByMessages(events, -1, 50, int64(len(events))-1, nil)

	if !hasType(window, "user/message") {
		t.Fatalf("user/message dropped from a %d-event window (the restored-session bug)", len(window))
	}
	if !hasType(window, "assistant/message") {
		t.Fatal("assistant/message missing")
	}
	if len(window) != len(events) {
		t.Fatalf("window = %d events, want the whole %d-event log (only 2 messages, budget 50)", len(window), len(events))
	}
	if hasMore {
		t.Fatal("hasMore = true, but the whole log fits in the budget")
	}
}

// TestPaginate_CountsMessagesNotEvents pins the budget unit.
func TestPaginate_CountsMessagesNotEvents(t *testing.T) {
	var events []session.Event
	add := func(typ string, op session.SurfaceOp) {
		events = append(events, session.Event{Seq: int64(len(events)), Type: typ, SurfaceOp: op})
	}
	// 6 messages, each padded with 10 non-message events.
	for range 3 {
		add("user/message", session.SurfaceOp{Append: true})
		for range 10 {
			add("assistant/chunk", session.SurfaceOp{})
		}
		add("assistant/message", session.SurfaceOp{Append: true})
		for range 10 {
			add("assistant/chunk", session.SurfaceOp{})
		}
	}
	// Budget of 2 messages: the window starts at the second-to-last
	// message and older events remain.
	window, hasMore := paginateByMessages(events, -1, 2, int64(len(events))-1, nil)
	count := 0
	for _, ev := range window {
		if paginationMessageTypes[ev.Type] && ev.SurfaceOp.Append {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("window holds %d messages, want 2", count)
	}
	if !hasMore {
		t.Fatal("hasMore = false, but 4 older messages were cut")
	}
}

// TestPaginate_ReplacementCarriesItsSources pins that the window cuts at
// the group head, so a replacement never ships without the entries it
// shadows.
func TestPaginate_ReplacementCarriesItsSources(t *testing.T) {
	events := []session.Event{
		{Seq: 0, Type: "user/message", SurfaceOp: session.SurfaceOp{Append: true}},
		{Seq: 1, Type: "assistant/chunk"},
		{Seq: 2, Type: "assistant/message", SurfaceOp: session.SurfaceOp{Append: true}},
		{Seq: 3, Type: "turn/end"},
		{Seq: 4, Type: "assistant/message",
			SurfaceOp:       session.SurfaceOp{Append: true},
			SourceEventSeqs: []int64{0, 2}},
	}
	window, _ := paginateByMessages(events, -1, 1, 4, nil)
	if window[0].Seq != 0 {
		t.Fatalf("window starts at seq %d, want 0 (group head from sourceEventSeqs)", window[0].Seq)
	}
}

// TestPaginate_BeforeSeqPrepend pins the older-page path the client uses
// when the user scrolls up.
func TestPaginate_BeforeSeqPrepend(t *testing.T) {
	events := realisticLog(20)
	last := int64(len(events)) - 1
	// Everything strictly before the assistant/message group.
	window, _ := paginateByMessages(events, 4, 50, last, nil)
	if hasType(window, "user/message") {
		t.Fatal("beforeSeq=4 must exclude seq 4 itself")
	}
	if len(window) != 4 {
		t.Fatalf("window = %d events, want 4 (seq 0..3)", len(window))
	}
}

// turnsLog builds n two-message turns.
func turnsLog(n int) []session.Event {
	var events []session.Event
	add := func(typ string, op session.SurfaceOp) {
		events = append(events, session.Event{Seq: int64(len(events)), Type: typ, SurfaceOp: op})
	}
	for range n {
		add("turn/start", session.SurfaceOp{})
		add("user/message", session.SurfaceOp{Append: true})
		add("assistant/message", session.SurfaceOp{Append: true})
		add("turn/end", session.SurfaceOp{})
	}
	return events
}

// TestPaginate_TurnWindowCutsAtTurnStart pins dsh paginate's turnWindow:
// once the page holds minMessages and minTurns, it is cut at the
// turn/start that satisfied both (the page opens on a turn boundary).
func TestPaginate_TurnWindowCutsAtTurnStart(t *testing.T) {
	events := turnsLog(4) // 16 events, 8 messages
	last := int64(len(events)) - 1
	window, hasMore := paginateByMessages(events, -1, 500, last, &turnWindow{MinMessages: 3, MinTurns: 2})
	if !hasMore || len(window) != 8 || window[0].Type != "turn/start" || window[0].Seq != 8 {
		t.Fatalf("turnWindow page = %d events from seq %d (hasMore=%v), want the last two turns", len(window), window[0].Seq, hasMore)
	}
	// Without it the 500-message budget returns the whole log.
	if window, hasMore := paginateByMessages(events, -1, 500, last, nil); hasMore || len(window) != 16 {
		t.Fatalf("no turnWindow: %d events hasMore=%v", len(window), hasMore)
	}
	// A prepend page (beforeSeq) windows the older turns the same way.
	window, hasMore = paginateByMessages(events, 8, 500, last, &turnWindow{MinMessages: 3, MinTurns: 2})
	if hasMore || window[0].Seq != 0 || window[len(window)-1].Seq != 7 {
		t.Fatalf("prepend page = seq %d..%d", window[0].Seq, window[len(window)-1].Seq)
	}
}

func TestValidateTurnWindow(t *testing.T) {
	cases := []struct {
		max  int
		tw   *turnWindow
		want string
	}{
		{500, nil, ""},
		{500, &turnWindow{MinMessages: 40, MinTurns: 2}, ""},
		{50, &turnWindow{MinMessages: 60, MinTurns: 2}, "turnWindow.minMessages must be a positive safe integer no greater than maxMessages"},
		{500, &turnWindow{MinMessages: 0, MinTurns: 2}, "turnWindow.minMessages must be a positive safe integer no greater than maxMessages"},
		{500, &turnWindow{MinMessages: 4, MinTurns: 0}, "turnWindow.minTurns must be a positive safe integer"},
	}
	for _, c := range cases {
		if got := validateTurnWindow(c.max, c.tw); got != c.want {
			t.Errorf("validate(%d, %+v) = %q, want %q", c.max, c.tw, got, c.want)
		}
	}
}
