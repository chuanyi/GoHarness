package cordis_test

// M3 logging tests: per-fiber named loggers, effect-bound exporters, the
// ring buffer, the intercept overlay (name/level), and framework logs
// routed through the tree handler.

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"gocordis/cordis"
)

// recordHandler captures handled records.
type recordHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}
func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordHandler) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.records)
}

func (h *recordHandler) fiberNames() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	names := make([]string, 0, len(h.records))
	for _, r := range h.records {
		names = append(names, attrString(r, "fiber"))
	}
	return names
}

func attrString(r slog.Record, key string) string {
	var found string
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			found = a.Value.String()
			return false
		}
		return true
	})
	return found
}

// The fiber's own logger is named after the plugin; an explicit name wins.
func TestLoggerNamedByFiber(t *testing.T) {
	ctx := cordis.New()
	capture := &recordHandler{}
	if _, err := ctx.LoggerExporter(capture); err != nil {
		t.Fatal(err)
	}
	mount(t, ctx, &cordis.Plugin{
		Name: "named-plugin",
		Apply: func(ctx *cordis.Context, _ any) error {
			ctx.Logger().Info("hello")
			ctx.Logger("explicit").Info("override")
			return nil
		},
	})
	names := capture.fiberNames()
	if len(names) != 2 || names[0] != "named-plugin" || names[1] != "explicit" {
		t.Fatalf("captured fiber names = %v, want [named-plugin explicit]", names)
	}
}

// Exporters are effects: they capture while their fiber lives, stop when it
// unloads, and can be removed early with the disposer.
func TestLoggerExporterLifecycle(t *testing.T) {
	ctx := cordis.New()
	capture := &recordHandler{}
	var dispose func() error
	f := mount(t, ctx, &cordis.Plugin{
		Name: "exporting",
		Apply: func(ctx *cordis.Context, _ any) error {
			var err error
			dispose, err = ctx.LoggerExporter(capture)
			return err
		},
	})
	ctx.Logger("exporting").Info("first")
	if capture.count() != 1 {
		t.Fatalf("records while mounted = %d, want 1", capture.count())
	}
	if err := f.Dispose(); err != nil {
		t.Fatal(err)
	}
	ctx.Logger("after").Info("second")
	if capture.count() != 1 {
		t.Fatalf("records after unload = %d, want 1 (exporter must be gone)", capture.count())
	}
	// Early disposal via the returned disposer.
	f2 := mount(t, ctx, &cordis.Plugin{
		Name: "exporting2",
		Apply: func(ctx *cordis.Context, _ any) error {
			var err error
			dispose, err = ctx.LoggerExporter(capture)
			return err
		},
	})
	if err := dispose(); err != nil {
		t.Fatal(err)
	}
	ctx.Logger("x").Info("third")
	if capture.count() != 1 {
		t.Fatalf("records after explicit dispose = %d, want 1", capture.count())
	}
	_ = f2
}

// The ring buffer keeps the last N records (upstream logger.buffer).
func TestLoggerBufferRing(t *testing.T) {
	withLogs(t, func(_ *logBuf) { // swallow the default handler output
		ctx := cordis.New()
		for range 1100 {
			ctx.Logger("spam").Info("message")
		}
		buf := ctx.LoggerBuffer()
		if len(buf) != 1024 {
			t.Fatalf("buffer length = %d, want 1024 (ring)", len(buf))
		}
	})
}

// The intercept overlay renames loggers and gates their level.
func TestLoggerInterceptOverlay(t *testing.T) {
	ctx := cordis.New()
	capture := &recordHandler{}
	if _, err := ctx.LoggerExporter(capture); err != nil {
		t.Fatal(err)
	}
	sub := ctx.Intercept("logger", map[string]any{"name": "custom"})
	sub.Logger().Info("from-sub")
	if names := capture.fiberNames(); len(names) != 1 || names[0] != "custom" {
		t.Fatalf("intercepted name = %v, want [custom]", names)
	}

	// Level gate: with level 0 (error), info records are dropped.
	gated := ctx.Intercept("logger", map[string]any{"name": "gated", "level": 0})
	before := capture.count()
	gated.Logger().Info("dropped")
	gated.Logger().Error("kept")
	if capture.count() != before+1 {
		t.Fatalf("records after gated logs = %d, want %d (info dropped, error kept)", capture.count(), before+1)
	}
}

// Framework logs (plugin failures etc.) route through the tree handler, so
// exporters see them without touching slog.Default.
func TestFrameworkLogsReachExporter(t *testing.T) {
	withLogs(t, func(_ *logBuf) {
		ctx := cordis.New()
		capture := &recordHandler{}
		if _, err := ctx.LoggerExporter(capture); err != nil {
			t.Fatal(err)
		}
		mount(t, ctx, &cordis.Plugin{
			Name: "failing",
			Apply: func(ctx *cordis.Context, _ any) error {
				return errors.New("boom")
			},
		})
		found := false
		capture.mu.Lock()
		for _, r := range capture.records {
			if strings.Contains(r.Message, "plugin failed") {
				found = true
				break
			}
		}
		capture.mu.Unlock()
		if !found {
			t.Fatalf("framework error log not captured, records = %v", capture.records)
		}
	})
}
