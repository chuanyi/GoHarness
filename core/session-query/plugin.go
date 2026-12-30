package sessionquery

import (
	"context"
	"fmt"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	"go-harness/core/session-persistence"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// LoaderName is the cordis plugin id (cordis.yml uses this).
const LoaderName = "session-query"

// ServiceName is the cordis service key under which the apply-time
// service handle is published. Future cross-package consumers (e.g. a
// /api/remote.search RPC) can read Service.Search directly without
// going through the tools runtime.
const ServiceName = "sessionQuery"

// ToolName is the model-facing tool name; phase 2 #4 ships a single
// tool. A future migration to per-scope variants (substring vs fts) can
// keep the same name with a richer schema.
const ToolName = "session_query"

// ToolDescription is the model-facing prompt (dsh verbatim shape —
// dsh schema names are the single source of truth for tool wording).
const ToolDescription = "Search the durable log of every session for a substring. " +
	"Returns matching user/assistant messages with a short snippet and the session id, " +
	"ordered by match count then by recency. Use when the user asks you to recall earlier " +
	"work, find prior solutions, or when you suspect a previous session already produced " +
	"an answer. Empty result means no matches across the entire corpus."

// Service is the apply-time handle session-controller and any future
// host-facing RPC can call Search on without going through the tools
// runtime. The model-facing tool is one consumer; the host-facing RPC
// (when it lands) is another.
type Service struct {
	sessions    *session.Store
	persistence sessionGetter
}

// sessionGetter is the persistence subset we depend on; the concrete
// *persistence.Store satisfies it.
type sessionGetter interface {
	IDs() ([]string, error)
	LoadCached(id string) (*session.Session, error)
}

// Search runs the substring scan against the live session store plus a
// cold-persistence fallback (Option A: live-first corpus merge).
func (s *Service) Search(q Query) []Hit {
	q.Sources = s.collectSources(q.Scope, q.CurrentSession)
	return Search(q)
}

// collectSources merges live sessions with cold-persistence sessions
// under the live-first rule (Phase 2 #4 Option A). Cold sessions only
// enter the corpus when scope=all and the live store does not already
// contain their id.
func (s *Service) collectSources(scope, currentID string) []SourceSession {
	out := make([]SourceSession, 0, 16)
	seen := map[string]bool{}
	for _, sess := range s.sessions.List() {
		if scope == "current" && sess.ID() != currentID {
			continue
		}
		seen[sess.ID()] = true
		out = append(out, SourceSession{ID: sess.ID(), Events: sess.Events()})
	}
	if scope == "current" || s.persistence == nil {
		return out
	}
	ids, err := s.persistence.IDs()
	if err != nil {
		return out
	}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		cold, err := s.persistence.LoadCached(id)
		if err != nil || cold == nil {
			continue
		}
		out = append(out, SourceSession{ID: id, Events: cold.Events()})
	}
	return out
}

// Plugin returns the cordis plugin definition. cordis.yml mounts this
// after tokens-meter / session-projection (the latter is required for
// the headless tools runtime to register without races).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: LoaderName,
		Inject: []string{
			"tools",
			"sessions",
			// sessionPersistence is optional — the registry skip-mounts
			// the cold fallback when it is absent.
			"sessionPersistence",
		},
		Apply: apply,
	}
}

func apply(ctx *cordis.Context, _ any) error {
	sessions, ok := cordis.GetAs[*session.Store](ctx, "sessions")
	if !ok {
		return fmt.Errorf("session-query: sessions service missing")
	}
	toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return fmt.Errorf("session-query: tools service missing")
	}
	var pst *persistence.Store
	if p, ok := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence"); ok {
		pst = p
	}
	svc := &Service{sessions: sessions, persistence: pst}
	dispose, err := toolls.Register(searchTool(svc))
	if err != nil {
		return fmt.Errorf("session-query: register %s tool: %w", ToolName, err)
	}
	if _, err := ctx.Provide(ServiceName, svc, nil); err != nil {
		dispose()
		return err
	}
	_ = ctx.Effect(func() (func() error, error) {
		return func() error { dispose(); return nil }, nil
	})
	return nil
}

// searchTool builds the model-facing tool. Schema is the dsh JSON-schema
// shape verbatim — wirecheck / smoke scripts that inspect registered
// tools can rely on the same key names.
func searchTool(svc *Service) *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:            ToolName,
		Description:     ToolDescription,
		Parameters:      toolParameters(),
		ConcurrencySafe: true,
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rec, _ := args.(map[string]any)
			text := strOf(rec["query"])
			if text == "" {
				return nil, fmt.Errorf("session_query: query is required")
			}
			limit := intOf(rec["limit"], 10)
			scope := strOf(rec["scope"])
			if scope == "" {
				scope = "all"
			}
			currentID := ""
			if rc.Session != nil {
				currentID = rc.Session.ID()
			}
			hits := svc.Search(Query{
				Text:           text,
				Limit:          limit,
				Scope:          scope,
				CurrentSession: currentID,
			})
			return encodeHits(hits), nil
		},
		Render: func(args, value losslessjson.Value) ([]llm.ContentBlock, error) {
			// Render = model-facing content. Default would JSON-marshal
			// the value; we want a compact human-readable summary that
			// the model can paste straight into its reply.
			hits, _ := value.([]losslessjson.Value)
			if hits == nil {
				return nil, nil
			}
			if len(hits) == 0 {
				return []llm.ContentBlock{llm.NewTextBlock("session_query: 0 matches")}, nil
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "session_query: %d match(es)\n", len(hits))
			for i, raw := range hits {
				if i >= 10 {
					fmt.Fprintf(&sb, "... %d more\n", len(hits)-10)
					break
				}
				m, _ := raw.(map[string]any)
				fmt.Fprintf(&sb, "- %v/%v seq=%v score=%v\n  %v\n",
					m["sessionId"], m["role"], m["seq"], m["score"], m["snippet"])
			}
			return []llm.ContentBlock{llm.NewTextBlock(sb.String())}, nil
		},
	}
}

// toolParameters is the JSON-schema input spec; dsh verbatim key names.
func toolParameters() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(
		`{"type":"object","properties":{` +
			`"query":{"type":"string","description":"substring to search (case-insensitive)"},` +
			`"limit":{"type":"number","description":"max hits (default 10)"},` +
			`"scope":{"type":"string","enum":["all","current"],"description":"scope to search (default all)"}` +
			`},"required":["query"]}`))
}

// strOf reads a string field out of a JSON-decoded map (losslessjson
// keeps numbers as json.Number; we accept both string and stringy
// representations here so the tool is forgiving of typed-remote vs
// legacy top-level shape).
func strOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// intOf coerces number/bool/stringy to int with a default.
func intOf(v any, def int) int {
	switch t := v.(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	}
	return def
}

// encodeHits round-trips a Hit slice to losslessjson. Direct cast works
// because every Hit field has a stable JSON tag.
func encodeHits(hits []Hit) losslessjson.Value {
	out := make([]losslessjson.Value, 0, len(hits))
	for _, h := range hits {
		m := map[string]any{
			"sessionId": h.SessionID,
			"role":      h.Role,
			"seq":       h.Seq,
			"snippet":   h.Snippet,
			"score":     h.Score,
		}
		raw, err := losslessjson.Marshal(m)
		if err != nil {
			continue
		}
		v, err := losslessjson.Unmarshal(raw)
		if err != nil {
			continue
		}
		out = append(out, v)
	}
	return out
}

func init() { loader.Register(LoaderName, Plugin()) }
