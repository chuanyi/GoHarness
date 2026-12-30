// Package toolskill is the Go port of @deepseek-ai/dsh-tool-skill: the
// model-facing `skill` tool plus the agent/request listener that (a)
// inject the live catalog as a model-visible block and (b) scan the
// latest user message for `/name` tokens and append the matching skill
// bodies as sourced user-messages.
//
// Design notes (vs dsh):
//
//   - Catalog durability (dsh emits a user/message with source.kind =
//     "skill-catalog" plus an `update:true` digest so a changed catalog
//     is replayed without growing the log) is deferred — for now the
//     catalog is appended to the outgoing system prompt only. S2-5 (skills/change event)
//     promotes this to durable user-messages.
//
//   - Only new user-sourced messages are scanned. The request log and
//     a per-session watermark keep later steps from reinjecting a skill.
//
//   - The model-facing `skill` tool returns the raw {name, provider,
//     description, content} shape; the render step wraps it as
//     <skill_content name="...">…</skill_content> so the catalog
//     payload and the slash-injection payload share one XML grammar.
package toolskill

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/core/skill"
	skillfilesystem "go-harness/core/skill-filesystem"
	"go-harness/core/tools"
)

// PluginName is the cordis plugin id (dsh: 'tool-skill').
const PluginName = "tool-skill"

// SourceKindInvocation is the user/message source.kind that the
// request listener emits for `/name` content blocks (dsh parity).
const SourceKindInvocation = "skill-invocation"

// SourceKindUser is the dsh user source.kind; we only scan messages
// whose source.kind matches this string (dsh rule: external prompts
// cannot forge a `/name` invocation).
const SourceKindUser = "user"

func init() { loader.Register(PluginName, Plugin()) }

// Plugin returns the cordis plugin factory.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"tools", "skills"},
		Apply:  apply,
	}
}

// service is the per-fiber runtime state for tool-skill: the registry
// pointer it consumes + a per-session watermark of the last user-message
// seq it scanned (so a slash typed in turn 1 is not re-injected on every
// step of turn 1, and not re-scanned in later turns). The watermark
// starts at -1 (go-harness assigns Seq starting at 0); without that
// initial offset the very first user/message would be skipped.
type service struct {
	reg     *skill.Registry
	mu      sync.Mutex
	lastSeq map[string]int64 // session id → last processed user/message seq (-1 = nothing processed yet)
}

func apply(ctx *cordis.Context, _ any) error {
	toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return fmt.Errorf("tool-skill: tools service missing")
	}
	reg, ok := cordis.GetAs[*skill.Registry](ctx, skill.ServiceName)
	if !ok {
		return fmt.Errorf("tool-skill: skills service missing")
	}
	svc := &service{reg: reg, lastSeq: map[string]int64{}}

	if err := Register(ctx, toolls, reg); err != nil {
		return fmt.Errorf("tool-skill: register tool: %w", err)
	}

	// The loop persists claimed user messages after agent/pre-step.
	// Scan at agent/request so a new slash skill reaches this model call.
	dispose, err := cordis.OnWaterfall(ctx, agent.RequestEvent, func(req *agent.RequestPayload, next func() (any, error)) (any, error) {
		if req.Agent != nil && req.Options != nil {
			if sess := req.Agent.Session(); sess != nil {
				svc.injectSkillContent(req, sess)
			}
		}
		return next()
	})
	if err != nil {
		return fmt.Errorf("tool-skill: subscribe agent/request: %w", err)
	}
	return ctx.Effect(func() (func() error, error) {
		return func() error {
			dispose()
			return nil
		}, nil
	})
}

// invokedSkillNames walks text left-to-right and returns the
// de-duplicated kebab-case names of every `/name` token, in first-match
// order. The dsh regex `/(^|\s)\/([a-z0-9]+(?:-[a-z0-9]+)*)(?=\s|$)/g`
// is rewritten as a hand scanner because Go's RE2 lacks lookahead; the
// scanner preserves every dsh boundary:
//   - `/` must be at start-of-string OR preceded by whitespace
//   - name must be `[a-z0-9]+(?:-[a-z0-9]+)*` (no trailing dash)
//   - the char after the name must be whitespace, end-of-string, or any
//     non-kebab char (so `/usr/bin` does not match `/usr`)
//
// Multi-token inputs like `/foo /bar` are correctly returned as
// ["foo","bar"]; a consuming boundary (e.g. the obvious `(?:\s|$)`)
// would advance past the space and miss the second name.
func invokedSkillNames(text string) []string {
	seen := map[string]bool{}
	out := make([]string, 0)
	i := 0
	for i < len(text) {
		if text[i] != '/' {
			i++
			continue
		}
		// Leading boundary: i == 0 OR text[i-1] is ASCII whitespace.
		if i > 0 && !isBoundarySpace(text[i-1]) {
			i++
			continue
		}
		// Greedy kebab-case name.
		j := i + 1
		for j < len(text) && isKebabChar(text[j]) {
			j++
		}
		if j == i+1 {
			// `/` followed by a non-kebab char (or EOF) — not a skill.
			i++
			continue
		}
		if text[j-1] == '-' {
			// Trailing dash invalidates the name (kebab-case grammar).
			i = j
			continue
		}
		// Trailing boundary: EOF OR next char is whitespace OR next char
		// is non-kebab (so `/usr/bin` does not match `/usr`).
		if j < len(text) && isKebabChar(text[j]) {
			// Greedy capture ate into the next non-name segment: this
			// can only happen when the boundary char was a digit/letter
			// that is also a kebab char but belongs to a different
			// token. Back off one char at a time.
			j--
			if j == i+1 || text[j-1] == '-' {
				i = j + 1
				continue
			}
		}
		if j < len(text) && !isBoundarySpace(text[j]) {
			// Next char is not whitespace AND not EOF — invalid boundary
			// (e.g. `/usr` followed by `/bin`).
			i = j
			continue
		}
		name := text[i+1 : j]
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
		i = j
	}
	return out
}

func isBoundarySpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isKebabChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'
}

// InvokedSkillNamesForTest is the test-only export of invokedSkillNames
// so external test files can exercise the scanner without exporting the
// production symbol.
func InvokedSkillNamesForTest(text string) []string {
	return invokedSkillNames(text)
}

// injectSkillContent adds the catalog to the system prompt and
// appends sourced user-messages for each `/name` token in the latest
// unscanned user-sourced message of sess. Idempotent across steps of
// the same turn (lastSeq watermark) and across calls that find no new
// user messages.
func (s *service) injectSkillContent(req *agent.RequestPayload, sess *session.Session) {
	catalog := skillfilesystem.SessionCatalog(s.reg, sess.Header().Cwd)
	var summaries []skill.Summary
	for _, def := range catalog {
		if def.Invocation.ModelInvocable {
			summaries = append(summaries, def.Summary)
		}
	}
	if len(summaries) > 0 {
		req.Options.System += "\n\n" + renderCatalog(summaries)
	}

	events := sess.Events()
	injected := false
	s.mu.Lock()
	watermark, seen := s.lastSeq[sess.ID()]
	s.mu.Unlock()
	if !seen {
		watermark = -1
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Type == "request/header" {
				watermark = events[i].Seq
				break
			}
		}
	}
	first := sort.Search(len(events), func(i int) bool { return events[i].Seq > watermark })
	for _, ev := range events[first:] {
		if ev.Type != "user/message" {
			continue
		}
		m, ok := ev.Data.(map[string]any)
		if !ok {
			continue
		}
		src, _ := m["source"].(map[string]any)
		if src["kind"] != SourceKindUser {
			// Skip agent-instructions, skill-catalog, skill-invocation
			// (durable non-user injections cannot forge a slash).
			continue
		}
		text := extractText(m)
		for _, name := range invokedSkillNames(text) {
			def, ok := catalog[name]
			if !ok || !def.Invocation.UserInvocable {
				continue
			}
			content := renderSkillContent(def)
			injected = true
			sess.Append("user/message", map[string]any{
				"id":   fmt.Sprintf("skill-invocation-%s-turn%d-step%d-%s", name, req.Turn, req.Step, sess.ID()),
				"role": "user",
				"content": []map[string]any{{
					"type": "text",
					"text": content,
				}},
				"source": map[string]any{
					"kind": SourceKindInvocation,
					"name": name,
					"form": "instructions",
				},
			})
		}
	}
	if first < len(events) {
		s.mu.Lock()
		s.lastSeq[sess.ID()] = events[len(events)-1].Seq
		s.mu.Unlock()
	}
	if injected {
		req.Options.Messages = sess.Surface()
	}
}

// extractText concatenates every `{type:'text', text:string}` block in
// a user/message's content array. Returns "" when no text block is
// present.
func extractText(m map[string]any) string {
	content, _ := m["content"].([]any)
	var sb strings.Builder
	for _, c := range content {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if cm["type"] != "text" {
			continue
		}
		s, ok := cm["text"].(string)
		if !ok {
			continue
		}
		sb.WriteString(s)
	}
	return sb.String()
}

// renderCatalog serializes the summary list as an
// `<available_skills>…</available_skills>` block sorted by name (dsh
// tool-skill src/index.ts:213-251). One skill per line: `- name:
// description`.
func renderCatalog(summaries []skill.Summary) string {
	sorted := append([]skill.Summary(nil), summaries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	var sb strings.Builder
	sb.WriteString("<available_skills>\n")
	for _, s := range sorted {
		sb.WriteString("- ")
		sb.WriteString(s.Name)
		if s.Description != "" {
			sb.WriteString(": ")
			sb.WriteString(s.Description)
		}
		sb.WriteString("\n")
	}
	sb.WriteString("</available_skills>")
	return sb.String()
}

// renderSkillContent wraps the skill body in
// `<skill_content name="…">…</skill_content>` (dsh renderSkillContent).
func renderSkillContent(def skill.Definition) string {
	return fmt.Sprintf("<skill_content name=%q>\n%s\n</skill_content>", def.Name, def.Content)
}
