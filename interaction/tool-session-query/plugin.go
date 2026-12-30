// Package toolsessionquery is the Go port of dsh
// @deepseek-ai/dsh-tool-session-query: five model-facing session-history
// tools (session_search, session_event_search, session_trace,
// session_event_trace, session_event_read) backed by the SQLite FTS5
// service exposed via ctx.sessionQuerySqlite.
//
// Two of the five tools are implemented now (session_search,
// session_event_search). The remaining three are stubbed with a clear
// "not yet implemented" message; see plugin-port-manifest.md §2.4
// "tool-session-query" entry for the deferred scope.

package toolsessionquery

import (
	"context"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session-query-sqlite"
	"go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// LoaderName is the cordis plugin id.
const LoaderName = "tool-session-query"

// ServiceName is the cordis service key the plugin reads from.
// (The plugin does not publish its own service — it only consumes
// the SQLite engine + the tools runtime.)
const ServiceName = "sessionQuerySqlite"

// DefaultMaxSearchResults is the dsh parity search-results cap.
const DefaultMaxSearchResults = 100

// DefaultSearchTimeoutMs is the dsh parity search deadline.
const DefaultSearchTimeoutMs = 30000

// Plugin returns the cordis plugin definition. cordis.yml mounts this
// after session-query-sqlite (which provides ctx.sessionQuerySqlite)
// and after tools.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: LoaderName,
		Inject: []string{
			"tools",
			"systemPrompt",
		},
		Apply: apply,
	}
}

// ResolvedConfig is the validated configuration for the tool layer.
type ResolvedConfig struct {
	MaxSearchResults int
	SearchTimeoutMs  int
}

func apply(ctx *cordis.Context, config any) error {
	cfg := resolveConfig(config)

	engine, ok := cordis.GetAs[*sessionquerysqlite.Engine](ctx, "sessionQuerySqlite")
	if !ok {
		return fmt.Errorf("tool-session-query: ctx.sessionQuerySqlite missing (mount session-query-sqlite first)")
	}
	toolsRuntime, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return fmt.Errorf("tool-session-query: ctx.tools missing")
	}

	// System-prompt section: fixed prior-history guidance.
	sp, ok := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
	if !ok {
		return fmt.Errorf("tool-session-query: systemPrompt service missing")
	}
	disposeSection, err := sp.Section("tool:session-query", PromptText)
	if err != nil {
		return fmt.Errorf("tool-session-query: register section: %w", err)
	}

	// Five tools: 2 implemented, 3 stubbed. All registered.
	var disposers []func()
	reg := func(t *tools.ToolDefinition) {
		d, err := toolsRuntime.Register(t)
		if err != nil {
			for _, dp := range disposers {
				dp()
			}
			panic(fmt.Sprintf("tool-session-query: register %s: %v", t.Name, err))
		}
		disposers = append(disposers, d)
	}

	reg(searchTool(engine, cfg))
	reg(eventSearchTool(engine, cfg))
	reg(sessionTraceToolStub())
	reg(eventTraceToolStub())
	reg(eventReadToolStub())

	if err := ctx.Effect(func() (func() error, error) {
		return func() error {
			disposeSection()
			for _, d := range disposers {
				d()
			}
			return nil
		}, nil
	}); err != nil {
		for _, d := range disposers {
			d()
		}
		disposeSection()
		return err
	}

	return nil
}

// PromptText is the fixed guidance paragraph.
const PromptText = "Use session_search to find relevant work from prior sessions, or session_event_search to search earlier events in one session. Search results are cursor-free and workspace-scoped. Follow a useful hit with session_trace, session_event_trace, or session_event_read when you need lineage, relationships, or exact data."

func resolveConfig(raw any) ResolvedConfig {
	cfg := ResolvedConfig{
		MaxSearchResults: DefaultMaxSearchResults,
		SearchTimeoutMs:  DefaultSearchTimeoutMs,
	}
	if m, ok := raw.(map[string]any); ok {
		if n, ok := m["maxSearchResults"].(int); ok && n > 0 {
			cfg.MaxSearchResults = n
		}
		if n, ok := m["searchTimeoutMs"].(int); ok && n > 0 {
			cfg.SearchTimeoutMs = n
		}
	}
	return cfg
}

// searchTool implements session_search.
func searchTool(engine *sessionquerysqlite.Engine, cfg ResolvedConfig) *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:        "session_search",
		Description: "Search prior sessions in the caller's workspace and return the strongest matching event from each session.",
		Parameters:  losslessSessionSearchParams(),
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rec, _ := args.(map[string]any)
			caller, err := callerOf(rc)
			if err != nil {
				return nil, err
			}
			cwd := caller.header.Cwd
			if cwd == "" {
				return nil, newUnauthorized("cross-session search is unavailable because the caller session has no workspace")
			}
			req, err := buildSessionSearchRequest(rec, cwd)
			if err != nil {
				return nil, err
			}
			page, err := callService(ctx, rc, "session search", func() (sessionquerysqlite.SessionSearchPage, error) {
				return engine.SearchSessions(ctx, req)
			})
			if err != nil {
				return nil, err
			}
			return formatSearchResultPage(page, cfg.MaxSearchResults), nil
		},
		Render: func(args, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			return []llm.ContentBlock{llm.NewTextBlock(formatRender(m))}, nil
		},
	}
}

// eventSearchTool implements session_event_search.
func eventSearchTool(engine *sessionquerysqlite.Engine, cfg ResolvedConfig) *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:        "session_event_search",
		Description: "Search prior events in one authorized session; the current session excludes the step performing this call.",
		Parameters:  losslessEventSearchParams(),
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rec, _ := args.(map[string]any)
			caller, err := callerOf(rc)
			if err != nil {
				return nil, err
			}
			target, err := targetID(rec, caller)
			if err != nil {
				return nil, err
			}
			if err := authorizeTarget(caller, target); err != nil {
				return nil, err
			}
			req, err := buildSessionEventSearchRequest(rec, target)
			if err != nil {
				return nil, err
			}
			page, err := callService(ctx, rc, "event search", func() (sessionquerysqlite.SessionEventSearchPage, error) {
				return engine.SearchEvents(ctx, req)
			})
			if err != nil {
				return nil, err
			}
			return formatEventSearchResultPage(page, cfg.MaxSearchResults), nil
		},
	}
}

// sessionTraceToolStub is not ported (P3 follow-up).
func sessionTraceToolStub() *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:        "session_trace",
		Description: "Read the authorized session lineage around one session, including complete visible ancestor and descendant relationships. (Deferred — see plugin-port-manifest.md §2.4 tool-session-query.)",
		Parameters:  losslessTargetSessionParams(),
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			return nil, newNotImplemented("session_trace")
		},
	}
}

// eventTraceToolStub is not ported (P3 follow-up).
func eventTraceToolStub() *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:        "session_event_trace",
		Description: "Read every direct replacement and relationship to a cited source event for one event in an authorized session. (Deferred — see plugin-port-manifest.md §2.4 tool-session-query.)",
		Parameters:  losslessEventTargetParams(),
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			return nil, newNotImplemented("session_event_trace")
		},
	}
}

// eventReadToolStub is not ported (P3 follow-up).
func eventReadToolStub() *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:        "session_event_read",
		Description: "Read one full unabridged event and optional neighboring raw-event summaries from an authorized session. (Deferred — see plugin-port-manifest.md §2.4 tool-session-query.)",
		Parameters:  losslessEventReadParams(),
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			return nil, newNotImplemented("session_event_read")
		},
	}
}

// JSON schema for session_search (dsh tool-session-query verbatim).
func losslessSessionSearchParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{
		"type": "object",
		"properties": {
			"query": {"type": "string"},
			"session_ids": {"type": "array", "items": {"type": "string"}},
			"created_at_from": {"type": "string"},
			"created_at_to": {"type": "string"},
			"parent_session_ids": {"type": "array", "items": {"type": "string"}},
			"include_root_sessions": {"type": "boolean"},
			"availability": {"type": "array", "items": {"type": "string", "enum": ["live", "persisted"]}},
			"event_seq_from": {"type": "integer"},
			"event_seq_to": {"type": "integer"},
			"event_time_from": {"type": "string"},
			"event_time_to": {"type": "string"},
			"event_types": {"type": "array", "items": {"type": "string"}},
			"event_surfaces": {"type": "array", "items": {"type": "string", "enum": ["current", "shadowed", "log-only"]}}
		},
		"required": ["query"]
	}`))
}

// JSON schema for session_event_search.
func losslessEventSearchParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{
		"type": "object",
		"properties": {
			"session_id": {"type": "string"},
			"query": {"type": "string"},
			"seq_from": {"type": "integer"},
			"seq_to": {"type": "integer"},
			"time_from": {"type": "string"},
			"time_to": {"type": "string"},
			"event_types": {"type": "array", "items": {"type": "string"}},
			"surfaces": {"type": "array", "items": {"type": "string", "enum": ["current", "shadowed", "log-only"]}}
		},
		"required": ["query"]
	}`))
}

// JSON schema for session_trace.
func losslessTargetSessionParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{
		"type": "object",
		"properties": {
			"session_id": {"type": "string"}
		}
	}`))
}

// JSON schema for session_event_trace + session_event_read (target + seq).
func losslessEventTargetParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{
		"type": "object",
		"properties": {
			"session_id": {"type": "string"},
			"seq": {"type": "integer"}
		},
		"required": ["seq"]
	}`))
}

// JSON schema for session_event_read adds before/after bounds.
func losslessEventReadParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{
		"type": "object",
		"properties": {
			"session_id": {"type": "string"},
			"seq": {"type": "integer"},
			"before": {"type": "integer"},
			"after": {"type": "integer"}
		},
		"required": ["seq"]
	}`))
}

// newNotImplemented returns the canonical "tool deferred" error.
func newNotImplemented(tool string) error {
	return &notImplementedError{tool: tool}
}

type notImplementedError struct{ tool string }

func (e *notImplementedError) Error() string {
	return fmt.Sprintf("%s is deferred to P3 (use session_search for cross-session history; see plugin-port-manifest.md §2.4 tool-session-query)", e.tool)
}

func init() { loader.Register(LoaderName, Plugin()) }
