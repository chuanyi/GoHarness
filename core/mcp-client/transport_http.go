package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// httpTransport implements the MCP Streamable HTTP client transport
// (spec 2025-06-18 §"Streamable HTTP"). It is intentionally minimal:
//
//   - POST / endpoint with Content-Type: application/json and
//     Accept: application/json, text/event-stream
//   - One JSON-RPC response per request (we don't handle server-pushed
//     notifications over the GET stream yet — Step 4 may extend this
//     if the use case emerges; for the model-facing tool bridge, the
//     initialization + tools/list + tools/call round-trips are
//     request-response only).
//   - Session management: the server may assign a `Mcp-Session-Id`
//     header on initialize; we echo it back on subsequent requests.
//
// This transport satisfies the same Transport interface as
// stdioTransport (Send + Recv + Close), so the supervisor in
// connection.go treats it identically. SSE streaming over Recv is
// decoded as one message per `data: ` line.
type httpTransport struct {
	url     string
	headers map[string]string
	client  *http.Client

	// sessionID is the Mcp-Session-Id assigned by the server during
	// initialize; empty until the first response carries the header.
	sessionID atomic.Value // string

	mu     sync.Mutex
	closed bool

	// nextResponse holds the next JSON-RPC message read from the
	// HTTP response body. Read is single-consumer (the supervisor's
	// readLoop), so no mutex needed for this slot.
	nextResponse chan json.RawMessage

	// notifyCh carries server-pushed JSON-RPC notifications that
	// arrive on a GET-stream response (rare; dsh parity — dsh opens
	// a separate GET stream for notifications when the server
	// supports it). For Step 3 we leave the GET stream unimplemented
	// and only handle the in-band notifications on the response side.
	notifyCh chan json.RawMessage

	// initDone signals when the first request (typically initialize)
	// has received a response carrying the session id.
	initDone chan struct{}
}

// NewStreamableHTTPTransport builds a Streamable HTTP transport against
// the given MCP endpoint. headers are merged into every outgoing
// request (auth tokens, custom Content-Type overrides, etc.).
//
// The returned Transport is ready to drive Send/Recv. The caller is
// expected to send an `initialize` request first; the response's
// `Mcp-Session-Id` header (if any) is captured for subsequent
// requests.
func NewStreamableHTTPTransport(url string, headers map[string]string) (Transport, error) {
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		return nil, fmt.Errorf("mcp-client: streamable-http url must start with http:// or https://, got %q", url)
	}
	t := &httpTransport{
		url:          url,
		headers:      cloneHeaders(expandEnvMap(headers)),
		client:       &http.Client{Timeout: 60 * time.Second},
		nextResponse: make(chan json.RawMessage, 1),
		notifyCh:     make(chan json.RawMessage, 16),
		initDone:     make(chan struct{}),
	}
	t.sessionID.Store("")
	return t, nil
}

// Send posts one JSON-RPC request and reads the response in a single
// synchronous call. For our request-response usage pattern (no GET
// stream, no SSE for outbound) this is the simplest correct shape: the
// supervisor's request/response correlation reads exactly one response
// per request, so we deliver exactly one.
func (t *httpTransport) Send(ctx context.Context, msg json.RawMessage) error {
	if t.isClosed() {
		return errors.New("mcp-client: send on closed http transport")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(msg))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	if sid := t.sessionID.Load().(string); sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("http post: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusAccepted {
		// 202 Accepted = notifications/responses with no result.
		// Nothing to deliver; let the caller await the next response.
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024))
		return fmt.Errorf("http status %d: %s", resp.StatusCode, string(body))
	}

	// Capture session id from response header (server may assign it
	// during initialize).
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		t.sessionID.Store(sid)
		select {
		case <-t.initDone:
		default:
			close(t.initDone)
		}
	}

	contentType := resp.Header.Get("Content-Type")
	if strings.HasPrefix(contentType, "text/event-stream") {
		// SSE response: each `data: <json>` line is one message.
		// We deliver the FIRST one as the request's reply (the
		// response carries a `result` field); subsequent ones are
		// server notifications and go to notifyCh.
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimPrefix(line, "data: ")
			payload = strings.TrimRight(payload, " \t\r\n")
			if payload == "" {
				continue
			}
			raw := json.RawMessage(payload)
			var probe jsonrpcResponse
			if err = json.Unmarshal(raw, &probe); err != nil {
				continue
			}
			if probe.ID != nil {
				// First id-bearing message is the request reply.
				select {
				case t.nextResponse <- raw:
				case <-ctx.Done():
					return ctx.Err()
				}
				return nil
			}
			// Notification.
			select {
			case t.notifyCh <- raw:
			default:
				// Drop if buffer full (rare; usually a problem
				// with the read loop not draining).
			}
		}
		if err = scanner.Err(); err != nil {
			return fmt.Errorf("sse read: %w", err)
		}
		// No id-bearing message found — treat the SSE stream as the
		// reply with empty body.
		return nil
	}

	// application/json response: read the body in full.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	select {
	case t.nextResponse <- json.RawMessage(body):
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// Recv awaits the next JSON-RPC message that Send produced. The
// supervisor's readLoop is single-consumer; we drain nextResponse for
// id-bearing replies and notifyCh for server-initiated notifications.
//
// There is no idle timeout: over HTTP, minutes without a request are
// normal (a turn waiting on a person's approval), and a Recv error makes
// the readLoop abandon the generation — the next request's reply would
// then land in nextResponse with nobody reading it, and the tool call
// would time out although the server had run it. Request deadlines are
// the caller's ctx; Close ends Recv with io.EOF.
func (t *httpTransport) Recv(ctx context.Context) (json.RawMessage, error) {
	if t.isClosed() {
		return nil, io.EOF
	}
	// Prefer notifications first (server-pushed traffic should not
	// wait behind a slow request); fall back to the request reply.
	select {
	case msg, ok := <-t.notifyCh:
		if !ok {
			return nil, io.EOF
		}
		return msg, nil
	default:
	}
	select {
	case msg := <-t.nextResponse:
		return msg, nil
	case msg, ok := <-t.notifyCh:
		if !ok {
			return nil, io.EOF
		}
		return msg, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close releases the http.Client's underlying connections. The
// client is reused across requests; Close just marks the transport
// as closed so subsequent Send/Recv return EOF.
func (t *httpTransport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	close(t.notifyCh)
	// Close idle connections; we keep the *http.Client alive so any
	// in-flight requests still complete, but new dial attempts are
	// blocked once the idle pool is drained.
	if tr, ok := t.client.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	return nil
}

func (t *httpTransport) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

func cloneHeaders(h map[string]string) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		out[k] = v
	}
	return out
}
