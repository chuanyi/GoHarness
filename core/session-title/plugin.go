package sessiontitle

// Plugin mount. Mirrors core/compaction-basic: init() registers the factory
// with the loader, boot/register.go blank-imports the package, and cordis.yml
// decides whether it is actually mounted.

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	"go-harness/llm/llm"
)

func init() { loader.Register("session-title", Plugin()) }

// Plugin mounts the session-title service (dsh: SessionTitleService, static
// inject = ['sessions'], with the llm provider registered alongside).
//
// Ordering note: nothing needs this plugin to appear at a particular place in
// cordis.yml. Inject holds the fiber PENDING until "sessions" and "llm" are
// provided, and host/apiproxy deliberately does NOT resolve "sessionTitle" as
// a service — it imports only this package's pure functions. So there is no
// repeat of the subagent-before-apiproxy ordering trap.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "session-title",
		Inject: []string{"sessions", "llm"},
		Apply: func(ctx *cordis.Context, config any) error {
			store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
			if !ok {
				return fmt.Errorf("session-title: sessions service missing")
			}
			llmrt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
			if !ok {
				return fmt.Errorf("session-title: llm service missing")
			}
			cfg, err := resolveConfig(asMap(config))
			if err != nil {
				return err
			}
			svc := &Service{
				ctx:    ctx,
				store:  store,
				llmrt:  llmrt,
				cfg:    cfg,
				states: map[string]*sessionState{},
				jobs:   make(chan job, jobQueueSize),
			}
			if err = ctx.Go(svc.run); err != nil {
				return err
			}
			// 会话释放：撤掉状态并作废在途的模型修订。
			if _, err = cordis.On(ctx, session.SessionDisposed, func(p session.DisposedPayload) {
				svc.forget(p.SessionID)
			}); err != nil {
				return err
			}
			if _, err = cordis.On(ctx, session.SessionEvent, svc.onEvent); err != nil {
				return err
			}
			// fiber 卸载时取消所有在途调用（worker 自身由 ctx.Go 收口）。
			if err = ctx.Effect(func() (func() error, error) {
				return func() error { svc.cancelAll(); return nil }, nil
			}); err != nil {
				return err
			}
			_, err = ctx.Provide("sessionTitle", svc, nil)
			return err
		},
	}
}

// forget drops one session's bookkeeping and cancels its in-flight revision.
func (s *Service) forget(id string) {
	s.mu.Lock()
	st := s.states[id]
	delete(s.states, id)
	s.mu.Unlock()
	if st != nil && st.cancel != nil {
		st.cancel()
	}
}

// cancelAll aborts every in-flight model revision (fiber unload).
func (s *Service) cancelAll() {
	s.mu.Lock()
	cancels := make([]func(), 0, len(s.states))
	for _, st := range s.states {
		if st.cancel != nil {
			cancels = append(cancels, st.cancel)
			st.cancel = nil
		}
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func asMap(config any) map[string]any {
	if m, ok := config.(map[string]any); ok {
		return m
	}
	return nil
}
