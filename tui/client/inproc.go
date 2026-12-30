package client

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	gateway "go-harness/host/typert/gateway"
)

// InProc is the in-process Transport: it drives the typert gateway's
// registered handlers and the global $events forwarder directly.
type InProc struct {
	gw    *gateway.Gateway
	setup *Setup
}

// NewInProc wraps a live gateway.
func NewInProc(gw *gateway.Gateway) *InProc { return &InProc{gw: gw} }

func toRemoteError(e *gateway.RpcError) *RemoteError {
	if e == nil {
		return nil
	}
	return &RemoteError{Code: e.Code, Message: e.Message}
}

// Call implements Transport.
func (t *InProc) Call(method string, req, out any) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	res, rerr := t.gw.Invoke(method, raw)
	if rerr != nil {
		return toRemoteError(rerr)
	}
	if out == nil || len(res) == 0 {
		return nil
	}
	if err := json.Unmarshal(res, out); err != nil {
		return fmt.Errorf("%s: decode result: %w", method, err)
	}
	return nil
}

type inprocStream struct {
	p     *pipe[StreamItem]
	abort chan struct{}
	once  sync.Once
}

func (s *inprocStream) Items() <-chan StreamItem { return s.p.out }

func (s *inprocStream) Close() {
	s.once.Do(func() {
		close(s.abort)
		s.p.Stop()
	})
}

// Open implements Transport.
func (t *InProc) Open(endpoint string, req any) (Stream, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	s := &inprocStream{p: newPipe[StreamItem](), abort: make(chan struct{})}
	err = t.gw.OpenStream(endpoint, raw, s.abort,
		func(v json.RawMessage) { s.p.Push(StreamItem{Value: v}) },
		func(e *gateway.RpcError) {
			s.p.Push(StreamItem{End: true, Err: toRemoteError(e)})
			s.p.Finish()
		})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Events implements Transport.
func (t *InProc) Events() (<-chan EventFrame, func(), error) {
	p := newPipe[EventFrame]()
	_, unsub, _ := gateway.GlobalEventForwarder().Subscribe(func(raw json.RawMessage) error {
		var f EventFrame
		if err := json.Unmarshal(raw, &f); err == nil {
			p.Push(f)
		}
		return nil
	})
	return p.out, func() {
		unsub()
		p.Stop()
	}, nil
}

// Answer implements Transport.
func (t *InProc) Answer(eventID string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if !gateway.GlobalEventForwarder().AnswerEvent(eventID, "result", raw, "") {
		return fmt.Errorf("answer %s: no pending ask", eventID)
	}
	return nil
}

// Has implements Transport.
func (t *InProc) Has(method string) bool {
	if _, ok := t.gw.LookupHandler(method); ok {
		return true
	}
	if _, ok := t.gw.LookupStream(method); ok {
		return true
	}
	if _, ok := t.gw.LookupStream(strings.TrimPrefix(method, "/")); ok {
		return true
	}
	return false
}
