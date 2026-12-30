package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestStdioTransport_HelloWorld is an end-to-end smoke test: spawn a
// stdio child that echoes each input line back, then verify Send/Recv
// round-trip a JSON-RPC message.
//
// The test binary itself provides an unbuffered echo on all platforms.
// Windows more may wait for a full screen or stdin EOF before echoing.
func TestStdioTransport_HelloWorld(t *testing.T) {
	cmd, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestStdioTransport_EchoProcess$"}
	env := map[string]string{"GOHARNESS_MCP_TEST_ECHO": "1"}
	tr, err := NewStdioTransport(cmd, args, env, "")
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	defer tr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	msg := json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if err = tr.Send(ctx, msg); err != nil {
		t.Fatalf("send: %v", err)
	}
	got, err := tr.Recv(ctx)
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	// We expect the same JSON bytes back.
	if string(got) != string(msg) {
		t.Fatalf("round-trip: got %q want %q", string(got), string(msg))
	}
}

func TestStdioTransport_EchoProcess(t *testing.T) {
	if os.Getenv("GOHARNESS_MCP_TEST_ECHO") != "1" {
		return
	}
	if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// TestStdioTransport_CloseIsIdempotent confirms Close can be called
// multiple times without panicking or returning errors after the first
// success (the supervisor calls Close from multiple dispose paths).
func TestStdioTransport_CloseIsIdempotent(t *testing.T) {
	var cmd string
	var args []string
	if runtime.GOOS == "windows" {
		cmd = "cmd.exe"
		args = []string{"/c", "more"}
	} else {
		cmd = "/bin/cat"
	}
	tr, err := NewStdioTransport(cmd, args, nil, "")
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

// TestStdioTransport_SendAfterClose rejects writes after close.
func TestStdioTransport_SendAfterClose(t *testing.T) {
	var cmd string
	var args []string
	if runtime.GOOS == "windows" {
		cmd = "cmd.exe"
		args = []string{"/c", "more"}
	} else {
		cmd = "/bin/cat"
	}
	tr, err := NewStdioTransport(cmd, args, nil, "")
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	_ = tr.Close()
	if err := tr.Send(context.Background(), json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected send-after-close to error")
	}
}

// TestStdioTransport_MissingCommand rejects empty command (avoids
// confusing exec.Command errors at spawn time).
func TestStdioTransport_MissingCommand(t *testing.T) {
	_, err := NewStdioTransport("", nil, nil, "")
	if err == nil {
		t.Fatal("expected error for empty command")
	}
}

// TestHTTPTransport_RecvHasNoIdleTimeout: Recv waits as long as its ctx
// allows (a Recv error makes the readLoop abandon the generation, so an
// idle timeout lost the reply of the next request: the server ran the
// tool, the caller timed out), and Close ends it with io.EOF instead of
// handing out nil messages from the closed channel.
func TestHTTPTransport_RecvHasNoIdleTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":7,"result":{}}`))
	}))
	defer srv.Close()
	tr, err := NewStreamableHTTPTransport(srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		_, err := tr.Recv(ctx)
		got <- err
	}()
	if err := <-got; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("idle Recv ended with %v, want the caller's deadline", err)
	}
	// After the idle wait a request still round-trips.
	if err := tr.Send(context.Background(), json.RawMessage(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	msg, err := tr.Recv(context.Background())
	if err != nil || !strings.Contains(string(msg), `"id":7`) {
		t.Fatalf("reply = %s, %v", msg, err)
	}
	go func() {
		_, err := tr.Recv(context.Background())
		got <- err
	}()
	time.Sleep(100 * time.Millisecond)
	_ = tr.Close()
	select {
	case err := <-got:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("Recv after Close = %v, want io.EOF", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not end a waiting Recv")
	}
}
