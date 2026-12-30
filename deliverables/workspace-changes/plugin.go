// Package workspacechanges is the Go port of @deepseek-ai/dsh-workspace-changes:
// it summarizes the files each top-level turn changed from git working-tree
// snapshots taken at turn start and turn end, plus whole-file captures taken
// around each file-tool edit for paths git does not cover, and serves each
// listed file's before-and-after comparison on demand. Each summary is
// announced by a `workspace/changes` Session event carrying only the turn
// number; summaries and comparisons are served through the
// `workspaceChanges` service until the Session is disposed. Outside a git
// repository, or without git, the summary lists file-tool edits only.
//
// Go adaptation: dsh records inside an async agent/turn-stopping listener
// and captures inside an async tools/pre-execute listener; gocordis
// dispatches both under the scheduler lock, so the loop and the tool
// runtime call this service through lock-free hooks instead
// (agent.TurnStoppingHook, tools.PreRunHook).
package workspacechanges

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	"go-harness/core/tools"
)

// ServiceName is the ctx service key (dsh ctx.workspaceChanges); it equals
// agent.TurnStoppingHookService.
const ServiceName = "workspaceChanges"

// Config bounds snapshots, captures, and comparisons (dsh Config).
type Config struct {
	TimeoutMs      int
	OutputMaxBytes int
	MaxFiles       int
	MaxFileBytes   int
	DiffTimeoutMs  int
}

// DefaultConfig mirrors the dsh schema defaults.
func DefaultConfig() Config {
	return Config{TimeoutMs: 30_000, OutputMaxBytes: 8 * 1024 * 1024, MaxFiles: 500, MaxFileBytes: 2 * 1024 * 1024, DiffTimeoutMs: 100}
}

func parseConfig(raw any) (Config, error) {
	cfg := DefaultConfig()
	m, _ := raw.(map[string]any)
	for _, f := range []struct {
		key string
		dst *int
	}{
		{"timeoutMs", &cfg.TimeoutMs}, {"outputMaxBytes", &cfg.OutputMaxBytes}, {"maxFiles", &cfg.MaxFiles},
		{"maxFileBytes", &cfg.MaxFileBytes}, {"diffTimeoutMs", &cfg.DiffTimeoutMs},
	} {
		v, present := m[f.key]
		if !present {
			continue
		}
		n, ok := intOf(v)
		if !ok || n < 1 {
			return cfg, fmt.Errorf("workspace-changes requires a positive integer %s", f.key)
		}
		*f.dst = n
	}
	return cfg, nil
}

func intOf(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if x != float64(int(x)) {
			return 0, false
		}
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	}
	return 0, false
}

// Service is the ctx service "workspaceChanges" (dsh WorkspaceChanges).
type Service struct {
	store *session.Store
	env   *recorderEnv

	mu        sync.Mutex
	recorders map[string]*recorder
	draining  sync.WaitGroup
	done      chan struct{}
}

// NewService builds the service; git is resolved lazily on first use.
func NewService(store *session.Store, cfg Config, warn func(string)) *Service {
	var once sync.Once
	var runner *gitRunner
	gitFn := func() *gitRunner {
		once.Do(func() {
			exe, err := exec.LookPath("git")
			if err != nil {
				warn("workspace-changes: git is unavailable; only file-tool edits are summarized")
				return
			}
			runner = &gitRunner{executable: exe, timeout: time.Duration(cfg.TimeoutMs) * time.Millisecond, outputMaxBytes: cfg.OutputMaxBytes}
		})
		return runner
	}
	storage, err := openSnapshots(os.TempDir(), warn)
	if err != nil {
		warn("workspace-changes: storage: " + err.Error())
	}
	return &Service{
		done:  make(chan struct{}),
		store: store,
		env: &recorderEnv{
			git: gitFn, storage: storage, maxFiles: cfg.MaxFiles, maxFileBytes: cfg.MaxFileBytes,
			diffTimeout: time.Duration(cfg.DiffTimeoutMs) * time.Millisecond, warn: warn,
		},
		recorders: map[string]*recorder{},
	}
}

// Summary is the summary one `workspace/changes` event announced; false
// once its Session was disposed or when this Host never recorded it.
func (s *Service) Summary(sessionID string, seq int64) (Summary, bool) {
	r := s.get(sessionID)
	if r == nil {
		return Summary{}, false
	}
	return r.summary(seq)
}

// Diff compares one listed file's contents at turn start and turn end; nil
// once its Session was disposed, when this Host never recorded it, or when
// no file has that index. An error means a snapshot read failed.
func (s *Service) Diff(ctx context.Context, sessionID string, seq int64, index int) (*FileDiff, error) {
	r := s.get(sessionID)
	if r == nil {
		return nil, nil
	}
	return r.diff(ctx, seq, index)
}

// TurnStopping records a stopping turn's changes before turn/end
// (agent.TurnStoppingHook).
func (s *Service) TurnStopping(_ context.Context, sessionID string, turn int) {
	if r := s.get(sessionID); r != nil {
		r.stopping(turn)
	}
}

func (s *Service) get(sessionID string) *recorder {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recorders[sessionID]
}

// eligible is the working directory of a top-level Session; subagent
// children and Sessions without a working directory are not recorded.
func eligible(h session.Header) string {
	if h.Origin == "subagent" || h.DelegationDepth > 0 {
		return ""
	}
	return h.Cwd
}

// onEvent routes turn and tool-result events to the recorders. It runs
// under the scheduler lock, so it only queues work.
func (s *Service) onEvent(p session.EventPayload) {
	switch p.Event.Type {
	case "turn/start", "tool/result", "turn/end":
	default:
		return
	}
	data, _ := p.Event.Data.(map[string]any)
	turn, _ := intOf(data["turn"])
	if p.Event.Type == "turn/start" {
		r := s.get(p.SessionID)
		if r == nil {
			sess, ok := s.store.Get(p.SessionID)
			if !ok {
				return
			}
			cwd := eligible(sess.Header())
			if cwd == "" {
				return
			}
			s.mu.Lock()
			if s.recorders == nil {
				s.mu.Unlock()
				return
			}
			if r = s.recorders[p.SessionID]; r == nil {
				r = newRecorder(sess, cwd, s.env)
				s.recorders[p.SessionID] = r
			}
			s.mu.Unlock()
		}
		r.start(turn)
		return
	}
	r := s.get(p.SessionID)
	if r == nil {
		return
	}
	if p.Event.Type == "tool/result" {
		r.observe(turn, p.Event.Seq, data)
	} else {
		r.end(turn)
	}
}

// forget drops a disposed Session's recorder. Disposal waits for the
// recorder's worker, which may need the scheduler lock, so it runs apart
// from the (locked) session/disposed dispatch.
func (s *Service) forget(sessionID string) {
	s.mu.Lock()
	r := s.recorders[sessionID]
	delete(s.recorders, sessionID)
	if r != nil {
		r.cancel()
		s.draining.Go(r.dispose)
	}
	s.mu.Unlock()
}

// beforeToolRun captures the path a file tool is about to mutate and waits
// for pending work, so a snapshot or capture never races the mutation.
func (s *Service) beforeToolRun(input tools.ExecutionInput) {
	if input.Session == nil {
		return
	}
	if r := s.get(input.Session.ID()); r != nil {
		r.capture(input)
		r.settled()
	}
}

// stop seals admission under the same lock as forget. Workers may need
// Cordis to finish appending, so never join them under its scheduler lock.
func (s *Service) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recorders == nil {
		return
	}
	for _, r := range s.recorders {
		r.cancel()
		s.draining.Go(r.dispose)
	}
	s.recorders = nil
	go func() {
		defer close(s.done)
		s.draining.Wait()
		if err := s.env.storage.close(); err != nil {
			s.env.warn("workspace-changes: cleanup: " + err.Error())
		}
	}()
}

// Close waits for all workers, including previously detached sessions.
func (s *Service) Close() { s.stop(); <-s.done }

// Plugin mounts the service and its observers.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "workspace-changes",
		Inject: []string{"sessions", "tools"},
		Apply: func(ctx *cordis.Context, config any) error {
			cfg, err := parseConfig(config)
			if err != nil {
				return err
			}
			store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
			if !ok {
				return fmt.Errorf("workspace-changes: sessions service missing")
			}
			rt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return fmt.Errorf("workspace-changes: tools service missing")
			}
			logger := ctx.Logger()
			svc := NewService(store, cfg, func(msg string) { logger.Warn(msg) })
			if err := ctx.EffectAsync(func() (func() error, error) {
				return func() error { svc.Close(); return nil }, nil
			}); err != nil {
				svc.stop()
				return err
			}
			if _, err := cordis.On(ctx, session.SessionEvent, svc.onEvent); err != nil {
				return err
			}
			if _, err := cordis.On(ctx, session.SessionDisposed, func(p session.DisposedPayload) { svc.forget(p.SessionID) }); err != nil {
				return err
			}
			removeHook := rt.AddPreRunHook(svc.beforeToolRun)
			if _, err := ctx.Provide(ServiceName, svc, nil); err != nil {
				removeHook()
				return err
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					removeHook()
					svc.stop()
					return nil
				}, nil
			})
		},
	}
}

func init() { loader.Register("workspace-changes", Plugin()) }
