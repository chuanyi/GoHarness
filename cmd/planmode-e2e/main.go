// planmode-e2e simulates the dsh web-frontend's wire interactions
// for the user-questions / plan-mode flow, without a browser.
//
// Usage:
//
//	planmode-e2e --addr http://127.0.0.1:3080 --line "/plan e2e" \
//	               --prompt "请在 plan 模式下设计 RBAC"
//
// What it does (mirrors the dsh web-frontend's flow per
// packages/api/gateway/tests/gateway-stream.host.spec.ts:1104-1140):
//
//  1. POST /api/session.create
//  2. open a /api/remote.mux $events stream (server-push frames)
//  3. start a goroutine that listens for {type:"ask", event:
//     "user-questions/request"} and POSTs the matching answer to
//     /api/$events/result (HTTP RPC, NOT a stream — that's the
//     dsh client-connection's answerer path)
//  4. POST /api/commands.execute {line:"/plan <task>"} to trigger
//     plan-mode
//  5. POST /api/session.prompt to drive the LLM to call
//     exit_plan_mode
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

func main() {
	addr := flag.String("addr", "http://127.0.0.1:3080", "go-harness base URL")
	planLine := flag.String("line", "/plan e2e sanity check", "slash line passed to commands.execute")
	flagAgent := flag.String("agent", "", "session id; if empty, a fresh session is created")
	prompt := flag.String("prompt", "请在 plan 模式下设计 RBAC,然后调 exit_plan_mode", "user message after the slash command")
	approve := flag.Bool("approve", true, "auto-approve the plan-review card")
	waitSec := flag.Int("wait", 15, "seconds to keep the streams open after the prompt")
	flag.Parse()

	agentID := *flagAgent
	if agentID == "" {
		agentID = createSession(*addr)
		fmt.Printf("[e2e] created session %s\n", agentID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*waitSec+30)*time.Second)
	defer cancel()

	eventsURL := strings.ReplaceAll(strings.TrimRight(*addr, "/")+"/api/remote.mux?endpoint="+url.QueryEscape("$events"), "http://", "ws://")
	events := dialMux(ctx, eventsURL, "$events")
	if events == nil {
		die("dial $events: empty conn")
	}
	defer func() { _ = events.Close() }()
	fmt.Printf("[e2e] connected to $events\n")

	wg := sync.WaitGroup{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		readEvents(ctx, events, *addr, *approve, agentID)
	}()

	out, err := rpc(ctx, *addr, "commands.execute", map[string]any{
		"args": map[string]any{
			"agentId": agentID,
			"line":    *planLine,
			"images":  []any{},
		},
	})
	if err != nil {
		die("commands.execute: %v", err)
	}
	printResult("commands.execute", out)

	if *prompt != "" {
		out, err := rpc(ctx, *addr, "session.prompt", map[string]any{
			"args": map[string]any{
				"sessionId": agentID,
				"requestId": "r-" + randHex(8),
				"content":   []map[string]any{{"type": "text", "text": *prompt}},
			},
		})
		if err != nil {
			fmt.Printf("[e2e] session.prompt: %v (may be expected for mock LLMs)\n", err)
		} else {
			printResult("session.prompt", out)
		}
	}

	select {
	case <-ctx.Done():
	case <-time.After(time.Duration(*waitSec) * time.Second):
	}
	cancel()
	wg.Wait()
}

func readEvents(ctx context.Context, conn *websocket.Conn, addr string, approve bool, agentID string) {
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			fmt.Printf("[e2e] $events read end: %v\n", err)
			return
		}
		var frame map[string]any
		if err := json.Unmarshal(data, &frame); err != nil {
			fmt.Printf("[e2e] non-JSON frame: %s\n", string(data))
			continue
		}
		kind, _ := frame["type"].(string)
		switch kind {
		case "ready":
			fmt.Printf("[e2e] $events ready: clientId=%v\n", frame["clientId"])
		case "item":
			value, _ := frame["value"].(map[string]any)
			handleItem(ctx, value, addr, approve, agentID)
		case "end":
			fmt.Printf("[e2e] $events ended\n")
			return
		default:
			fmt.Printf("[e2e] $events frame type=%s value=%v\n", kind, frame)
		}
	}
}

func handleItem(ctx context.Context, value map[string]any, addr string, approve bool, agentID string) {
	if value == nil {
		return
	}
	typ, _ := value["type"].(string)
	switch typ {
	case "ask":
		eventName, _ := value["event"].(string)
		eventID, _ := value["eventId"].(string)
		fmt.Printf("[e2e] ASK event=%s eventId=%s\n", eventName, eventID)
		if v, ok := value["request"]; ok {
			fmt.Printf("[e2e]   request: %v\n", v)
		}
		if eventName != "user-questions/request" {
			fmt.Printf("[e2e]   (skipping non-matching event %q)\n", eventName)
			return
		}
		if !approve {
			return
		}
		ans := map[string]any{
			"answers": []map[string]any{
				{"id": "plan-review", "selected": []string{"Approve"}},
			},
		}
		ansJSON, _ := json.Marshal(ans)
		outcome := map[string]any{
			"kind":  "result",
			"value": json.RawMessage(ansJSON),
		}
		outcomeJSON, _ := json.Marshal(outcome)
		// dsh gateway-stream spec: HTTP POST /api/$events/result
		// with a client-request envelope.
		body := map[string]any{
			"type":   "client-request",
			"rpcId":  "remote-event-result-" + randHex(6),
			"method": "$events/result",
			"payload": map[string]any{
				"args": map[string]any{
					"clientId": agentID,
					"eventId":  eventID,
					"outcome":  json.RawMessage(outcomeJSON),
				},
			},
		}
		bodyJSON, _ := json.Marshal(body)
		fmt.Printf("[e2e] POST /api/$events/result: %s\n", string(bodyJSON))
		resp, err := httpPost(ctx, addr, "/api/$events/result", bodyJSON)
		if err != nil {
			fmt.Printf("[e2e] $events/result POST error: %v\n", err)
		} else {
			fmt.Printf("[e2e] $events/result response: %s\n", string(resp))
		}
	case "emit":
		fmt.Printf("[e2e] $events emit: %v\n", value)
	case "error":
		fmt.Printf("[e2e] $events error: %v\n", value)
	default:
		fmt.Printf("[e2e] $events item type=%s value=%v\n", typ, value)
	}
}

func dialMux(ctx context.Context, u, label string) *websocket.Conn {
	hdr := http.Header{}
	hdr.Set("Sec-WebSocket-Protocol", "dsh.remote.mux.v1")
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, u, hdr)
	if err != nil {
		if resp != nil {
			body, _ := io.ReadAll(resp.Body)
			die("dial %s: %v (status=%d body=%s)", label, err, resp.StatusCode, string(body))
		}
		die("dial %s: %v", label, err)
	}
	return conn
}

func createSession(addr string) string {
	body := []byte(`{"type":"client-request","rpcId":"r1","method":"session.create","payload":{}}`)
	resp, err := httpPost(context.Background(), addr, "/api/session.create", body)
	if err != nil {
		die("session.create: %v", err)
	}
	var env struct {
		Result struct {
			Value struct {
				SessionID string `json:"sessionId"`
			} `json:"value"`
		} `json:"result"`
	}
	_ = json.Unmarshal(resp, &env)
	if env.Result.Value.SessionID == "" {
		die("session.create returned no sessionId: %s", string(resp))
	}
	return env.Result.Value.SessionID
}

func rpc(ctx context.Context, addr, method string, payload map[string]any) ([]byte, error) {
	body, _ := json.Marshal(map[string]any{
		"type":    "client-request",
		"rpcId":   "r-" + randHex(8),
		"method":  method,
		"payload": payload,
	})
	return httpPost(ctx, addr, "/api/"+method, body)
}

func httpPost(ctx context.Context, addr, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return io.ReadAll(resp.Body)
}

func printResult(label string, raw []byte) {
	var env struct {
		Type   string `json:"type"`
		RpcID  string `json:"rpcId"`
		Result struct {
			OK    bool            `json:"ok"`
			Value json.RawMessage `json:"value"`
			Error json.RawMessage `json:"error"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		fmt.Printf("[e2e] %s: %s\n", label, string(raw))
		return
	}
	if env.Result.OK {
		fmt.Printf("[e2e] %s ok=true value=%s\n", label, string(env.Result.Value))
	} else {
		fmt.Printf("[e2e] %s ok=false error=%s\n", label, string(env.Result.Error))
	}
}

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[e2e] "+format+"\n", args...)
	os.Exit(1)
}

var (
	rngState uint64
	rngMu    sync.Mutex
)

func randHex(n int) string {
	const hex = "0123456789abcdef"
	rngMu.Lock()
	defer rngMu.Unlock()
	out := make([]byte, n)
	for i := 0; i < n; i++ {
		rngState = rngState*1664525 + 1013904223
		out[i] = hex[rngState>>24&0xf]
	}
	return string(out)
}
