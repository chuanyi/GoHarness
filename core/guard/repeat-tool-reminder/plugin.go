// Package repeattoolreminder is the Go port of
// @deepseek-ai/dsh-repeat-tool-reminder: a per-agent loop detector that
// injects an advisory user message once the model repeats the same call too
// many times.
//
// The detector owns one chain per agent — the last tracked call's identity
// (tool name + canonical arguments) and its run length. When the run length
// hits a configured threshold, the plugin attaches a reminder to the
// post-execute decision (dsh additionalContexts); the agent loop queues it
// for the next step boundary, so it never lands between a tool call and its
// result. The plugin never vetoes; the decision remains with later
// listeners.
//
// A user event in the log resets the chain (dsh: agent/pre-step listener).
// Counting happens in post-execute so a denied call also flows through.
package repeattoolreminder

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// PluginName is the cordis plugin name (dsh: 'repeat-tool-reminder').
const PluginName = "repeat-tool-reminder"

// DefaultThresholds matches the dsh default (dsh: [3, 5, 8]).
var DefaultThresholds = []int{3, 5, 8}

// PluginSourceKind is the source.kind stamped on the injected reminder
// (dsh PLUGIN_SOURCE.kind = 'plugin').
const PluginSourceKind = "plugin"

// PluginNameLabel is the source.plugin stamped on the injected reminder.
const PluginNameLabel = "repeat-tool-reminder"

// GentleReminder is the gentle first-threshold reminder (dsh
// GENTLE_REMINDER).
const GentleReminder = "You are repeating the exact same tool call with identical arguments. " +
	"Carefully analyze the previous result before calling again: if the task is " +
	"not complete, try a different approach or different arguments instead of " +
	"repeating the call."

// Config is the plugin configuration (dsh Config).
type Config struct {
	Thresholds            []int    `json:"thresholds"`
	Include               []string `json:"include"`
	Exclude               []string `json:"exclude"`
	ArgumentsPreviewChars int      `json:"argumentsPreviewChars"`
}

// Plugin is the registered Plugin.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Apply: func(ctx *cordis.Context, config any) error {
			cfg, err := resolveConfig(config)
			if err != nil {
				return err
			}
			svc := newService(cfg)

			// Listen to tools/post-execute: count this attempt, append a
			// reminder to the session log when a threshold fires.
			disposePost, regErr := cordis.OnWaterfall(ctx, tools.PostExecuteEvent, func(post *tools.PostExecuteRequest, next func() (any, error)) (any, error) {
				reminder, ok := svc.observe(post.Input)
				result, err := next()
				if ok {
					post.AdditionalContexts = append([]llm.Message{reminder}, post.AdditionalContexts...)
				}
				return result, err
			})
			if regErr != nil {
				return regErr
			}

			// Listen to agent/pre-step: a user interjection in the claimed
			// batch resets the chain (dsh: messages.some(source.kind ===
			// 'user')); plugin notices and subagent reports do not.
			disposePre, err := cordis.OnWaterfall(ctx, agent.PreStepEvent, func(req *agent.PreStepRequest, next func() (any, error)) (any, error) {
				if req.Agent != nil {
					for _, m := range req.Messages {
						if m.Source.Kind == llm.SourceUser {
							svc.resetChain(req.Agent.ID())
							break
						}
					}
				}
				return next()
			})
			if err != nil {
				disposePost()
				return err
			}

			return ctx.Effect(func() (func() error, error) {
				return func() error {
					disposePost()
					disposePre()
					return nil
				}, nil
			})
		},
	}
}

func init() { loader.Register(PluginName, Plugin()) }

// resolveConfig decodes + validates the loader config map (dsh Config +
// validateThresholds).
func resolveConfig(config any) (Config, error) {
	c := Config{
		Thresholds:            append([]int(nil), DefaultThresholds...),
		ArgumentsPreviewChars: 500,
	}
	if config != nil {
		m, ok := config.(map[string]any)
		if !ok {
			return Config{}, fmt.Errorf("repeat-tool-reminder: config must be a map")
		}
		if v, ok := m["thresholds"].([]any); ok {
			t := make([]int, 0, len(v))
			for _, x := range v {
				switch n := x.(type) {
				case int:
					t = append(t, n)
				case int64:
					t = append(t, int(n))
				case float64:
					t = append(t, int(n))
				default:
					return Config{}, fmt.Errorf("repeat-tool-reminder: threshold %v is not a number", x)
				}
			}
			c.Thresholds = t
		} else if v, ok := m["thresholds"].([]int); ok {
			c.Thresholds = append([]int(nil), v...)
		}
		if v := asStringSlice(m["include"]); v != nil {
			c.Include = append(c.Include, v...)
		}
		if v := asStringSlice(m["exclude"]); v != nil {
			c.Exclude = append(c.Exclude, v...)
		}
		if v, ok := m["argumentsPreviewChars"].(int); ok {
			c.ArgumentsPreviewChars = v
		} else if v, ok := m["argumentsPreviewChars"].(float64); ok {
			c.ArgumentsPreviewChars = int(v)
		}
	}
	if err := validateThresholds(c.Thresholds); err != nil {
		return Config{}, err
	}
	if c.ArgumentsPreviewChars < 1 {
		return Config{}, fmt.Errorf("repeat-tool-reminder: argumentsPreviewChars must be >= 1, got %d", c.ArgumentsPreviewChars)
	}
	sort.Ints(c.Thresholds)
	return c, nil
}

func validateThresholds(values []int) error {
	if len(values) == 0 {
		return fmt.Errorf("repeat-tool-reminder: thresholds must not be empty")
	}
	for _, v := range values {
		if v < 2 {
			return fmt.Errorf("repeat-tool-reminder: invalid threshold %d — every threshold must be >= 2", v)
		}
	}
	seen := map[int]bool{}
	for _, v := range values {
		if seen[v] {
			return fmt.Errorf("repeat-tool-reminder: thresholds must not contain duplicates")
		}
		seen[v] = true
	}
	return nil
}

// asStringSlice accepts either []string or []any (the loader can deliver
// either depending on whether the value came from typed Go or YAML/JSON).
func asStringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		return append([]string(nil), x...)
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// chain is one agent's consecutive-repeat chain (dsh Chain).
type chain struct {
	key   string
	count int
}

// service holds the per-agent chains + compiled patterns.
type service struct {
	cfg          Config
	thresholdSet map[int]bool
	includeRes   []*regexp.Regexp
	excludeRes   []*regexp.Regexp

	mu     sync.Mutex
	chains map[string]*chain
}

func newService(cfg Config) *service {
	ts := make(map[int]bool, len(cfg.Thresholds))
	for _, t := range cfg.Thresholds {
		ts[t] = true
	}
	return &service{
		cfg:          cfg,
		thresholdSet: ts,
		includeRes:   compileWildcards(cfg.Include),
		excludeRes:   compileWildcards(cfg.Exclude),
		chains:       map[string]*chain{},
	}
}

func compileWildcards(patterns []string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		out = append(out, wildcardToRegExp(p))
	}
	return out
}

func wildcardToRegExp(pattern string) *regexp.Regexp {
	// Escape regex metacharacters (dsh wildcardToRegExp).
	specials := `|+\\{}()[]^$?.`
	escaped := ""
	for _, r := range pattern {
		if strings.ContainsRune(specials, r) {
			escaped += "\\"
		}
		escaped += string(r)
	}
	escaped = strings.ReplaceAll(escaped, "*", ".*")
	return regexp.MustCompile("^" + escaped + "$")
}

func (s *service) tracked(toolName string) bool {
	if len(s.includeRes) > 0 {
		matched := false
		for _, re := range s.includeRes {
			if re.MatchString(toolName) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, re := range s.excludeRes {
		if re.MatchString(toolName) {
			return false
		}
	}
	return true
}

func (s *service) resetChain(agentID string) {
	s.mu.Lock()
	delete(s.chains, agentID)
	s.mu.Unlock()
}

// canonicalize produces a stable JSON string for the call's arguments
// (dsh canonicalize + sortJsonValue). Arguments are lossless-JSON Values
// already; the deep key-sort collapses JSON object property order.
func canonicalize(v any) string {
	return jsonStringify(sortJSON(v))
}

func jsonStringify(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

func sortJSON(v any) any {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(x))
		for _, k := range keys {
			out[k] = sortJSON(x[k])
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, vv := range x {
			out[i] = sortJSON(vv)
		}
		return out
	default:
		return v
	}
}

// observe advances the agent's chain and returns the reminder to deliver
// when this attempt's run length hits a threshold (dsh observe).
func (s *service) observe(input tools.ExecutionInput) (llm.Message, bool) {
	if input.Session == nil {
		return llm.Message{}, false
	}
	// Chains are keyed by agent id (dsh: keyed by Agent handle) — the same
	// key the pre-step reset uses. A direct execute without an agent has
	// no model to remind.
	agentID := input.AgentID
	if agentID == "" {
		return llm.Message{}, false
	}
	if !s.tracked(input.Name) {
		return llm.Message{}, false
	}
	canonical := canonicalize(input.Arguments)
	key := input.Name + "\x00" + canonical
	s.mu.Lock()
	c, ok := s.chains[agentID]
	count := 1
	if ok && c.key == key {
		count = c.count + 1
	}
	s.chains[agentID] = &chain{key: key, count: count}
	fired := s.thresholdSet[count]
	var firstThreshold int
	if len(s.cfg.Thresholds) > 0 {
		firstThreshold = s.cfg.Thresholds[0]
	}
	text := ""
	if fired {
		if count == firstThreshold {
			text = GentleReminder
		} else {
			text = detailedReminder(input.Name, count, previewArguments(canonical, s.cfg.ArgumentsPreviewChars))
		}
	}
	s.mu.Unlock()
	if !fired {
		return llm.Message{}, false
	}
	// A user-role message with plugin source so derived history treats it
	// as context, not a real user prompt.
	msg := llm.NewMessage(llm.RoleUser, []llm.ContentBlock{llm.NewTextBlock(text)}, llm.Source{
		Kind:    PluginSourceKind,
		Plugin:  PluginNameLabel,
		Form:    "notice",
		Summary: fmt.Sprintf("%s x %d", input.Name, count),
	})
	msg.ID = "reminder-" + agentID + "-" + fmt.Sprint(count)
	return msg, true
}

// detailedReminder formats the late-threshold message (dsh detailedReminder).
func detailedReminder(toolName string, count int, canonicalArguments string) string {
	return fmt.Sprintf(
		"Repeated tool call detected:\n"+
			"- tool: %s\n"+
			"- consecutive_calls: %d\n"+
			"- arguments: %s\n"+
			"The repeated calls are not making progress. Do not call this tool with "+
			"these exact arguments again. Inspect the latest result and choose a "+
			"different action, different arguments, or finish the task if enough "+
			"evidence has been gathered.", toolName, count, canonicalArguments)
}

// previewArguments head-truncates the canonical arguments for the detailed
// reminder (dsh previewArguments). The chain key uses the full canonical
// string; only the displayed text is bounded.
func previewArguments(canonical string, cap int) string {
	if len(canonical) <= cap {
		return canonical
	}
	return fmt.Sprintf("%s... (+%d more chars)", canonical[:cap], len(canonical)-cap)
}
