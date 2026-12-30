package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// WS is the remote Transport: it attaches to a running `go-harness serve`
// over the same wire the browser uses — HTTP RPC envelopes on /api/<method>
// and the /api/remote.mux stream multiplexer (including $events).
type WS struct {
	base   string // http://host:port
	client *http.Client
	conn   *websocket.Conn

	writeMu sync.Mutex
	mu      sync.Mutex
	streams map[string]*pipe[StreamItem]
	nextID  atomic.Int64
	closed  chan struct{}
}

// DialWS connects to a serve instance at base (e.g. http://127.0.0.1:3080).
func DialWS(base string) (*WS, error) {
	base = strings.TrimRight(base, "/")
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	scheme := "ws"
	if u.Scheme == "https" {
		scheme = "wss"
	}
	wsURL := scheme + "://" + u.Host + "/api/remote.mux"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("attach %s: %w", wsURL, err)
	}
	t := &WS{
		base:    base,
		client:  &http.Client{Timeout: 2 * time.Minute},
		conn:    conn,
		streams: map[string]*pipe[StreamItem]{},
		closed:  make(chan struct{}),
	}
	go t.readLoop()
	return t, nil
}

// Close drops the multiplexer connection.
func (t *WS) Close() {
	_ = t.conn.Close()
}

type wsServerMsg struct {
	Type     string          `json:"type"`
	StreamID string          `json:"streamId"`
	Value    json.RawMessage `json:"value"`
	Error    *RemoteError    `json:"error"`
}

func (t *WS) readLoop() {
	defer func() {
		close(t.closed)
		t.mu.Lock()
		for id, p := range t.streams {
			p.Push(StreamItem{End: true, Err: &RemoteError{Code: "gateway/disconnected", Message: "connection closed"}})
			p.Finish()
			delete(t.streams, id)
		}
		t.mu.Unlock()
	}()
	for {
		_, data, err := t.conn.ReadMessage()
		if err != nil {
			return
		}
		var m wsServerMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		t.mu.Lock()
		p := t.streams[m.StreamID]
		if p != nil && (m.Type == "end" || m.Type == "error") {
			delete(t.streams, m.StreamID)
		}
		t.mu.Unlock()
		if p == nil {
			continue
		}
		switch m.Type {
		case "item":
			p.Push(StreamItem{Value: m.Value})
		case "end", "error":
			p.Push(StreamItem{End: true, Err: m.Error})
			p.Finish()
		}
	}
}

func (t *WS) send(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	return t.conn.WriteMessage(websocket.TextMessage, raw)
}

// rpc posts one client-request envelope and returns the result value.
func (t *WS) rpc(method string, payload any) (json.RawMessage, error) {
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]any{
		"type":    "client-request",
		"rpcId":   fmt.Sprintf("tui-%d", t.nextID.Add(1)),
		"method":  method,
		"payload": json.RawMessage(rawPayload),
	})
	resp, err := t.client.Post(t.base+"/api/"+method, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var env struct {
		Result *struct {
			OK    bool            `json:"ok"`
			Value json.RawMessage `json:"value"`
			Error *RemoteError    `json:"error"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, fmt.Errorf("%s: decode response: %w", method, err)
	}
	if env.Result == nil {
		return nil, fmt.Errorf("%s: empty response", method)
	}
	if !env.Result.OK {
		if env.Result.Error == nil {
			return nil, &RemoteError{Code: "gateway/internal"}
		}
		return nil, env.Result.Error
	}
	return env.Result.Value, nil
}

// Call implements Transport.
func (t *WS) Call(method string, req, out any) error {
	res, err := t.rpc(method, req)
	if err != nil {
		return err
	}
	if out == nil || len(res) == 0 {
		return nil
	}
	if err := json.Unmarshal(res, out); err != nil {
		return fmt.Errorf("%s: decode result: %w", method, err)
	}
	return nil
}

type wsStream struct {
	t    *WS
	id   string
	p    *pipe[StreamItem]
	once sync.Once
}

func (s *wsStream) Items() <-chan StreamItem { return s.p.out }

func (s *wsStream) Close() {
	s.once.Do(func() {
		s.t.mu.Lock()
		_, live := s.t.streams[s.id]
		delete(s.t.streams, s.id)
		s.t.mu.Unlock()
		if live {
			_ = s.t.send(map[string]any{"type": "cancel", "streamId": s.id})
		}
		s.p.Stop()
	})
}

// Open implements Transport.
func (t *WS) Open(endpoint string, req any) (Stream, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	id := fmt.Sprintf("s%d", t.nextID.Add(1))
	p := newPipe[StreamItem]()
	t.mu.Lock()
	t.streams[id] = p
	t.mu.Unlock()
	if err := t.send(map[string]any{"type": "open", "streamId": id, "endpoint": endpoint, "payload": json.RawMessage(raw)}); err != nil {
		t.mu.Lock()
		delete(t.streams, id)
		t.mu.Unlock()
		return nil, err
	}
	return &wsStream{t: t, id: id, p: p}, nil
}

// Events implements Transport ($events over the multiplexer).
func (t *WS) Events() (<-chan EventFrame, func(), error) {
	st, err := t.Open("$events", map[string]any{})
	if err != nil {
		return nil, nil, err
	}
	out := newPipe[EventFrame]()
	go func() {
		for item := range st.Items() {
			if item.End {
				break
			}
			var f EventFrame
			if json.Unmarshal(item.Value, &f) == nil && f.Type != "ready" {
				out.Push(f)
			}
		}
		out.Finish()
	}()
	return out.out, func() {
		st.Close()
		out.Stop()
	}, nil
}

// Answer implements Transport ($events/result).
func (t *WS) Answer(eventID string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = t.rpc("$events/result", map[string]any{"args": map[string]any{
		"eventId": eventID,
		"outcome": map[string]any{"kind": "result", "value": json.RawMessage(raw)},
	}})
	return err
}

// Has implements Transport. The remote gateway publishes no method
// catalog, so every endpoint is assumed served; a missing one surfaces
// as an RPC / stream error.
func (t *WS) Has(string) bool { return true }
