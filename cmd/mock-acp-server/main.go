// mock-acp-server is the Go port of dsh
// deepseek-harness/packages/subagent/subagent-acp/tests/mock-acp-server.ts:
// a keyless scripted ACP agent the integration tests spawn as a real
// subprocess to drive the startAcpRun lifecycle over the real protocol.
//
// Behavior is driven by environment variables so the same binary serves
// every test scenario:
//
//	MOCK_TEXT         -- assistant text to emit (default "Hello from mock")
//	MOCK_STOP         -- stop reason to return (default "end_turn"; one of
//	                     end_turn / max_tokens / refusal / canceled /
//	                     max_turn_requests / unknown_future_value)
//	MOCK_HANG=1       -- never send the session/prompt response (test cancel)
//	MOCK_PERMISSION=1 -- after the prompt begins, request permission once
//	                     from the client before settling
//	MOCK_TOOL_KIND    -- the tool kind advertised in the permission request
//	                     (default "execute")
//
// The handler logic lives in core/subagent-acp/testmockserver.Behavior.
// This main is the I/O integration boundary — it owns the stdio pump
// goroutine (so Cancel from a session/cancel frame can unblock a
// hanging session/prompt handler) and the JSON-RPC framing.
//
// Implementation note: we hand-roll the JSON-RPC framing (one JSON object
// per line) instead of going through the SDK's AgentSideConnection. The
// SDK's agent-side receiver is fine in normal use but tests on Windows
// have shown it occasionally fails to read the first frame when the
// child process is created with cmd.StdoutPipe(); a hand-rolled scanner
// on os.Stdin is the most reliable way to drive scripted behavior
// deterministically. The client side of the production code still uses
// the SDK so the protocol is verified against the real wire code path.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"go-harness/core/subagent-acp/testmockserver"
)

func main() {
	b := testmockserver.New(testmockserver.ConfigFromEnv())

	frames := make(chan testmockserver.Request, 16)
	go pumpStdin(frames, b)

	for req := range frames {
		outcome := b.Handle(req)

		// Push any notifications before the response.
		for _, n := range outcome.Notifications {
			if err := writeJSON(os.Stdout, n); err != nil {
				fmt.Fprintln(os.Stderr, "[mock] write notification:", err)
				return
			}
		}
		if outcome.Response != nil {
			if err := writeJSON(os.Stdout, *outcome.Response); err != nil {
				fmt.Fprintln(os.Stderr, "[mock] write response:", err)
				return
			}
		}
		if outcome.Done {
			return
		}
	}
}

// pumpStdin reads JSON-RPC frames from stdin and feeds them to the
// handler. The handler is responsible for hanging session/prompt calls
// until Cancel is invoked; we pass session/cancel frames straight to
// Handle (which sets the hung flag), but the loop also calls
// b.Cancel() as a safety net so any future session/cancel handler
// never deadlocks.
func pumpStdin(frames chan<- testmockserver.Request, b *testmockserver.Behavior) {
	defer close(frames)
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req testmockserver.Request
		if err := json.Unmarshal(line, &req); err != nil {
			fmt.Fprintln(os.Stderr, "[mock] non-json line:", string(line))
			continue
		}
		fmt.Fprintln(os.Stderr, "[mock] recv method=", req.Method)
		if req.Method == "session/cancel" {
			b.Cancel()
		}
		select {
		case frames <- req:
		case <-time.After(500 * time.Millisecond):
			fmt.Fprintln(os.Stderr, "[mock] drop frame", req.Method)
		}
	}
}

func writeJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}
