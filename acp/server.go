package acphost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"go-harness/tui/client"
	"go-harness/util/crypto"
)

// readyWait bounds how long session setup waits for the follow stream's
// first snapshot.
const readyWait = 30 * time.Second

// Server is the ACP agent. One process serves one client connection.
type Server struct {
	t   client.Transport
	cfg Config
	log *slog.Logger
	mcp *mcpPool

	conn *acp.AgentSideConnection

	mu       sync.Mutex
	sessions map[string]*session
	prompts  map[string]string // session id → the client's system prompt
	stopEv   func()
	closed   bool
}

var (
	_ acp.Agent       = (*Server)(nil)
	_ acp.AgentLoader = (*Server)(nil)
)

// NewServer builds a server over a host transport.
func NewServer(t client.Transport, cfg Config, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{t: t, cfg: cfg, log: log, sessions: map[string]*session{}, prompts: map[string]string{}}
}

// Serve runs the ACP connection over in/out until the peer closes it.
// out must carry nothing but protocol messages.
func (s *Server) Serve(in io.Reader, out io.Writer) error {
	ch, stop, err := s.t.Events()
	if err != nil {
		return fmt.Errorf("acp: events: %w", err)
	}
	s.mu.Lock()
	if s.conn != nil {
		s.mu.Unlock()
		stop()
		return errors.New("acp: already serving")
	}
	s.conn = acp.NewAgentSideConnection(s, out, in)
	// No SetLogger: the SDK reads its logger from goroutines NewAgentSideConnection
	// already started (a data race); its diagnostics go to slog.Default (stderr).
	s.stopEv = stop
	s.mu.Unlock()
	go s.events(ch)
	<-s.conn.Done()
	s.Close()
	return nil
}

// Close ends every session actor (the harness sessions stay persisted).
func (s *Server) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	sessions := s.sessions
	s.sessions = map[string]*session{}
	stop := s.stopEv
	s.mu.Unlock()
	for _, ss := range sessions {
		ss.close()
	}
	if stop != nil {
		stop()
	}
	if s.mcp != nil {
		s.mcp.close()
	}
}

// promptFor is the systemPrompt section text for one agent (= session).
func (s *Server) promptFor(agentID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prompts[agentID]
}

func (s *Server) session(id acp.SessionId) (*session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.sessions[string(id)]; ss != nil {
		return ss, nil
	}
	return nil, acp.NewInvalidParams(map[string]any{"error": "unknown session " + string(id)})
}

// events routes host waterfall asks to the session they belong to.
func (s *Server) events(ch <-chan client.EventFrame) {
	for f := range ch {
		if f.Type != "waterfall" {
			continue
		}
		switch f.Event {
		case "approval/request", "user-questions/request":
		default:
			continue
		}
		agent := f.AgentID
		if agent == "" {
			var req struct {
				AgentID string `json:"agentId"`
				Agent   string `json:"agent"`
			}
			_ = json.Unmarshal(f.Request, &req)
			agent = req.AgentID
			if agent == "" {
				agent = req.Agent
			}
		}
		s.mu.Lock()
		ss := s.sessions[agent]
		s.mu.Unlock()
		if ss == nil {
			continue // another client's session (or none): leave it to them
		}
		go ss.onAsk(f)
	}
}

// ---- meta ----

// sessionMeta is what go-harness reads from session/new and session/load
// _meta (docs/acp.md): the client's system prompt (appended to the
// harness prompt), and the model route.
type sessionMeta struct {
	SystemPrompt    string
	Model           string // "provider/model" or a bare model id
	ReasoningEffort string
}

func parseMeta(m map[string]any) sessionMeta {
	var out sessionMeta
	switch v := m["systemPrompt"].(type) {
	case string:
		out.SystemPrompt = v
	case map[string]any: // claude-code-acp's {append: "..."}
		out.SystemPrompt, _ = v["append"].(string)
	}
	out.Model, _ = m["model"].(string)
	out.ReasoningEffort, _ = m["reasoningEffort"].(string)
	out.SystemPrompt = strings.TrimSpace(out.SystemPrompt)
	out.Model = strings.TrimSpace(out.Model)
	return out
}

// ---- acp.Agent ----

// Initialize implements acp.Agent.
func (s *Server) Initialize(_ context.Context, p acp.InitializeRequest) (acp.InitializeResponse, error) {
	title := "go-harness"
	return acp.InitializeResponse{
		ProtocolVersion: acp.ProtocolVersionNumber,
		AgentCapabilities: acp.AgentCapabilities{
			LoadSession:        true,
			McpCapabilities:    acp.McpCapabilities{Http: true},
			PromptCapabilities: acp.PromptCapabilities{EmbeddedContext: true},
		},
		AgentInfo:   &acp.Implementation{Name: "go-harness", Title: &title, Version: Version},
		AuthMethods: []acp.AuthMethod{},
	}, nil
}

// Version is reported in initialize (set by the CLI).
var Version = "dev"

// Authenticate implements acp.Agent (no authentication methods).
func (s *Server) Authenticate(context.Context, acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, nil
}

// NewSession implements acp.Agent.
func (s *Server) NewSession(_ context.Context, p acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	if !filepath.IsAbs(p.Cwd) {
		return acp.NewSessionResponse{}, acp.NewInvalidParams(map[string]any{"error": "cwd must be an absolute path"})
	}
	id := "session-" + crypto.RandomUUID()
	if err := s.open(id, p.Cwd, p.McpServers, parseMeta(p.Meta), false); err != nil {
		return acp.NewSessionResponse{}, err
	}
	s.log.Info("acp: session created", "session", id, "cwd", p.Cwd, "mcpServers", len(p.McpServers))
	return acp.NewSessionResponse{SessionId: acp.SessionId(id)}, nil
}

// LoadSession implements acp.AgentLoader: it resumes a persisted harness
// session and replays its conversation as session/update before
// answering.
func (s *Server) LoadSession(_ context.Context, p acp.LoadSessionRequest) (acp.LoadSessionResponse, error) {
	id := string(p.SessionId)
	if err := s.t.Call("session.history", map[string]any{
		"address": map[string]any{"kind": "session", "sessionId": id}, "maxMessages": 1,
	}, nil); err != nil {
		return acp.LoadSessionResponse{}, acp.NewInvalidParams(map[string]any{"error": "session " + id + " not found"})
	}
	if err := s.open(id, p.Cwd, p.McpServers, parseMeta(p.Meta), true); err != nil {
		return acp.LoadSessionResponse{}, err
	}
	s.log.Info("acp: session loaded", "session", id)
	return acp.LoadSessionResponse{}, nil
}

// open prepares a session (prompt, MCP servers, host session, model,
// preset) and starts its follow actor; replay re-sends the conversation.
func (s *Server) open(id, cwd string, servers []acp.McpServer, meta sessionMeta, replay bool) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("acp: server closed")
	}
	old := s.sessions[id]
	delete(s.sessions, id)
	s.prompts[id] = meta.SystemPrompt
	s.mu.Unlock()
	if old != nil { // loaded again: the newer load replaces the actor
		old.close()
	}
	fail := func(err error) error {
		s.mu.Lock()
		delete(s.prompts, id)
		s.mu.Unlock()
		s.mcp.releaseAll(id)
		return err
	}
	if err := s.mcp.acquire(id, servers); err != nil {
		return fail(acp.NewInternalError(map[string]any{"error": err.Error()}))
	}
	req := map[string]any{"sessionId": id}
	if cwd != "" {
		req["cwd"] = cwd
	}
	if err := s.t.Call("session.create", req, nil); err != nil {
		return fail(acp.NewInternalError(map[string]any{"error": "session.create: " + err.Error()}))
	}
	if meta.Model != "" {
		if err := s.selectModel(id, meta.Model, meta.ReasoningEffort); err != nil {
			return fail(acp.NewInvalidParams(map[string]any{"error": err.Error()}))
		}
	}
	if s.cfg.PermissionPreset != "" {
		if err := s.t.Call("commands.execute", map[string]any{
			"agentId": id, "line": "/permission " + s.cfg.PermissionPreset, "submittedAttachments": []any{},
		}, nil); err != nil {
			s.log.Warn("acp: permission preset failed", "session", id, "preset", s.cfg.PermissionPreset, "err", err)
		}
	}
	ss := newSession(s, id, replay)
	s.mu.Lock()
	s.sessions[id] = ss
	s.mu.Unlock()
	ss.start()
	select {
	case <-ss.ready:
	case <-time.After(readyWait):
		s.mu.Lock()
		delete(s.sessions, id)
		s.mu.Unlock()
		ss.close()
		return fail(acp.NewInternalError(map[string]any{"error": "session follow stream did not open"}))
	}
	return nil
}

// selectModel routes the session: "provider/model", or a model id looked
// up in the session's model list.
func (s *Server) selectModel(id, model, effort string) error {
	provider, name, ok := strings.Cut(model, "/")
	if !ok {
		var list []client.ModelInfo
		if err := s.t.Call("session.models", map[string]any{"sessionId": id}, &list); err != nil {
			return fmt.Errorf("model %q: %w", model, err)
		}
		provider, name = "", model
		for _, m := range list {
			if m.ID == model {
				provider = m.Provider
				break
			}
		}
		if provider == "" {
			return fmt.Errorf("model %q is not available (use provider/model)", model)
		}
	}
	req := map[string]any{"sessionId": id, "provider": provider, "model": name}
	if effort != "" {
		req["reasoningEffort"] = effort
	}
	if err := s.t.Call("session.selectModel", req, nil); err != nil {
		return fmt.Errorf("model %q: %w", model, err)
	}
	return nil
}

// Prompt implements acp.Agent: one turn, answered when it ends.
func (s *Server) Prompt(ctx context.Context, p acp.PromptRequest) (acp.PromptResponse, error) {
	ss, err := s.session(p.SessionId)
	if err != nil {
		return acp.PromptResponse{}, err
	}
	parts := promptParts(p.Prompt)
	if len(parts) == 0 {
		return acp.PromptResponse{}, acp.NewInvalidParams(map[string]any{"error": "empty prompt"})
	}
	return ss.prompt(ctx, parts)
}

// Cancel implements acp.Agent.
func (s *Server) Cancel(_ context.Context, p acp.CancelNotification) error {
	ss, err := s.session(p.SessionId)
	if err != nil {
		return nil // nothing to cancel
	}
	ss.cancel()
	return nil
}

// SetSessionMode implements acp.Agent (no modes advertised).
func (s *Server) SetSessionMode(context.Context, acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, acp.NewMethodNotFound(acp.AgentMethodSessionSetMode)
}

// SetSessionConfigOption implements acp.Agent (no options advertised).
func (s *Server) SetSessionConfigOption(context.Context, acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, acp.NewMethodNotFound(acp.AgentMethodSessionSetConfigOption)
}

// ListSessions implements acp.Agent (capability not advertised).
func (s *Server) ListSessions(context.Context, acp.ListSessionsRequest) (acp.ListSessionsResponse, error) {
	return acp.ListSessionsResponse{}, acp.NewMethodNotFound(acp.AgentMethodSessionList)
}

// ResumeSession implements acp.Agent (session/load is the resume path).
func (s *Server) ResumeSession(context.Context, acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, acp.NewMethodNotFound(acp.AgentMethodSessionResume)
}

// CloseSession implements acp.Agent (capability not advertised).
func (s *Server) CloseSession(context.Context, acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	return acp.CloseSessionResponse{}, acp.NewMethodNotFound(acp.AgentMethodSessionClose)
}

// Logout implements acp.Agent.
func (s *Server) Logout(context.Context, acp.LogoutRequest) (acp.LogoutResponse, error) {
	return acp.LogoutResponse{}, acp.NewMethodNotFound(acp.AgentMethodLogout)
}
