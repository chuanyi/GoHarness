package client

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// Update is one unit of work for the Store owner: a follow item, an
// $events frame, or the completion of an async call. Updates arrive on
// Store.Updates() and must be passed back to Store.Handle on the owner
// goroutine (the UI loop) — the Store itself is single-threaded.
type Update struct {
	gen     int
	jobs    *StreamItem
	child   string // follow item of a monitored child session
	follow  *StreamItem
	control *StreamItem
	event   *EventFrame
	fn      func()
}

// AskKind distinguishes the two waterfall asks the TUI answers.
type AskKind int

const (
	AskApproval AskKind = iota
	AskQuestion
)

// ApprovalRequest is the approval/request waterfall payload.
type ApprovalRequest struct {
	ToolName      string            `json:"toolName"`
	CallID        string            `json:"callId,omitempty"`
	Reason        string            `json:"reason,omitempty"`
	DisplayReason map[string]string `json:"displayReason,omitempty"`
	Arguments     json.RawMessage   `json:"arguments,omitempty"`
}

// QuestionOption is one ask_user option.
type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// Question is one ask_user question.
type Question struct {
	ID          string           `json:"id"`
	Question    string           `json:"question"`
	Detail      string           `json:"detail,omitempty"`
	Header      string           `json:"header,omitempty"`
	Options     []QuestionOption `json:"options,omitempty"`
	MultiSelect bool             `json:"multiSelect,omitempty"`
	// Intent changes presentation only (today: "plan-review").
	Intent *QuestionIntent `json:"intent,omitempty"`
}

// QuestionIntent is a question's presentation intent.
type QuestionIntent struct {
	Kind    string `json:"kind"`
	Approve string `json:"approve,omitempty"`
}

// QuestionAnswer is one ask_user answer.
type QuestionAnswer struct {
	ID       string   `json:"id"`
	Selected []string `json:"selected"`
	Custom   string   `json:"custom,omitempty"`
}

// Ask is one pending waterfall the user must answer.
type Ask struct {
	EventID   string
	AgentID   string
	Kind      AskKind
	Approval  ApprovalRequest
	RequestID string
	Questions []Question
}

// Approval outcomes (dsh ApprovalOutcome).
const (
	ApprovalAllow  = "allowed-once"
	ApprovalReject = "rejected"
	ApprovalCancel = "cancelled" //nolint:misspell // wire enum
)

// Store is the TUI's client state: the attached conversation, pending
// asks and transient status. All methods run on the owner goroutine;
// network work runs in background goroutines and reports back through
// Updates.
type Store struct {
	IncludeArtifacts bool
	t                Transport
	updates          *pipe[Update]
	cwd              string

	Conv     *Conversation
	Asks     []*Ask
	Status   string        // transient status / error line
	Commands []CommandInfo // host slash commands (commands.list)
	// OnEvent observes host events on the Store owner thread.
	OnEvent func(EventFrame)
	// OnProjection observes control projections for all sessions on the owner thread.
	OnProjection func(ProjectionFrame)

	files      map[string][]FileCandidate // fileReferences.list by query
	filesAsked map[string]bool

	// Children monitors the attached session's direct subagents (one
	// follow stream each) so subagent rows show live progress and the
	// view can open a child's transcript.
	Children map[string]*Conversation
	// SkipChildFollow keeps the catalog projection without opening child transcripts.
	SkipChildFollow bool
	// IncludeBlankSessions keeps newly created threads visible before the first prompt.
	IncludeBlankSessions bool
	childFeed            map[string]Stream
	// childRetries counts failed follow attempts per child. A one-shot
	// child enters the parent catalog before its first step writes the
	// subagent descriptor, and the server refuses to follow a child whose
	// descriptor it cannot read yet (dsh validateAddress
	// "subagent/catalog-diagnostic"), so a first attempt can lose that
	// race and must be retried.
	childRetries map[string]int
	// childWaiting holds children whose next follow attempt is scheduled;
	// syncChildren leaves them alone until the timer fires (it runs on
	// every update, which would otherwise retry in a tight loop).
	childWaiting map[string]bool

	Sessions []SessionSummary // last session.list result
	Models   []ModelInfo      // last session.models result
	// DefaultModel is the route a session with no explicit selection
	// uses (session.modelCatalog default).
	DefaultModel            ModelRef
	defaultLoad, modelsLoad uint64
	Reminders               []Reminder // attached session's schedule/list
	Jobs                    []JobView  // attached session's job/list rows

	jobFeed        Stream
	followingChild bool

	// FollowOpenTimeout bounds the wait for a valid first snapshot. Zero
	// leaves timing to the transport.
	FollowOpenTimeout time.Duration
	FollowError       error
	followTimer       *time.Timer
	follow            Stream
	control           Stream
	gen               int
	stopEvents        func()
	reqSeq            atomic.Int64
}

// NewStore wraps a transport. cwd is the working directory for new
// sessions.
func NewStore(t Transport, cwd string) *Store {
	return &Store{t: t, updates: newPipe[Update](), cwd: cwd, files: map[string][]FileCandidate{}, filesAsked: map[string]bool{},
		Children: map[string]*Conversation{}, childFeed: map[string]Stream{}, childRetries: map[string]int{}, childWaiting: map[string]bool{}}
}

// Transport exposes the underlying transport.
func (s *Store) Transport() Transport { return s.t }

// Updates is the feed the owner drains into Handle.
func (s *Store) Updates() <-chan Update { return s.updates.out }

// Start subscribes to the $events feed and the session/control
// projection stream.
func (s *Store) Start() error {
	ch, stop, err := s.t.Events()
	if err != nil {
		return err
	}
	s.stopEvents = stop
	go func() {
		for f := range ch {
			f := f
			s.updates.Push(Update{event: &f})
		}
	}()
	if s.t.Has("session/control") {
		ctl, err := s.t.Open("session/control", map[string]any{})
		if err != nil {
			return err
		}
		s.control = ctl
		go func() {
			for item := range ctl.Items() {
				item := item
				s.updates.Push(Update{control: &item})
			}
		}()
	}
	return nil
}

// Close releases the follow stream and the $events subscription.
func (s *Store) Close() {
	s.closeFollow()
	if s.control != nil {
		s.control.Close()
		s.control = nil
	}
	s.closeChildren()
	if s.jobFeed != nil {
		s.jobFeed.Close()
		s.jobFeed = nil
	}
	if s.stopEvents != nil {
		s.stopEvents()
		s.stopEvents = nil
	}
	s.updates.Stop()
}

// async runs fn off the owner goroutine and delivers done back through
// Updates.
func (s *Store) async(fn func() error, done func(error)) {
	go func() {
		err := fn()
		s.updates.Push(Update{fn: func() {
			if done != nil {
				done(err)
			}
		}})
	}()
}

// Handle applies one update. Returns true when visible state changed.
func (s *Store) Handle(u Update) bool {
	switch {
	case u.fn != nil:
		u.fn()
		return true
	case u.jobs != nil:
		if u.gen != s.gen || u.jobs.End {
			return false
		}
		var f struct {
			Type string    `json:"type"`
			Jobs []JobView `json:"jobs"`
		}
		if json.Unmarshal(u.jobs.Value, &f) != nil || f.Type != "rows" {
			return false
		}
		s.Jobs = f.Jobs
		return true
	case u.follow != nil && u.child != "":
		if u.gen != s.gen {
			return false
		}
		return s.handleChild(u.child, *u.follow)
	case u.follow != nil:
		if u.gen != s.gen || s.Conv == nil {
			return false
		}
		return s.handleFollow(*u.follow)
	case u.control != nil:
		return s.handleControl(*u.control)
	case u.event != nil:
		return s.handleEvent(*u.event)
	}
	return false
}

// handleControl folds live projection pushes for the attached session
// (the baseline is redundant with the follow snapshot's cut).
func (s *Store) handleControl(item StreamItem) bool {
	if item.End || (s.Conv == nil && s.OnProjection == nil) {
		return false
	}
	var f ProjectionFrame
	if json.Unmarshal(item.Value, &f) != nil || f.Type != "projection" {
		return false
	}
	if s.OnProjection != nil {
		s.OnProjection(f)
	}
	if s.Conv == nil || f.SessionID != s.Conv.ID {
		return false
	}
	if (f.Key == "modelSelection" || f.Key == "inbox") && f.Seq != nil {
		if s.Conv.controlSeq == nil {
			s.Conv.controlSeq = make(map[string]int64)
		}
		if last, ok := s.Conv.controlSeq[f.Key]; ok && *f.Seq <= last {
			return false
		}
		s.Conv.controlSeq[f.Key] = *f.Seq
	}
	s.Conv.ApplyProjection(f.Key, f.Value)
	if f.Key == "modelSelection" {
		s.syncModel()
	}
	if f.Key == "subagentCatalog" {
		s.syncChildren()
	}
	return true
}

func (s *Store) handleFollow(item StreamItem) bool {
	if s.FollowError != nil {
		return false
	}
	if item.End {
		if item.Err != nil {
			return s.failFollow(item.Err)
		}
		return s.failFollow(&RemoteError{Code: "session/follow-ended", Message: "session stream closed"})
	}
	var f FollowFrame
	if err := json.Unmarshal(item.Value, &f); err != nil {
		return false
	}
	switch f.Type {
	case "error":
		return s.failFollow(&f.RemoteError)
	case "snapshot":
		if f.Header == nil || f.Header.ID != s.Conv.ID {
			return s.failFollow(&RemoteError{Code: "session/invalid-snapshot", Message: "snapshot does not match the selected session"})
		}
		s.stopFollowTimer()
		if !s.followingChild {
			if f.DefaultModel != nil {
				s.defaultLoad++
				s.DefaultModel = *f.DefaultModel
			} else {
				s.loadDefaultModel()
			}
		}
	case "event":
		if s.Conv.Header.ID == "" {
			return false
		}
	default:
		return false
	}
	wasRunning := s.Conv.Running
	s.Conv.ApplyFrame(f)
	if f.Type == "snapshot" {
		s.syncModel()
	}
	if wasRunning && !s.Conv.Running {
		// Approvals only live inside a turn: drop asks the ended turn left.
		s.dropAsks(s.Conv.ID)
	}
	s.syncChildren()
	return true
}

func (s *Store) stopFollowTimer() {
	if s.followTimer != nil {
		s.followTimer.Stop()
		s.followTimer = nil
	}
}

func (s *Store) closeFollow() {
	s.stopFollowTimer()
	if s.follow != nil {
		s.follow.Close()
		s.follow = nil
	}
}

func (s *Store) failFollow(err error) bool {
	s.closeFollow()
	s.FollowError = err
	s.Status = "session stream ended: " + err.Error()
	return true
}

// syncChildren opens a monitor for every catalog child not yet followed.
func (s *Store) syncChildren() {
	if s.SkipChildFollow || s.followingChild {
		return
	}
	if s.Conv == nil {
		return
	}
	for _, ref := range s.Conv.Children {
		if _, ok := s.childFeed[ref.ID]; ok || s.childWaiting[ref.ID] {
			continue
		}
		st, err := s.t.Open("session/follow", map[string]any{
			"address": map[string]any{
				"kind":            "subagent",
				"parentSessionId": s.Conv.ID,
				"childSessionId":  ref.ID,
				"mode":            ref.Mode,
			},
			"maxMessages": 200,
		})
		if err != nil {
			s.retryChild(ref.ID)
			continue
		}
		s.childFeed[ref.ID] = st
		s.Children[ref.ID] = NewConversation(ref.ID)
		gen, id := s.gen, ref.ID
		go func() {
			for item := range st.Items() {
				item := item
				s.updates.Push(Update{gen: gen, child: id, follow: &item})
			}
		}()
	}
}

// Child follow retry policy: the descriptor normally lands within
// milliseconds, so a short fixed delay with a bounded count is enough.
const (
	childRetryDelay = 200 * time.Millisecond
	childRetryMax   = 25
)

// retryChild schedules another follow attempt for one catalog child, or
// gives up (dropping any stale monitor) after childRetryMax failures.
func (s *Store) retryChild(id string) {
	s.childRetries[id]++
	if s.childRetries[id] > childRetryMax {
		delete(s.Children, id)
		return
	}
	s.childWaiting[id] = true
	gen := s.gen
	time.AfterFunc(childRetryDelay, func() {
		s.updates.Push(Update{fn: func() {
			if gen == s.gen {
				delete(s.childWaiting, id)
				s.syncChildren()
			}
		}})
	})
}

func (s *Store) handleChild(id string, item StreamItem) bool {
	conv := s.Children[id]
	if conv == nil {
		return false
	}
	if item.End {
		if item.Err == nil {
			return false
		}
		s.refollowChild(id)
		return true
	}
	var f FollowFrame
	if json.Unmarshal(item.Value, &f) != nil {
		return false
	}
	if f.Type == "error" {
		// The server refuses in-band ({type:"error", code}) and then
		// ends the stream without a transport error.
		s.refollowChild(id)
		return true
	}
	wasRunning := conv.Running
	conv.ApplyFrame(f)
	if wasRunning && !conv.Running {
		s.dropAsks(id)
	}
	return true
}

// refollowChild drops a refused or broken child monitor and schedules a
// fresh follow (from a new snapshot).
func (s *Store) refollowChild(id string) {
	if st, ok := s.childFeed[id]; ok {
		st.Close()
		delete(s.childFeed, id)
	}
	delete(s.Children, id)
	s.retryChild(id)
}

func (s *Store) closeChildren() {
	for id, st := range s.childFeed {
		st.Close()
		delete(s.childFeed, id)
	}
	s.Children = map[string]*Conversation{}
	s.childRetries = map[string]int{}
	s.childWaiting = map[string]bool{}
}

// Child returns a monitored child conversation (nil when unknown).
func (s *Store) Child(id string) *Conversation { return s.Children[id] }

func (s *Store) handleEvent(f EventFrame) bool {
	if s.OnEvent != nil {
		s.OnEvent(f)
	}
	if f.Type == "emit" && f.Event == "schedule/changed" {
		s.LoadReminders()
		return false
	}
	if f.Type == "emit" && f.Event == "api-session/status" && len(f.Args) == 2 {
		var id string
		var running bool
		if json.Unmarshal(f.Args[0], &id) == nil && id != "" &&
			json.Unmarshal(f.Args[1], &running) == nil && !running {
			n := len(s.Asks)
			s.dropAsks(id)
			return len(s.Asks) != n
		}
	}
	if f.Type != "waterfall" {
		return false
	}
	switch f.Event {
	case "approval/request":
		var req ApprovalRequest
		if json.Unmarshal(f.Request, &req) != nil {
			return false
		}
		s.Asks = append(s.Asks, &Ask{EventID: f.EventID, AgentID: f.AgentID, Kind: AskApproval, Approval: req})
		return true
	case "user-questions/request":
		var req struct {
			RequestID string     `json:"requestId"`
			AgentID   string     `json:"agentId"`
			Questions []Question `json:"questions"`
		}
		if json.Unmarshal(f.Request, &req) != nil {
			return false
		}
		agent := f.AgentID
		if agent == "" {
			agent = req.AgentID
		}
		s.Asks = append(s.Asks, &Ask{EventID: f.EventID, AgentID: agent, Kind: AskQuestion, RequestID: req.RequestID, Questions: req.Questions})
		return true
	}
	return false
}

func (s *Store) dropAsks(agentID string) {
	kept := s.Asks[:0]
	for _, a := range s.Asks {
		if a.AgentID != agentID {
			kept = append(kept, a)
		}
	}
	s.Asks = kept
}

// CurrentAsk is the oldest pending ask (nil when none).
func (s *Store) CurrentAsk() *Ask {
	if len(s.Asks) == 0 {
		return nil
	}
	return s.Asks[0]
}

func (s *Store) removeAsk(a *Ask) {
	for i, x := range s.Asks {
		if x == a {
			s.Asks = append(s.Asks[:i], s.Asks[i+1:]...)
			return
		}
	}
}

// AnswerApproval resolves an approval ask with an outcome.
func (s *Store) AnswerApproval(a *Ask, outcome string) {
	s.removeAsk(a)
	s.async(func() error { return s.t.Answer(a.EventID, outcome) }, s.reportErr("approval"))
}

// ResolveAsk keeps the request visible until the host acknowledges the answer.
func (s *Store) ResolveAsk(a *Ask, value any, done func(error)) {
	s.async(func() error { return s.t.Answer(a.EventID, value) }, func(err error) {
		if err == nil {
			s.removeAsk(a)
		}
		if done != nil {
			done(err)
		}
	})
}

// AnswerQuestions resolves an ask_user ask.
func (s *Store) AnswerQuestions(a *Ask, answers []QuestionAnswer) {
	s.removeAsk(a)
	s.async(func() error {
		return s.t.Answer(a.EventID, map[string]any{"answers": answers})
	}, s.reportErr("answer"))
}

// DismissQuestions cancels an ask_user ask (empty answer set).
func (s *Store) DismissQuestions(a *Ask) {
	s.AnswerQuestions(a, []QuestionAnswer{})
}

func (s *Store) reportErr(what string) func(error) {
	return func(err error) {
		if err != nil {
			s.Status = what + ": " + err.Error()
		}
	}
}

// NewSession creates a session in cwd and attaches to it.
func (s *Store) NewSession(done func(error)) {
	s.NewSessionIn(s.cwd, "", done)
}

// NewSessionIn creates and follows a session rooted in the supplied workspace.
func (s *Store) NewSessionIn(cwd, workspaceID string, done func(error)) {
	var res struct {
		SessionID string `json:"sessionId"`
	}
	s.async(func() error {
		req := map[string]any{"cwd": cwd}
		if workspaceID != "" {
			req["workspaceId"] = workspaceID
		}
		return s.t.Call("session.create", req, &res)
	}, func(err error) {
		if err == nil {
			err = s.Attach(res.SessionID)
		}
		if err != nil {
			s.Status = "new session: " + err.Error()
		}
		if done != nil {
			done(err)
		}
	})
}

// Detach releases the current transcript and its session-specific streams.
func (s *Store) Detach() {
	s.closeFollow()
	if s.FollowError != nil {
		s.Status = ""
		s.FollowError = nil
	}
	s.closeChildren()
	if s.jobFeed != nil {
		s.jobFeed.Close()
		s.jobFeed = nil
	}
	s.Jobs, s.Reminders = nil, nil
	s.gen++
	s.Conv = nil
	s.followingChild = false
	clear(s.files)
	clear(s.filesAsked)
	s.DefaultModel = ModelRef{}
	s.Commands, s.Models = nil, nil
}

// Attach follows one session (replacing the current one).
func (s *Store) Attach(id string) error {
	return s.attach(id, map[string]any{"kind": "session", "sessionId": id}, true)
}

// AttachChild follows a direct child without starting unrelated session feeds.
func (s *Store) AttachChild(parentID string, child ChildRef) error {
	return s.attach(child.ID, map[string]any{
		"kind": "subagent", "parentSessionId": parentID, "childSessionId": child.ID, "mode": child.Mode,
	}, false)
}

func (s *Store) attach(id string, address map[string]any, root bool) error {
	s.Detach()
	s.followingChild = !root
	gen := s.gen
	s.Conv = NewConversation(id)
	s.Conv.IncludeArtifacts = root && s.IncludeArtifacts
	st, err := s.t.Open("session/follow", map[string]any{
		"address":     address,
		"maxMessages": 200,
	})
	if err != nil {
		s.failFollow(err)
		return err
	}
	s.follow = st
	if timeout := s.FollowOpenTimeout; timeout > 0 {
		s.followTimer = time.AfterFunc(timeout, func() {
			s.updates.Push(Update{fn: func() {
				if s.gen == gen && s.follow != nil && s.Conv.Header.ID == "" {
					s.failFollow(&RemoteError{Code: "session/open-timeout", Message: "timed out waiting for the first snapshot"})
				}
			}})
		})
	}
	if root {
		s.LoadCommands()
		s.LoadReminders()
		s.openJobs(id, gen)
	}
	go func() {
		for item := range st.Items() {
			item := item
			s.updates.Push(Update{gen: gen, follow: &item})
			if item.End {
				return
			}
		}
		s.updates.Push(Update{gen: gen, follow: &StreamItem{End: true}})
	}()
	return nil
}

// Prompt sends one user message to the attached session.
func (s *Store) Prompt(text string) {
	s.PromptWithRecovery(text, nil)
}

// AdmissionHint is only for definitive pre-admission refusals. A transport
// failure may already have started a turn and must not restore a sendable copy.
func AdmissionHint(err error) string {
	remote, ok := err.(*RemoteError)
	if !ok {
		return ""
	}
	switch remote.Code {
	case "session/model-unavailable":
		if strings.Contains(remote.Message, "credential") {
			return "未发送 · 尚未配置 API Key，请连接模型"
		}
		if strings.Contains(remote.Message, "模型目录") {
			return "未发送 · 模型目录加载失败，请检查服务配置"
		}
		if strings.Contains(remote.Message, "已移除") || strings.Contains(remote.Message, "adapter") || strings.Contains(remote.Message, "provider") {
			return "未发送 · 服务已移除或禁用，请重新选择模型"
		}
		return "未发送 · 模型不可用，请检查服务或重新选择模型"
	case "session/model-changed":
		return "未发送 · 模型已变化，请核对后重发"
	}
	return ""
}
func (s *Store) PromptWithRecovery(text string, restore func()) {
	conv := s.Conv
	s.Status = ""
	s.Submit(text, "", func(err error) {
		if s.Conv != conv {
			return
		}
		if msg := AdmissionHint(err); msg != "" {
			s.Status = msg + " · /connect 或 /model"
			if restore != nil {
				restore()
			}
			return
		}
		s.reportErr("prompt")(err)
	})
}

// RunConnection posts completion on the same queue as model and session updates.
func (s *Store) RunConnection(ctx context.Context, d Connection, save, replace bool, done func(ModelRef, error)) {
	setup := LocalSetup(s.t)
	if setup == nil {
		done(ModelRef{}, fmt.Errorf("仅限本地模式"))
		return
	}
	var result ModelRef
	s.async(func() error {
		if !save {
			return setup.Test(ctx, d)
		}
		var err error
		result, err = setup.Save(d, replace)
		return err
	}, func(err error) {
		if err == nil && save {
			s.SetDefaultModel(result)
			s.LoadModels(nil)
			s.Status = ""
		}
		done(result, err)
	})
}

// Submit delivers text in the requested mode and reports server admission.
func (s *Store) Submit(text, mode string, done func(error)) {
	s.SubmitContent(s.ConversationID(), mode, func() ([]PromptPart, error) {
		return []PromptPart{{Type: "text", Text: text}}, nil
	}, done)
}

func (s *Store) ConversationID() string {
	if s.Conv == nil {
		return ""
	}
	return s.Conv.ID
}

// SubmitContent prepares the payload off the UI thread and sends it to the
// captured session even if the foreground conversation has changed.
func (s *Store) SubmitContent(id, mode string, prepare func() ([]PromptPart, error), done func(error)) {
	if id == "" {
		return
	}
	// Capture the displayed pair before uploads or a foreground change.
	var route *ModelRef
	if !s.followingChild && s.Conv != nil && s.Conv.ID == id && s.t.Has("session.modelCatalog") {
		displayed := s.Conv.Model
		if displayed.Model == "" {
			displayed = s.DefaultModel
		}
		route = &displayed
	}
	reqID := fmt.Sprintf("tui-%d-%d", time.Now().UnixMilli(), s.reqSeq.Add(1))
	s.async(func() error {
		if route != nil && (route.Provider == "" || route.Model == "") {
			return &RemoteError{Code: "session/model-unavailable", Message: "尚未确认模型，请等待加载或重新选择模型"}
		}
		parts, err := prepare()
		if err != nil {
			return err
		}
		req := map[string]any{
			"sessionId": id,
			"requestId": reqID,
			"content":   parts,
		}
		if mode != "" {
			req["mode"] = mode
		}
		if route != nil {
			req["expectedRoute"] = route
		}
		return s.t.Call("session.prompt", req, nil)
	}, func(err error) {
		if remote, ok := err.(*RemoteError); ok && remote.Code == "session/model-changed" && s.ConversationID() == id {
			s.loadDefaultModel()
		}
		if done != nil {
			done(err)
		}
	})
}

// Cancel interrupts the attached session's running turn.
func (s *Store) Cancel() {
	if s.Conv == nil {
		return
	}
	id := s.Conv.ID
	s.async(func() error {
		return s.t.Call("session.cancel", map[string]any{"sessionId": id}, nil)
	}, s.reportErr("cancel"))
}

// LoadCommands refreshes the host slash-command catalog.
func (s *Store) LoadCommands() {
	if s.Conv == nil || !s.t.Has("commands.list") {
		return
	}
	id := s.Conv.ID
	var list []CommandInfo
	s.async(func() error {
		return s.t.Call("commands.list", map[string]any{"agentId": id}, &list)
	}, func(err error) {
		if err == nil && s.Conv != nil && s.Conv.ID == id {
			s.Commands = list
		}
	})
}

// Execute runs one slash command line on the attached session. Its
// output arrives as durable command/run + command/done events.
func (s *Store) Execute(line string) {
	if s.Conv == nil {
		return
	}
	id := s.Conv.ID
	var res json.RawMessage
	s.async(func() error {
		return s.t.Call("commands.execute", map[string]any{
			"agentId":              id,
			"line":                 line,
			"submittedAttachments": []any{},
		}, &res)
	}, func(err error) {
		switch {
		case err != nil:
			s.Status = "command: " + err.Error()
		case len(res) == 0 || string(res) == "null":
			if s.Conv != nil {
				s.Conv.AddLocal(ItemError, "Unknown command: "+line)
			}
		}
	})
}

// Files returns cached @-reference candidates for query, fetching them
// in the background on first use (ok=false while loading).
func (s *Store) Files(query string) ([]FileCandidate, bool) {
	if c, ok := s.files[query]; ok {
		return c, true
	}
	if s.Conv == nil || s.filesAsked[query] || !s.t.Has("fileReferences.list") {
		return nil, false
	}
	s.filesAsked[query] = true
	id, gen := s.Conv.ID, s.gen
	var list []FileCandidate
	s.async(func() error {
		return s.t.Call("fileReferences.list", map[string]any{"agentId": id, "query": query}, &list)
	}, func(err error) {
		if s.gen != gen {
			return
		}
		if len(s.files) >= 40 {
			clear(s.files)
		}
		s.files[query] = list
		delete(s.filesAsked, query)
	})
	return nil, false
}

// ListSessions refreshes Sessions (newest first, subagent children
// excluded) and calls done on the owner goroutine.
func (s *Store) ListSessions(done func(error)) {
	var res struct {
		Items []SessionSummary `json:"items"`
	}
	s.async(func() error {
		return s.t.Call("session.list", map[string]any{}, &res)
	}, func(err error) {
		if err == nil {
			s.Sessions = s.Sessions[:0]
			for _, it := range res.Items {
				if it.Origin == "subagent" || (it.Blank && !s.IncludeBlankSessions) {
					continue
				}
				s.Sessions = append(s.Sessions, it)
			}
		}
		if done != nil {
			done(err)
		}
	})
}

// Rename sets the attached session's title.
func (s *Store) Rename(title string) {
	if s.Conv == nil {
		return
	}
	id := s.Conv.ID
	s.async(func() error {
		return s.t.Call("session.rename", map[string]any{"sessionId": id, "title": title}, nil)
	}, func(err error) {
		if err != nil {
			s.Status = "rename: " + err.Error()
			return
		}
		if s.Conv != nil && s.Conv.ID == id {
			s.Conv.Title = title
		}
	})
}

// Fork copies the attached session up to atSeq (inclusive) into a new
// session and attaches to it (rewind).
func (s *Store) Fork(atSeq int64, done func(error)) {
	if s.Conv == nil {
		return
	}
	id := s.Conv.ID
	var res struct {
		SessionID string `json:"sessionId"`
	}
	s.async(func() error {
		return s.t.Call("session.fork", map[string]any{"sessionId": id, "atSeq": atSeq}, &res)
	}, func(err error) {
		if err == nil {
			err = s.Attach(res.SessionID)
		}
		if err != nil {
			s.Status = "rewind: " + err.Error()
		}
		if done != nil {
			done(err)
		}
	})
}

// openJobs follows the session's background jobs (job/list rows).
func (s *Store) openJobs(id string, gen int) {
	if !s.t.Has("job/list") {
		return
	}
	st, err := s.t.Open("job/list", map[string]any{"sessionId": id})
	if err != nil {
		return
	}
	s.jobFeed = st
	go func() {
		for item := range st.Items() {
			item := item
			s.updates.Push(Update{gen: gen, jobs: &item})
		}
	}()
}

// KillJob requests cancellation of one background job.
func (s *Store) KillJob(jobID string) {
	if s.Conv == nil {
		return
	}
	id := s.Conv.ID
	s.async(func() error {
		return s.t.Call("job/kill", map[string]any{"sessionId": id, "jobId": jobID}, nil)
	}, s.reportErr("kill job"))
}

// LoadReminders refreshes the attached session's scheduled reminders.
func (s *Store) LoadReminders() {
	if s.Conv == nil || s.followingChild || !s.t.Has("schedule/list") {
		return
	}
	id := s.Conv.ID
	var list []Reminder
	s.async(func() error {
		return s.t.Call("schedule/list", map[string]any{"sessionId": id}, &list)
	}, func(err error) {
		if err == nil && s.Conv != nil && s.Conv.ID == id {
			s.Reminders = list
		}
	})
}

// DeleteReminder removes one reminder (schedule/changed refreshes the
// list).
func (s *Store) DeleteReminder(reminderID string) {
	if s.Conv == nil {
		return
	}
	id := s.Conv.ID
	s.async(func() error {
		return s.t.Call("schedule/delete", map[string]any{"sessionId": id, "id": reminderID}, nil)
	}, func(err error) {
		if err != nil {
			s.Status = "delete reminder: " + err.Error()
		}
		s.LoadReminders()
	})
}

// LoadModels lists the models the attached session can switch to.
func (s *Store) LoadModels(done func(error)) {
	if s.Conv == nil {
		return
	}
	conv := s.Conv
	s.modelsLoad++
	ticket := s.modelsLoad
	id := conv.ID
	var list []ModelInfo
	s.async(func() error {
		return s.t.Call("session.models", map[string]any{"sessionId": id}, &list)
	}, func(err error) {
		if s.Conv != conv || ticket != s.modelsLoad {
			return
		}
		if err == nil {
			s.Models = list
		}
		if done != nil {
			done(err)
		}
	})
}

// SelectModel switches the attached session's model (the modelSelection
// projection reflects it).
func (s *Store) SelectModel(provider, model string) {
	if s.Conv == nil {
		return
	}
	conv := s.Conv
	id := conv.ID
	s.async(func() error {
		if provider == "" && model == "" {
			return s.t.Call("session.selectModel", map[string]any{"sessionId": id, "sessionOnly": true, "inheritDefault": true}, nil)
		}
		return s.t.Call("session.selectModel", map[string]any{"sessionId": id, "provider": provider, "model": model}, nil)
	}, func(err error) {
		if s.Conv != conv {
			return
		}
		s.reportErr("model")(err)
		if err == nil {
			s.loadDefaultModel()
		}
	})
}

// Root sessions inherit the live default unless model/selection overrides it.
// Projection next may merely repeat a historical request/header. Children
// retain their independently projected route.
func (s *Store) syncModel() {
	if s.Conv == nil || s.followingChild {
		return
	}
	s.Conv.Model = s.Conv.ModelOverride
	if s.Conv.Model.Model == "" {
		s.Conv.Model = s.DefaultModel
	}
}

func (s *Store) SetDefaultModel(m ModelRef) {
	s.defaultLoad++
	s.DefaultModel = m
	s.syncModel()
}

func (s *Store) loadDefaultModel() {
	if s.Conv == nil || !s.t.Has("session.modelCatalog") {
		return
	}
	conv := s.Conv
	s.defaultLoad++
	ticket := s.defaultLoad
	id := conv.ID
	var cat struct {
		Default *ModelRef `json:"default"`
	}
	s.async(func() error {
		return s.t.Call("session.modelCatalog", map[string]any{"sessionId": id}, &cat)
	}, func(err error) {
		if err == nil && cat.Default != nil && s.Conv == conv && ticket == s.defaultLoad {
			s.SetDefaultModel(*cat.Default)
		}
	})
}

// ModelLabel is the model the attached session will use next.
func (s *Store) ModelLabel() string {
	if s.Conv != nil && s.Conv.Model.Model != "" {
		return s.Conv.Model.Label()
	}
	return s.DefaultModel.Label()
}

func (m ModelRef) Label() string {
	if m.Provider == "" || m.Model == "" {
		return m.Model
	}
	return m.Provider + "/" + m.Model
}

// HeldPreview describes the oldest unconfirmed prompt, including attachment-only messages.
func (c *Conversation) HeldPreview() string {
	if len(c.Held) == 0 {
		return ""
	}
	m := c.Held[0]
	label := m.Source.Metadata.Provider + "/" + m.Source.Metadata.Model
	for _, b := range m.Content {
		if b.Type == "image" || b.Type == "file" {
			label += " [" + b.Type + " " + b.Attachment.Name + "]"
		}
	}
	return label + " · " + strings.Join(strings.Fields(m.Text()), " ")
}

// ResolveHeld acts on the exact occurrence the user saw, never a new queue head.
func (s *Store) ResolveHeld(retry bool) {
	c := s.Conv
	if c == nil || len(c.Held) == 0 || s.followingChild {
		return
	}
	m := c.Held[0]
	action := map[string]string{"kind": "discardRoute"}
	if retry {
		action = map[string]string{"kind": "retryRoute", "provider": c.Model.Provider, "model": c.Model.Model}
	}
	s.queueAction(c, m.ID, action)
}

func (s *Store) ResumeQueue() {
	if c := s.Conv; c != nil && !s.followingChild && !c.Running && c.QueueHead != "" {
		s.queueAction(c, c.QueueHead, map[string]string{"kind": "resumeQueue"})
	}
}

func (s *Store) queueAction(c *Conversation, id string, action map[string]string) {
	req := map[string]any{"sessionId": c.ID, "itemId": id, "action": action}
	s.async(func() error { return s.t.Call("session.updateQueue", req, nil) }, func(err error) {
		if s.Conv != c {
			return
		}
		if err != nil {
			s.Status = err.Error()
		} else {
			s.Status = ""
		}
	})
}
