// Package sessionquerysqlite Go port of dsh session-query-sqlite.
//
// Plugin entry: registers ctx.sessionQuerySqlite (consumed by
// interaction/tool-session-query). Mounts the SQLite-backed FTS5
// engine.
//
// Load order:
//   - session-persistence (optional; if absent, the engine indexes
//     live sessions only — search still works)
//   - sessions (required)
//   - tools (required for tool-session-query's consumer)
//
// Lifecycle:
//   - At apply(): open the database (openAt: startup) and provide the
//     service. Corpus sync is pull-only (dsh parity): SearchSessions /
//     SearchEvents reconcile right before querying; nothing listens to
//     session events.
//   - At dispose(): close the engine (drains in-flight, closes DB).
package sessionquerysqlite

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session-persistence"
)

// LoaderName is the cordis plugin id (cordis.yml uses this).
const LoaderName = "session-query-sqlite"

// ServiceName is the cordis service key under this.ctx.
const ServiceName = "sessionQuerySqlite"

// DefaultLimit is the dsh parity default page size.
const DefaultLimit = 20

// MaxLimit is the dsh parity max page size.
const MaxLimit = 100

// DefaultSnippetChars is the dsh parity snippet length cap.
const DefaultSnippetChars = 240

// Plugin returns the cordis plugin definition. cordis.yml mounts this
// after session-persistence + session-projection (the latter for
// surface fold coherence) and before tool-session-query.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: LoaderName,
		Inject: []string{
			"sessions",
		},
		Apply: apply,
	}
}

func apply(ctx *cordis.Context, config any) error {
	homeDir := ""
	if h, ok := cordis.GetAs[homeProvider](ctx, "home"); ok && h != nil {
		homeDir = h.DirPath()
	}
	cfg, err := resolveConfig(config, homeDir)
	if err != nil {
		return fmt.Errorf("session-query-sqlite: %w", err)
	}
	ctx.Logger("session-query-sqlite").Info("applying config",
		"path", cfg.Path,
		"openAt", string(cfg.OpenAt),
		"journalMode", string(cfg.JournalMode),
	)

	eng := NewEngine(ctx, cfg)

	// Optional persistence binding.
	if p, ok := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence"); ok && p != nil {
		eng.SetPersistence(p)
	}

	// Reopen the engine eagerly when OpenAt is startup. First-search
	// and never cases defer until the first call.
	if cfg.OpenAt == OpenAtStartup {
		if err := eng.Open(); err != nil {
			ctx.Logger("session-query-sqlite").Error("open failed", "error", err.Error())
			return fmt.Errorf("session-query-sqlite: open: %w", err)
		}
		ctx.Logger("session-query-sqlite").Info("search-index ready", "path", cfg.Path)
	}

	// Provide the service handle so tool-session-query + the wire
	// handler can reach the engine.
	if _, err := ctx.Provide(ServiceName, eng, nil); err != nil {
		_ = eng.Close()
		return err
	}

	// No corpus-sync listeners: like dsh, the index reconciles on demand
	// before each search (search.go), so idle sessions cost nothing.
	return ctx.EffectAsync(func() (func() error, error) {
		return func() error {
			_ = eng.Close()
			return nil
		}, nil
	})
}

func init() { loader.Register(LoaderName, Plugin()) }
