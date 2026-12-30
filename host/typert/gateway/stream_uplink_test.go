package typertgateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"gocordis/cordis"
)

// dsh >= 0.1.7 clients may send uplink `item` / `end` frames on any Remote
// stream. The mux used to close the whole socket on any frame type other
// than open/cancel, taking every multiplexed stream down with it.
func TestRemoteMux_UplinkFramesDoNotCloseSocket(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(gatewayServeWS))
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	send := func(frame map[string]any) {
		t.Helper()
		if err := conn.WriteJSON(frame); err != nil {
			t.Fatal(err)
		}
	}
	// readItemFor waits for the first `item` frame of streamID.
	readItemFor := func(streamID string) {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("socket closed before an item for %s: %v", streamID, err)
			}
			var f struct {
				Type     string `json:"type"`
				StreamID string `json:"streamId"`
			}
			_ = json.Unmarshal(raw, &f)
			if f.Type == "item" && f.StreamID == streamID {
				return
			}
		}
	}

	send(map[string]any{"type": "open", "streamId": "s1", "endpoint": REMOTE_EVENT_STREAM_ENDPOINT, "payload": map[string]any{"args": map[string]any{}}})
	readItemFor("s1")

	send(map[string]any{"type": "item", "streamId": "s1", "value": map[string]any{"x": 1}})
	send(map[string]any{"type": "item", "streamId": "s1"}) // top-level undefined item carries no value
	send(map[string]any{"type": "end", "streamId": "s1"})
	send(map[string]any{"type": "item", "streamId": "unknown", "value": 2})

	send(map[string]any{"type": "open", "streamId": "s2", "endpoint": REMOTE_EVENT_STREAM_ENDPOINT, "payload": map[string]any{"args": map[string]any{}}})
	readItemFor("s2")
}

// RegisterTypedStreamE streams end on return: a nil result closes the
// stream with `end`, an error with an `error` frame carrying code +
// details (dsh: a stream method that returns / throws). job/follow relies
// on this to finish after the terminal status frame.
func TestRemoteMux_StreamHandlerETerminalFrames(t *testing.T) {
	gw := NewForTest(cordis.New())
	prev := currentGatewayPtr.Swap(gw)
	t.Cleanup(func() { currentGatewayPtr.Store(prev) })
	type noArgs struct{}
	RegisterTypedStreamE[noArgs](gw, "test/finite", func(_ json.RawMessage, _ <-chan struct{}, write func(any) error) *RpcError {
		_ = write(map[string]any{"n": 1})
		return nil
	})
	RegisterTypedStreamE[noArgs](gw, "test/fails", func(json.RawMessage, <-chan struct{}, func(any) error) *RpcError {
		return RpcErr("job/not-found", "gone", map[string]any{"jobId": "j1"})
	})

	srv := httptest.NewServer(http.HandlerFunc(gatewayServeWS))
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	type frame struct {
		Type     string          `json:"type"`
		StreamID string          `json:"streamId"`
		Value    json.RawMessage `json:"value"`
		Error    *struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	framesFor := func(streamID string, n int) []frame {
		t.Helper()
		var out []frame
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for len(out) < n {
			var f frame
			if err := conn.ReadJSON(&f); err != nil {
				t.Fatalf("read (%s): %v; got %+v", streamID, err, out)
			}
			if f.StreamID == streamID {
				out = append(out, f)
			}
		}
		return out
	}

	_ = conn.WriteJSON(map[string]any{"type": "open", "streamId": "a", "endpoint": "test/finite", "payload": map[string]any{"args": map[string]any{}}})
	got := framesFor("a", 2)
	if got[0].Type != "item" || string(got[0].Value) != `{"n":1}` || got[1].Type != "end" {
		t.Fatalf("finite stream frames = %+v, want item then end", got)
	}

	_ = conn.WriteJSON(map[string]any{"type": "open", "streamId": "b", "endpoint": "test/fails", "payload": map[string]any{"args": map[string]any{}}})
	got = framesFor("b", 1)
	if got[0].Type != "error" || got[0].Error == nil || got[0].Error.Code != "job/not-found" || got[0].Error.Details["jobId"] != "j1" {
		t.Fatalf("failing stream frame = %+v, want error job/not-found with details", got[0])
	}
}
