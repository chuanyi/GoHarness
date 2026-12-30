// Package sessionlogdeepseek is the Go port of
// @deepseek-ai/dsh-session-log-deepseek: a function plugin that contributes
// the `dsh_session_log` field to official DeepSeek LLM API requests.
//
// For every request carrying a live Session id, the plugin folds the highest
// accepted `session-log-deepseek/delivery-accepted` watermark, snapshots the
// canonical event log, and ships the contiguous suffix after the watermark.
// After HTTP 2xx, the adapter invokes the prepared field's Accept callback,
// which appends a fresh `delivery-accepted` event — that watermark is what
// the next request folds from. Restart recovery conservatively replays the
// uncertain tail because the watermark lives in the same canonical log.
//
// Off by default: ship with config.enabled = false. Set enabled: true in
// the deployment that should send the Session-log suffix.
package sessionlogdeepseek

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	"go-harness/llm/deepseek-llm-api-extensions"
	"go-harness/util/losslessjson"
)

// PluginName is the cordis plugin name (dsh: 'session-log-deepseek').
const PluginName = "session-log-deepseek"

// EventDeliveryAccepted is the durable event type this plugin appends after
// a successful upload (dsh SessionEventMap['session-log-deepseek/delivery-accepted']).
const EventDeliveryAccepted = "session-log-deepseek/delivery-accepted"

// DeliveryAcceptedPayload is the event payload (dsh { sessionId, throughSeq }).
type DeliveryAcceptedPayload struct {
	SessionID  string `json:"sessionId"`
	ThroughSeq int64  `json:"throughSeq"`
}

// Config is the plugin configuration (dsh Config).
type Config struct {
	// Enabled opts into the dsh_session_log request field. Default false.
	Enabled bool `json:"enabled"`
}

// foldState caches the incremental fold so we don't rescan every event on
// every request (dsh: WeakMap<Session, AcceptanceFold>). hasThrough
// distinguishes "no acceptance yet" (throughSeq = -1) from a real zero.
type foldState struct {
	scannedEvents int
	hasThrough    bool
	throughSeq    int64
}

// Plugin is the compiled plugin entry (dsh: name + apply).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Inject: []string{
			"deepseekLlmApiExtensions",
			"sessions",
		},
		Validate: validateConfig,
		Apply:    applyPlugin,
	}
}

func init() { loader.Register(PluginName, Plugin()) }

// resolveConfig decodes the loader config map. nil is treated as the
// default (Enabled = false) — the plugin loads but registers no provider.
func resolveConfig(config any) (Config, error) {
	c := Config{Enabled: false}
	if config == nil {
		return c, nil
	}
	m, ok := config.(map[string]any)
	if !ok {
		return c, fmt.Errorf("session-log-deepseek: config must be a map")
	}
	if v, ok := m["enabled"].(bool); ok {
		c.Enabled = v
	}
	return c, nil
}

func validateConfig(config any) error {
	_, err := resolveConfig(config)
	return err
}

func applyPlugin(ctx *cordis.Context, config any) error {
	cfg, err := resolveConfig(config)
	if err != nil {
		return err
	}
	if !cfg.Enabled {
		// Off by default: ship the plugin so an overlay can enable it,
		// but register no provider.
		return nil
	}
	reg, ok := cordis.GetAs[*deepseekllmapiext.Registry](ctx, deepseekllmapiext.ServiceName)
	if !ok {
		return fmt.Errorf("session-log-deepseek: %s service missing", deepseekllmapiext.ServiceName)
	}
	store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
	if !ok {
		return fmt.Errorf("session-log-deepseek: sessions service missing")
	}

	p := &provider{
		store: store,
		folds: map[*session.Session]foldState{},
	}
	dispose, err := reg.Register(FieldName, p.provide)
	if err != nil {
		return err
	}
	return ctx.Effect(func() (func() error, error) {
		return func() error {
			_ = dispose()
			return nil
		}, nil
	})
}

// FieldName is the DeepSeek request field this plugin owns
// (dsh DeepSeekLlmApiExtensionMap['dsh_session_log']).
const FieldName = "dsh_session_log"

// ExtensionValue is the version-1 wire shape (dsh DeepSeekSessionLogExtension).
type ExtensionValue struct {
	Version    int             `json:"version"`
	Session    session.Header  `json:"session"`
	AfterSeq   int64           `json:"afterSeq"`
	ThroughSeq int64           `json:"throughSeq"`
	Events     []session.Event `json:"events"`
}

// provider prepares one DeepSeek request's dsh_session_log field and runs
// the post-2xx acceptance append.
type provider struct {
	store *session.Store
	// folds is keyed by *Session so disposal of the Session pointer (rare)
	// drops the cache; the more common append path reads/writes the entry.
	folds map[*session.Session]foldState
}

// acceptedThrough returns the highest confirmed throughSeq for this exact
// Session identity, scanning only the events appended since the last fold
// (dsh acceptedThrough). Malformed acceptance records throw — the invariant
// companion's no-op install lets the cordis Effect rollback catch it.
func (p *provider) acceptedThrough(s *session.Session) int64 {
	prev := p.folds[s]
	through := int64(-1)
	if prev.hasThrough {
		through = prev.throughSeq
	}
	events := s.Events()
	start := prev.scannedEvents
	for i := start; i < len(events); i++ {
		ev := events[i]
		if ev.Type != EventDeliveryAccepted {
			continue
		}
		payload, ok := ev.Data.(map[string]any)
		if !ok {
			panic(fmt.Sprintf("session-log-deepseek: malformed acceptance watermark at seq %d: data is %T", ev.Seq, ev.Data))
		}
		sid, _ := payload["sessionId"].(string)
		if sid == "" {
			panic(fmt.Sprintf("session-log-deepseek: malformed acceptance watermark at seq %d: missing sessionId", ev.Seq))
		}
		rawTS, ok := payload["throughSeq"]
		if !ok {
			panic(fmt.Sprintf("session-log-deepseek: malformed acceptance watermark at seq %d: missing throughSeq", ev.Seq))
		}
		ts, ok := losslessjson.Int(rawTS)
		if !ok {
			panic(fmt.Sprintf("session-log-deepseek: malformed acceptance watermark at seq %d: throughSeq is %T", ev.Seq, rawTS))
		}
		if ts < 0 || int64(ts) >= ev.Seq {
			panic(fmt.Sprintf("session-log-deepseek: malformed acceptance watermark at seq %d: throughSeq=%d violates <seq", ev.Seq, ts))
		}
		if sid != s.ID() {
			continue
		}
		if int64(ts) > through {
			through = int64(ts)
		}
	}
	p.folds[s] = foldState{scannedEvents: len(events), hasThrough: true, throughSeq: through}
	return through
}

// provide is the registered Provider callback (dsh prepare).
func (p *provider) provide(req deepseekllmapiext.ExtensionRequest) (*deepseekllmapiext.PreparedField, error) {
	if req.SessionID == "" {
		return nil, nil
	}
	s, ok := p.store.Get(req.SessionID)
	if !ok {
		return nil, nil
	}
	after := p.acceptedThrough(s)
	events := s.Events()
	if len(events) == 0 {
		return nil, nil
	}
	through := int64(len(events) - 1)
	suffix := append([]session.Event(nil), events[after+1:]...)
	value := ExtensionValue{
		Version:    1,
		Session:    s.Header(),
		AfterSeq:   after,
		ThroughSeq: through,
		Events:     suffix,
	}
	// Marshal through lossless-JSON so consumers see a plain
	// `map[string]any` rather than the typed struct (dsh: structuredClone
	// over the value always produces a plain object).
	encoded, err := losslessjson.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("session-log-deepseek: marshal: %w", err)
	}
	detached, err := losslessjson.Unmarshal(encoded)
	if err != nil {
		return nil, fmt.Errorf("session-log-deepseek: unmarshal: %w", err)
	}
	return &deepseekllmapiext.PreparedField{
		Value: detached,
		Accept: func() error {
			s.Append(EventDeliveryAccepted, DeliveryAcceptedPayload{
				SessionID:  s.ID(),
				ThroughSeq: through,
			})
			return nil
		},
	}, nil
}
