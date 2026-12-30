// Package systemprompt is the Go port of @deepseek-ai/dsh-system-prompt:
// ordered prompt sections assembled through the system-prompt/assemble
// waterfall. (Phase 1 scope: sections only; contexts/variables/tool
// providers arrive with later phases.)
package systemprompt

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"gocordis/cordis"
	"gocordis/loader"
)

// AssembleEvent is the system-prompt/assemble waterfall (dsh mode). The
// fallback renders the registered sections in order; listeners may mutate
// AssembleRequest.Text around it.
var AssembleEvent = cordis.NewWaterfallEvent[*AssembleRequest, any]("system-prompt/assemble")

// PromptChange fires when a section is added or removed (dsh
// system-prompt/change, payload-free emit).
var PromptChange = cordis.NewEmitEvent[struct{}]("system-prompt/change")

// AssembleRequest is the waterfall payload.
type AssembleRequest struct {
	// Text is the assembled prompt; listeners prepend/append before/after
	// calling next().
	Text string
	// AgentID is the id of the agent whose prompt is being assembled
	// (== session id in go-harness). Section text functions receive it
	// so a per-agent policy (e.g. plan-mode's plan:policy) can decide
	// whether to render — dsh systemPrompt.section text callback gets
	// `context.agent` (packages/core/system-prompt/src/index.ts + plan-
	// mode/src/index.ts:212-220). Empty when the caller did not supply
	// a scope (Assemble() vs AssembleFor(agentID)).
	AgentID string
}

// Section is one registered prompt section (registration order is assembly
// order).
//
// Text is either a string (static, registered via Section(name, "..."))
// or func(agentID string) string (dynamic, registered via Section(name,
// func(agentID string) string { ... })). Static-text sections render
// verbatim on every assemble; dynamic-text sections run once per
// AssembleFor call and may return "" to hide the section for that
// particular agent. This mirrors dsh's `ctx.systemPrompt.section({text:
// string | function})` (packages/core/system-prompt/src/index.ts).
type Section struct {
	// ID is the unique identifier minted at registration time; the
	// disposer removes the matching entry by ID rather than by Name+Text
	// comparison (dynamic-text sections cannot be compared with ==).
	ID   uint64
	Name string
	Text any
}

// SystemPrompt is the ctx service "systemPrompt" (dsh SystemPrompt).
type SystemPrompt struct {
	ctx *cordis.Context

	mu         sync.Mutex
	sections   []Section
	sectionSeq atomic.Uint64
}

// NewSystemPrompt creates the service bound to ctx.
func NewSystemPrompt(ctx *cordis.Context) *SystemPrompt {
	return &SystemPrompt{ctx: ctx}
}

// Section registers a section; the returned disposer removes it early.
//
// text may be either a string (static) or func(agentID string) string
// (dynamic, evaluated per AssembleFor). The disposer identifies the
// section by a unique ID minted at registration, so func-typed sections
// can be removed correctly (Go cannot compare func values with ==).
func (sp *SystemPrompt) Section(name string, text any) (func(), error) {
	id := sp.sectionSeq.Add(1)
	sp.mu.Lock()
	sp.sections = append(sp.sections, Section{ID: id, Name: name, Text: text})
	sp.mu.Unlock()
	cordis.Emit(sp.ctx, PromptChange, struct{}{})
	return func() {
		sp.mu.Lock()
		for i, s := range sp.sections {
			if s.ID == id {
				sp.sections = append(sp.sections[:i], sp.sections[i+1:]...)
				break
			}
		}
		sp.mu.Unlock()
		cordis.Emit(sp.ctx, PromptChange, struct{}{})
	}, nil
}

// Assemble renders the system prompt through the waterfall (dsh
// SystemPrompt.assemble). Equivalent to AssembleFor("") — no agent
// scope is provided, so dynamic text functions see an empty agentID and
// must render their unconditional default.
func (sp *SystemPrompt) Assemble() (string, error) {
	return sp.AssembleFor("")
}

// AssembleFor is Assemble scoped to one agent. The agentID is propagated
// to the AssembleRequest (so system-prompt/assemble waterfall listeners
// can read it) and to dynamic text functions (so per-agent policy can
// decide whether to render).
func (sp *SystemPrompt) AssembleFor(agentID string) (string, error) {
	req := &AssembleRequest{AgentID: agentID}
	_, err := cordis.Waterfall(sp.ctx, AssembleEvent, req, func() (any, error) {
		sp.mu.Lock()
		defer sp.mu.Unlock()
		parts := make([]string, 0, len(sp.sections))
		for _, s := range sp.sections {
			text := resolveSectionText(s.Text, agentID)
			if strings.TrimSpace(text) == "" {
				continue
			}
			parts = append(parts, fmt.Sprintf("<%s>\n%s\n</%s>", s.Name, text, s.Name))
		}
		req.Text = strings.Join(parts, "\n\n")
		return nil, nil
	})
	if err != nil {
		return "", err
	}
	return req.Text, nil
}

// resolveSectionText picks the rendered text out of a Section.Text value.
// Strings render verbatim; func(agentID string) string is invoked once
// per AssembleFor so per-agent policies can decide. Non-text types are
// treated as empty (defensive — never silently coerce).
func resolveSectionText(raw any, agentID string) string {
	switch v := raw.(type) {
	case string:
		return v
	case func(string) string:
		return v(agentID)
	}
	return ""
}

func init() { loader.Register("system-prompt", Plugin()) }

// Plugin provides the systemPrompt service (dsh: SystemPrompt extends
// Service).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "system-prompt",
		Apply: func(ctx *cordis.Context, config any) error {
			_, err := ctx.Provide("systemPrompt", NewSystemPrompt(ctx), nil)
			return err
		},
	}
}
