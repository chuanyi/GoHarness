package acphost

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"go-harness/tui/client"
)

// session is one ACP session's actor over the harness session's follow
// stream. The stream goroutine folds events in order and is the only
// sender of session/update for this session.
type session struct {
	srv *Server
	id  string

	ready     chan struct{} // closed once the first snapshot is folded
	readyOnce sync.Once
	stopped   chan struct{}
	stopOnce  sync.Once

	mu       sync.Mutex
	follow   client.Stream
	gen      int
	replay   bool // replay the first snapshot (session/load)
	seen     bool // the first snapshot arrived
	lastSeq  int64
	turn     *promptTurn
	calls    map[string]toolInfo // tool-call id → what it runs (approval context)
	callSeen chan struct{}       // closed (and replaced) whenever calls gains an entry
}

type toolInfo struct {
	name string
	args string
}

// promptTurn is one session/prompt waiting for its turn to end.
type promptTurn struct {
	requestID string
	started   bool // the prompt's user/message landed: events now belong to it
	canceled  bool
	announced map[string]bool // tool calls already sent as tool_call
	done      chan promptResult
	ctx       context.Context // ends with the turn (pending permission requests)
	end       context.CancelFunc
}

type promptResult struct {
	stop acp.StopReason
	err  error
}

var requestSeq atomic.Int64

func newSession(srv *Server, id string, replay bool) *session {
	return &session{srv: srv, id: id, replay: replay, ready: make(chan struct{}), stopped: make(chan struct{}),
		calls: map[string]toolInfo{}, callSeen: make(chan struct{})}
}

func (s *session) start() { s.openFollow() }

func (s *session) close() {
	s.stopOnce.Do(func() { close(s.stopped) })
	s.mu.Lock()
	st := s.follow
	s.follow = nil
	t := s.turn
	s.turn = nil
	s.mu.Unlock()
	if st != nil {
		st.Close()
	}
	if t != nil {
		t.finish(promptResult{err: errors.New("session closed")})
	}
}

func (s *session) isStopped() bool {
	select {
	case <-s.stopped:
		return true
	default:
		return false
	}
}

func (s *session) openFollow() {
	if s.isStopped() {
		return
	}
	st, err := s.srv.t.Open("session/follow", map[string]any{
		"address":     map[string]any{"kind": "session", "sessionId": s.id},
		"maxMessages": 200,
	})
	if err != nil {
		s.srv.log.Warn("acp: follow failed", "session", s.id, "err", err)
		time.AfterFunc(time.Second, s.openFollow)
		return
	}
	s.mu.Lock()
	if s.isStopped() {
		s.mu.Unlock()
		st.Close()
		return
	}
	s.gen++
	gen := s.gen
	s.follow = st
	s.mu.Unlock()
	go func() {
		for item := range st.Items() {
			if item.End {
				s.mu.Lock()
				current := s.gen == gen
				if current {
					s.follow = nil
				}
				s.mu.Unlock()
				if current && !s.isStopped() {
					if item.Err != nil {
						s.srv.log.Warn("acp: follow ended", "session", s.id, "err", item.Err)
					}
					time.AfterFunc(time.Second, s.openFollow)
				}
				return
			}
			s.onFrame(item.Value)
		}
	}()
}

// onFrame folds one follow frame and sends the updates it produced.
func (s *session) onFrame(raw json.RawMessage) {
	var f client.FollowFrame
	if json.Unmarshal(raw, &f) != nil {
		return
	}
	var updates []acp.SessionUpdate
	var results []func()
	s.mu.Lock()
	switch f.Type {
	case "snapshot":
		first := !s.seen
		s.seen = true
		for _, r := range f.Records {
			if first {
				if s.replay {
					updates = append(updates, replayUpdates(r.Event)...)
				}
				if r.Event.Seq > s.lastSeq {
					s.lastSeq = r.Event.Seq
				}
				s.track(r.Event)
				continue
			}
			u, done := s.fold(r.Event)
			updates, results = append(updates, u...), append(results, done...)
		}
		if first && f.Cursor > s.lastSeq {
			s.lastSeq = f.Cursor
		}
	case "event":
		if f.Event != nil && (f.SessionID == "" || f.SessionID == s.id) {
			u, done := s.fold(*f.Event)
			updates, results = append(updates, u...), append(results, done...)
		}
	}
	s.mu.Unlock()
	s.send(updates)
	for _, r := range results {
		r()
	}
	if f.Type == "snapshot" {
		s.readyOnce.Do(func() { close(s.ready) })
	}
}

func (s *session) send(updates []acp.SessionUpdate) {
	for _, u := range updates {
		if err := s.srv.conn.SessionUpdate(context.Background(), acp.SessionNotification{SessionId: acp.SessionId(s.id), Update: u}); err != nil {
			s.srv.log.Debug("acp: session/update not sent", "session", s.id, "err", err)
			return
		}
	}
}

// track records tool calls (for approval requests); mu held.
func (s *session) track(ev client.Event) {
	switch ev.Type {
	case "assistant/message":
		var d struct {
			Message client.Message `json:"message"`
		}
		if json.Unmarshal(ev.Data, &d) == nil {
			for _, b := range d.Message.Content {
				if b.Type == "tool-call" && b.ID != "" {
					s.calls[b.ID] = toolInfo{name: b.Name, args: b.Arguments}
					s.sawCall()
				}
			}
		}
	case "tool/call":
		var d struct {
			CallID    string `json:"callId"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		if json.Unmarshal(ev.Data, &d) == nil && d.CallID != "" {
			info := s.calls[d.CallID]
			info.name = d.Name
			if d.Arguments != "" {
				info.args = d.Arguments
			}
			s.calls[d.CallID] = info
			s.sawCall()
		}
	case "turn/end":
		clear(s.calls)
	}
}

// fold applies one live event; mu held. It returns the updates to send
// and the prompt completions to run after them.
func (s *session) fold(ev client.Event) ([]acp.SessionUpdate, []func()) {
	if ev.Seq <= s.lastSeq {
		return nil, nil
	}
	s.lastSeq = ev.Seq
	t := s.turn
	if ev.Type == "turn/end" && t != nil && (t.started || t.canceled) {
		var d struct {
			Reason struct {
				Kind  string          `json:"kind"`
				Error *client.Failure `json:"error,omitempty"`
			} `json:"reason"`
		}
		_ = json.Unmarshal(ev.Data, &d)
		s.track(ev)
		s.turn = nil
		res := turnResult(d.Reason.Kind, d.Reason.Error, t.canceled)
		return nil, []func(){func() { t.finish(res) }}
	}
	if ev.Type == "user/message" && t != nil && !t.started {
		var d struct {
			Source client.Source `json:"source"`
		}
		if json.Unmarshal(ev.Data, &d) == nil && d.Source.RpcID == t.requestID {
			t.started = true
		}
	}
	var out []acp.SessionUpdate
	if t != nil && t.started {
		out = s.updates(t, ev)
	}
	s.track(ev)
	return out, nil
}

// turnResult maps a harness turn end to the prompt's answer.
func turnResult(kind string, failure *client.Failure, canceled bool) promptResult {
	switch {
	case kind == "aborted" || (canceled && kind != "completed"):
		return promptResult{stop: acp.StopReasonCancelled}
	case kind == "max-tokens":
		return promptResult{stop: acp.StopReasonMaxTokens}
	case kind == "error":
		msg := "the turn failed"
		if failure != nil && failure.Message != "" {
			msg = failure.Message
		}
		return promptResult{err: acp.NewInternalError(map[string]any{"error": msg})}
	default:
		return promptResult{stop: acp.StopReasonEndTurn}
	}
}

func (t *promptTurn) finish(r promptResult) {
	select {
	case t.done <- r:
	default:
	}
	t.end()
}

// prompt submits one turn and waits for it to end.
func (s *session) prompt(ctx context.Context, parts []client.PromptPart) (acp.PromptResponse, error) {
	select {
	case <-s.ready:
	case <-time.After(readyWait):
		return acp.PromptResponse{}, acp.NewInternalError(map[string]any{"error": "session is not ready"})
	}
	tctx, end := context.WithCancel(context.Background())
	t := &promptTurn{requestID: "acp-" + strconv.FormatInt(requestSeq.Add(1), 10), announced: map[string]bool{},
		done: make(chan promptResult, 1), ctx: tctx, end: end}
	s.mu.Lock()
	if s.turn != nil {
		s.mu.Unlock()
		end()
		return acp.PromptResponse{}, acp.NewInvalidRequest(map[string]any{"error": "a prompt is already running in this session"})
	}
	s.turn = t
	s.mu.Unlock()
	if err := s.srv.t.Call("session.prompt", map[string]any{
		"sessionId": s.id, "requestId": t.requestID, "content": parts,
	}, nil); err != nil {
		s.mu.Lock()
		if s.turn == t {
			s.turn = nil
		}
		s.mu.Unlock()
		end()
		return acp.PromptResponse{}, acp.NewInternalError(map[string]any{"error": "session.prompt: " + err.Error()})
	}
	select {
	case r := <-t.done:
		if r.err != nil {
			return acp.PromptResponse{}, r.err
		}
		return acp.PromptResponse{StopReason: r.stop}, nil
	case <-ctx.Done(): // the request was canceled (session/cancel) or the client went away
	}
	// Answer once the turn has really stopped, so the next prompt finds
	// the session idle.
	s.cancel()
	select {
	case <-t.done:
	case <-time.After(cancelWait):
		s.mu.Lock()
		if s.turn == t {
			s.turn = nil
		}
		s.mu.Unlock()
		t.end()
	}
	return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, nil
}

// cancelWait bounds how long a canceled prompt waits for its turn end.
const cancelWait = 15 * time.Second

// cancel stops the running turn (session/cancel).
func (s *session) cancel() {
	s.mu.Lock()
	t := s.turn
	if t != nil {
		t.canceled = true
	}
	s.mu.Unlock()
	if t == nil {
		return
	}
	t.end() // pending permission requests return the cancellation outcome
	if err := s.srv.t.Call("session.cancel", map[string]any{"sessionId": s.id}, nil); err != nil {
		s.srv.log.Warn("acp: session.cancel failed", "session", s.id, "err", err)
	}
}

// ---- asks ----

// onAsk answers one host waterfall ask for this session: an approval
// becomes session/request_permission; questions get a fixed answer (an
// ACP client has no question UI).
func (s *session) onAsk(f client.EventFrame) {
	switch f.Event {
	case "approval/request":
		var req client.ApprovalRequest
		if json.Unmarshal(f.Request, &req) != nil {
			return
		}
		outcome := s.requestPermission(req)
		if err := s.srv.t.Answer(f.EventID, outcome); err != nil {
			s.srv.log.Debug("acp: approval answer not taken", "session", s.id, "err", err)
		}
	case "user-questions/request":
		var req struct {
			Questions []client.Question `json:"questions"`
		}
		if json.Unmarshal(f.Request, &req) != nil {
			return
		}
		answers := make([]client.QuestionAnswer, 0, len(req.Questions))
		for _, q := range req.Questions {
			answers = append(answers, client.QuestionAnswer{ID: q.ID, Selected: []string{}, Custom: noQuestionsAnswer})
		}
		if err := s.srv.t.Answer(f.EventID, map[string]any{"answers": answers}); err != nil {
			s.srv.log.Debug("acp: question answer not taken", "session", s.id, "err", err)
		}
	}
}

const noQuestionsAnswer = "Nobody can answer interactive questions in this client. Decide yourself, or ask in your reply."

const (
	optAllow  = "allow"
	optReject = "reject"
)

// sawCall wakes waitCall; mu held.
func (s *session) sawCall() {
	close(s.callSeen)
	s.callSeen = make(chan struct{})
}

// callWait bounds how long an approval waits for its tool call to arrive
// on the follow stream.
const callWait = 3 * time.Second

// waitCall returns what a tool call runs. An approval ask travels on the
// $events feed and can overtake the follow stream that carries the call
// itself, so it waits (at most callWait) for the call to be folded.
func (s *session) waitCall(id string, wait time.Duration) toolInfo {
	deadline := time.Now().Add(wait)
	for {
		s.mu.Lock()
		info, ok := s.calls[id]
		seen := s.callSeen
		s.mu.Unlock()
		left := time.Until(deadline)
		if ok || id == "" || left <= 0 {
			return info
		}
		select {
		case <-seen:
		case <-time.After(left):
		case <-s.stopped:
			return info
		}
	}
}

// requestPermission asks the client and maps its choice to the harness
// approval outcome.
func (s *session) requestPermission(req client.ApprovalRequest) string {
	info := s.waitCall(req.CallID, callWait)
	s.mu.Lock()
	ctx := context.Background()
	if s.turn != nil {
		ctx = s.turn.ctx
	}
	s.mu.Unlock()
	name := req.ToolName
	if name == "" {
		name = info.name
	}
	call := acp.ToolCallUpdate{ToolCallId: acp.ToolCallId(req.CallID)}
	title := name
	call.Title = &title
	kind := toolKind(name)
	call.Kind = &kind
	status := acp.ToolCallStatusPending
	call.Status = &status
	if v := rawArgs(info.args); v != nil {
		call.RawInput = v
	}
	meta := map[string]any{"toolName": name}
	if req.Reason != "" {
		meta["reason"] = req.Reason
	}
	call.Meta = meta
	resp, err := s.srv.conn.RequestPermission(ctx, acp.RequestPermissionRequest{
		SessionId: acp.SessionId(s.id),
		ToolCall:  call,
		Options: []acp.PermissionOption{
			{OptionId: optAllow, Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce},
			{OptionId: optReject, Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce},
		},
		Meta: meta,
	})
	if err != nil {
		return client.ApprovalCancel
	}
	switch {
	case resp.Outcome.Selected != nil && resp.Outcome.Selected.OptionId == optAllow:
		return client.ApprovalAllow
	case resp.Outcome.Selected != nil:
		return client.ApprovalReject
	default:
		return client.ApprovalCancel
	}
}
