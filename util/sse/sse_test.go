package sse

import (
	"errors"
	"strings"
	"testing"
)

var errStop = errors.New("stop")

func parseAll(t *testing.T, input string) []Event {
	t.Helper()
	var events []Event
	if err := Parse(strings.NewReader(input), func(e Event) error {
		events = append(events, e)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return events
}

func TestSingleDataEvent(t *testing.T) {
	events := parseAll(t, "data: {\"a\":1}\n\n")
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if events[0].Data != `{"a":1}` {
		t.Fatalf("data = %q", events[0].Data)
	}
}

func TestCRLFAndMultiLineData(t *testing.T) {
	// OpenAI-style stream: CRLF separators, multi-line data, [DONE] passthrough.
	input := "data: {\"choices\":[\r\n" +
		"data: {\"delta\":{\"content\":\"hi\"}}]}\r\n" +
		"\r\n" +
		"data: [DONE]\r\n\r\n"
	events := parseAll(t, input)
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	if events[0].Data != "{\"choices\":[\n{\"delta\":{\"content\":\"hi\"}}]}" {
		t.Fatalf("multi-line data join wrong: %q", events[0].Data)
	}
	if events[1].Data != "[DONE]" {
		t.Fatalf("second event = %q", events[1].Data)
	}
}

func TestCommentAndFields(t *testing.T) {
	input := ": keep-alive\n\nevent: message\nid: 42\nretry: 1000\ndata: hello\n\n"
	events := parseAll(t, input)
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	e := events[0]
	if e.Event != "message" || e.ID != "42" || e.Retry != 1000 || e.Data != "hello" {
		t.Fatalf("fields wrong: %+v", e)
	}
}

func TestEmptyDataIsDropped(t *testing.T) {
	// Frames with no fields at all (double blank line) produce no event.
	events := parseAll(t, "\n\ndata: x\n\n")
	if len(events) != 1 || events[0].Data != "x" {
		t.Fatalf("got %+v", events)
	}
}

func TestEmitErrorStopsScan(t *testing.T) {
	stop := false
	err := Parse(strings.NewReader("data: a\n\ndata: b\n\n"), func(e Event) error {
		if stop {
			t.Fatal("emit called after error")
		}
		stop = true
		return errStop
	})
	if err != errStop {
		t.Fatalf("err = %v, want errStop", err)
	}
}
