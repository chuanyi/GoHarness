package sessionprojectioncache

// Plugin mount for session-projection-cache.

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	storagedomain "go-harness/core/storage-domain"
)

func init() { loader.Register(PluginName, Plugin()) }

// Plugin returns the cordis plugin factory for session-projection-cache
// (dsh: name='session-projection-cache',
// inject=['storageDomain','sessionProjections','sessions'],
// provide='sessionProjectionCache').
//
// Note on cordis.yml ordering: this plugin must run AFTER session +
// session-projection (so their services exist) and AFTER storage-domain
// (so storageDomain.open succeeds). It may run BEFORE any controller
// that consumes ctx.sessionProjectionCache — controllers read the
// service handle when they need it.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Inject: []string{
			"storageDomain",
			"sessionProjections",
			"sessions",
		},
		Apply: apply,
	}
}

func apply(ctx *cordis.Context, config any) error {
	cfg, err := resolveConfig(config)
	if err != nil {
		return err
	}
	facility, ok := cordis.GetAs[*storagedomain.Facility](ctx, storagedomain.ServiceName)
	if !ok {
		return fmt.Errorf("%s: storageDomain service missing", PluginName)
	}
	proj, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if !ok {
		return fmt.Errorf("%s: sessionProjections service missing", PluginName)
	}
	store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
	if !ok {
		return fmt.Errorf("%s: sessions service missing", PluginName)
	}
	domain, err := facility.Open(Spec())
	if err != nil {
		return fmt.Errorf("%s: open domain: %w", PluginName, err)
	}
	table, err := domain.Table(TableSessions)
	if err != nil {
		_ = domain.Close()
		return fmt.Errorf("%s: open table: %w", PluginName, err)
	}
	svc := &Service{
		ctx:    ctx,
		proj:   proj,
		store:  store,
		domain: domain,
		table:  table,
		dirty:  map[string]int{},
		known:  map[string]*session.Session{},
	}
	svc.installListeners(cfg)
	if _, err := ctx.Provide(ServiceName, svc, nil); err != nil {
		_ = domain.Close()
		return err
	}
	return nil
}

// installListeners wires session/created, session/event,
// session/disposed. The event handlers run under the scheduler lock and
// must be O(1): they bump a counter, arm no timers, and trigger
// `Service.Write` (which itself schedules its IO on a worker
// goroutine).
//
// Mandatory-point Writes (creation, turn/end, disposal) call
// `writeSync` directly instead of `Write` — this is intentional.
// `Write` spawns a goroutine; under scheduler contention the goroutine
// may run AFTER the listener has returned, racing the next event's
// write for the FIFO slot and leaving stale records in the table.
// `writeSync` runs synchronously in the listener's goroutine, so by
// the time the listener returns, the enqueue has happened and the
// listener-driven Write lands in FIFO order before the next event
// triggers a subsequent Write. The IO work still happens on the
// storage-domain writer goroutine (writeCh), not synchronously on the
// scheduler lock — writeSync just guarantees the enqueue position.
func (s *Service) installListeners(cfg Config) {
	_, _ = cordis.On(s.ctx, session.SessionCreated, func(p session.CreatedPayload) {
		if p.Session == nil {
			return
		}
		s.remember(p.Session)
		_ = s.writeSync(p.Session) // creation mandatory point
	})
	_, _ = cordis.On(s.ctx, session.SessionEvent, func(p session.EventPayload) {
		sess, ok := s.store.Get(p.SessionID)
		if !ok {
			// Race: disposed between event emit and our listener. The
			// cached snapshot + dirty counter are already cleared by
			// the dispose listener.
			return
		}
		s.remember(sess)
		ev := p.Event
		if ev.Type == EventTypeTurnEnd {
			_ = s.writeSync(sess) // turn/end mandatory point
			return
		}
		s.mu.Lock()
		s.dirty[p.SessionID]++
		pending := s.dirty[p.SessionID]
		s.mu.Unlock()
		if pending >= cfg.WriteEveryEvents {
			_ = s.writeSync(sess)
		}
	})
	_, _ = cordis.On(s.ctx, session.SessionDisposed, func(p session.DisposedPayload) {
		// Store has already removed the session by the time this
		// fires — keep our own reference so the mandatory dispose
		// write still has the session's header + checkpoint rows.
		s.mu.Lock()
		sess := s.known[p.SessionID]
		delete(s.known, p.SessionID)
		s.mu.Unlock()
		if sess == nil {
			return
		}
		_ = s.writeSync(sess) // disposal mandatory point
		s.markClean(p.SessionID)
	})
}

// remember stores the live Session reference for the disposed-listener
// path (store.Get returns nil after Dispose removes it).
func (s *Service) remember(sess *session.Session) {
	s.mu.Lock()
	s.known[sess.ID()] = sess
	s.mu.Unlock()
}

// resolveConfig parses the loader config map (dsh Config:
// { writeEveryEvents }).
func resolveConfig(config any) (Config, error) {
	cfg := Config{WriteEveryEvents: 200}
	m, ok := config.(map[string]any)
	if !ok {
		return cfg, nil
	}
	if v, ok := m["writeEveryEvents"].(int); ok {
		if v < 1 {
			return cfg, fmt.Errorf("%s: writeEveryEvents must be >= 1, got %d", PluginName, v)
		}
		cfg.WriteEveryEvents = v
	}
	return cfg, nil
}
