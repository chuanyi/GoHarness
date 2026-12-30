package main

import (
	"bytes"
	"compress/gzip"
	"strings"
	"testing"
)

// sessionLog is a header line far longer than bufio's 4KB buffer, then
// two events — the shape of a real session log whose system prompt makes
// the first lines huge.
func sessionLog() string {
	return `{"version":0,"id":"s1","note":"` + strings.Repeat("x", 9000) + `"}` + "\n" +
		`{"seq":0,"type":"permission/preset"}` + "\n" +
		`{"seq":1,"type":"subagent/descriptor"}` + "\n"
}

// Regression: after peeking for the gzip magic the plain path read the
// unbuffered stream, so the header and seq 0..n vanished from the dump.
func TestDumpKeepsTheBeginningOfAPlainLog(t *testing.T) {
	var out bytes.Buffer
	if err := dump(strings.NewReader(sessionLog()), "", &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != sessionLog() {
		t.Fatalf("dump lost data: got %d bytes, want %d; head %q", out.Len(), len(sessionLog()), out.String()[:min(80, out.Len())])
	}
}

func TestDumpReadsGzipWrappedLogsAndFilters(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(sessionLog()))
	_ = zw.Close()
	var out bytes.Buffer
	if err := dump(&gz, `"seq":`, &out); err != nil {
		t.Fatal(err)
	}
	want := `{"seq":0,"type":"permission/preset"}` + "\n" + `{"seq":1,"type":"subagent/descriptor"}` + "\n"
	if out.String() != want {
		t.Fatalf("got %q", out.String())
	}
}
