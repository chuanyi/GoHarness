package cordis

import (
	"context"
	"log/slog"
	"sync"
)

// Logging follows the upstream LoggerService shape through slog. The tree
// owns one fan-out handler: the ring buffer (the upstream logger.buffer),
// the current default slog handler (resolved per call, so slog.SetDefault
// works at any time), and every effect-registered exporter. ctx.Logger
// returns a child logger named after the fiber with the intercept("logger")
// overlay (name override, level gate) applied.

// LoggerConfig is the intercept overlay for logging (the upstream
// Intercept.logger shape). Level uses the upstream 0-3 scale: error, warn,
// info, debug; the default is 2 (info) — debug records are dropped unless
// raised.
type LoggerConfig struct {
	Name  string `json:"name" yaml:"name"`
	Level int    `json:"level" yaml:"level"`
}

// loggerConfig extracts a LoggerConfig from a merged intercept layer.
func loggerConfig(cfg any) LoggerConfig {
	out := LoggerConfig{Level: 2} // upstream default
	m, ok := cfg.(map[string]any)
	if !ok {
		return out
	}
	if name, ok := m["name"].(string); ok {
		out.Name = name
	}
	switch level := m["level"].(type) {
	case int:
		out.Level = level
	case float64: // JSON numbers
		out.Level = int(level)
	}
	return out
}

// jsLevel maps the upstream level scale onto slog levels.
func jsLevel(level int) slog.Level {
	switch level {
	case 0:
		return slog.LevelError
	case 1:
		return slog.LevelWarn
	case 3:
		return slog.LevelDebug
	default:
		return slog.LevelInfo
	}
}

// ringHandler keeps the last N records (the upstream logger.buffer).
type ringHandler struct {
	mu   sync.Mutex
	buf  []slog.Record
	size int
}

func newRingHandler(size int) *ringHandler {
	return &ringHandler{size: size}
}

func (h *ringHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *ringHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.buf = append(h.buf, r.Clone())
	if len(h.buf) > h.size {
		h.buf = h.buf[len(h.buf)-h.size:]
	}
	return nil
}

func (h *ringHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *ringHandler) WithGroup(string) slog.Handler      { return h }

// snapshot copies the buffered records.
func (h *ringHandler) snapshot() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]slog.Record, len(h.buf))
	copy(out, h.buf)
	return out
}

// minLevelHandler gates records below a level (the per-logger level from
// the intercept overlay).
type minLevelHandler struct {
	next slog.Handler
	min  slog.Level
}

func (h *minLevelHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.min && h.next.Enabled(ctx, level)
}

func (h *minLevelHandler) Handle(ctx context.Context, r slog.Record) error {
	return h.next.Handle(ctx, r)
}

func (h *minLevelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &minLevelHandler{next: h.next.WithAttrs(attrs), min: h.min}
}

func (h *minLevelHandler) WithGroup(name string) slog.Handler {
	return &minLevelHandler{next: h.next.WithGroup(name), min: h.min}
}

// defaultHandler forwards to whatever slog.Default() is at call time, so
// tests (and hosts) may swap the default handler at any point. Attribute
// handling is upstream of it (multiHandler bakes attrs into the record), so
// WithAttrs/WithGroup pass through unchanged.
type defaultHandler struct{}

func (defaultHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return slog.Default().Enabled(ctx, level)
}

func (defaultHandler) Handle(ctx context.Context, r slog.Record) error {
	return slog.Default().Handler().Handle(ctx, r)
}

func (h defaultHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h defaultHandler) WithGroup(string) slog.Handler      { return h }

// multiHandler fans records out to a mutable set of handlers (the tree's
// ring buffer, the dynamic default handler, and exporters). Logger-derived
// attributes (ctx.Logger's "fiber") are baked into the record before the
// fan-out, so every downstream handler — including exporters that ignore
// WithAttrs — sees them. Derived handlers share the mutex and the handler
// list with the root, so exporters added later still apply.
type multiHandler struct {
	mu       *sync.Mutex
	handlers *[]slog.Handler
	attrs    []slog.Attr
}

func newMultiHandler(handlers ...slog.Handler) *multiHandler {
	hs := append([]slog.Handler(nil), handlers...)
	return &multiHandler{mu: &sync.Mutex{}, handlers: &hs}
}

func (m *multiHandler) Enabled(ctx context.Context, level slog.Level) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range *m.handlers {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (m *multiHandler) Handle(ctx context.Context, r slog.Record) error {
	r.AddAttrs(m.attrs...)
	m.mu.Lock()
	handlers := append([]slog.Handler(nil), (*m.handlers)...)
	m.mu.Unlock()
	for _, h := range handlers {
		if h.Enabled(ctx, r.Level) {
			_ = h.Handle(ctx, r.Clone())
		}
	}
	return nil
}

func (m *multiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	merged := make([]slog.Attr, 0, len(m.attrs)+len(attrs))
	merged = append(merged, m.attrs...)
	merged = append(merged, attrs...)
	return &multiHandler{mu: m.mu, handlers: m.handlers, attrs: merged}
}

// WithGroup passes through unchanged: the fan-out bakes attributes into the
// record instead of nesting handler state, and opening groups is not
// supported (documented limitation of the M3 logger).
func (m *multiHandler) WithGroup(string) slog.Handler { return m }

func (m *multiHandler) add(h slog.Handler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	*m.handlers = append(*m.handlers, h)
}

func (m *multiHandler) remove(h slog.Handler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, x := range *m.handlers {
		if x == h {
			*m.handlers = append((*m.handlers)[:i], (*m.handlers)[i+1:]...)
			return
		}
	}
}

// Logger returns a child slog.Logger named after the current fiber, with
// the intercept("logger") overlay applied: the overlay may rename the
// logger and gate its minimum level. An explicit name argument wins over
// both.
func (ctx *Context) Logger(name ...string) *slog.Logger {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	cfg := loggerConfig(ctx.ResolveConfig("logger", nil, nil))
	if len(name) > 0 && name[0] != "" {
		cfg.Name = name[0]
	}
	if cfg.Name == "" {
		cfg.Name = ctx.fiber.Name()
	}
	handler := slog.Handler(t.handler)
	if cfg.Level >= 0 {
		handler = &minLevelHandler{next: handler, min: jsLevel(cfg.Level)}
	}
	return slog.New(handler).With("fiber", cfg.Name)
}

// LoggerExporter registers a log handler for the lifetime of the current
// fiber (the upstream ctx.logger.exporter effect): framework logs are
// fanned out to it while the fiber lives. The returned disposer removes it
// early.
func (ctx *Context) LoggerExporter(h slog.Handler) (func() error, error) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if !ctx.fiber.canRegister() {
		return nil, ErrInactive
	}
	t.handler.add(h)
	entry := &disposerEntry{fn: func() error {
		t.handler.remove(h)
		return nil
	}}
	ctx.fiber.disposers = append(ctx.fiber.disposers, entry)
	return func() error {
		t.sched.Lock()
		defer t.sched.Unlock()
		if !entry.removed.CompareAndSwap(false, true) {
			return nil
		}
		return entry.fn()
	}, nil
}

// LoggerBuffer returns a snapshot of the tree's ring buffer (the upstream
// logger.buffer), newest last.
func (ctx *Context) LoggerBuffer() []slog.Record {
	return ctx.tree.ring.snapshot()
}
