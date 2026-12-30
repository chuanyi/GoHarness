// Package agentinstructions is a minimal Go port of
// @deepseek-ai/dsh-agent-instructions that handles the BASELINE only:
// $DSH_HOME/AGENTS.md + the project root → cwd chain of AGENTS.md /
// CLAUDE.md (one per directory, broad-to-specific order) is appended as a
// sourced user-message at the agent's first pre-step, budget-capped by
// maxBytes.
//
// Out of scope for this initial port (P1-18 minimal):
//   - touch-driven refresh (a successful fs tool call bringing nested
//     AGENTS.md into scope) — defer until the session-projection seam is in
//   - SHA-1 digest dedup across siblings (one read per path, no trim compare)
//   - project-root marker resolution (we walk the cwd ancestors instead)
//
// These are recorded as known gaps; future ports can fill them without
// breaking the public surface.
package agentinstructions

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/session"
)

// PluginName is the cordis plugin name (dsh: 'agent-instructions').
const PluginName = "agent-instructions"

// DefaultMaxBytes is the default baseline budget (dsh default 65536).
const DefaultMaxBytes = 65536

// DefaultUserGlobal is the user-global file (dsh USER_GLOBAL_FILE).
const DefaultUserGlobal = "AGENTS.md"

// DefaultCandidates is the same-directory base candidate list (dsh
// instructionFileCandidates default).
var DefaultCandidates = []string{"AGENTS.md", "CLAUDE.md"}

// SourceKind is the session event source.kind (dsh 'agent-instructions').
const SourceKind = "agent-instructions"

// Config is the plugin configuration (dsh Config).
type Config struct {
	MaxBytes   int      `json:"maxBytes"`
	UserGlobal string   `json:"userGlobal"`
	Candidates []string `json:"instructionFileCandidates"`
	DshHome    string   `json:"dshHome"`
}

// Plugin is the registered Plugin.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Apply: func(ctx *cordis.Context, config any) error {
			cfg := resolveConfig(config)
			svc := &service{
				cfg:  cfg,
				done: map[string]bool{},
			}
			if _, err := ctx.Provide("agentInstructions", svc, nil); err != nil {
				return err
			}
			// Listen to agent/pre-step: inject baseline on the first call.
			dispose, err := cordis.OnWaterfall(ctx, agent.PreStepEvent, func(req *agent.PreStepRequest, next func() (any, error)) (any, error) {
				result, err := next()
				if req.Agent == nil {
					return result, err
				}
				sess := req.Agent.Session()
				if sess != nil {
					svc.maybeAppendBaseline(sess)
				}
				return result, err
			})
			if err != nil {
				return err
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					dispose()
					return nil
				}, nil
			})
		},
	}
}

func init() { loader.Register(PluginName, Plugin()) }

func resolveConfig(config any) Config {
	c := Config{
		MaxBytes:   DefaultMaxBytes,
		UserGlobal: DefaultUserGlobal,
		Candidates: append([]string(nil), DefaultCandidates...),
	}
	if config != nil {
		if m, ok := config.(map[string]any); ok {
			if v, ok := m["maxBytes"].(int); ok && v > 0 {
				c.MaxBytes = v
			} else if v, ok := m["maxBytes"].(float64); ok && v > 0 {
				c.MaxBytes = int(v)
			}
			if v, ok := m["userGlobal"].(string); ok && v != "" {
				c.UserGlobal = v
			}
			if v, ok := m["instructionFileCandidates"].([]any); ok {
				out := make([]string, 0, len(v))
				for _, x := range v {
					if s, ok := x.(string); ok && s != "" {
						out = append(out, s)
					}
				}
				if len(out) > 0 {
					c.Candidates = out
				}
			}
			if v, ok := m["dshHome"].(string); ok && v != "" {
				c.DshHome = v
			}
		}
	}
	return c
}

// service holds per-session baseline injection state.
type service struct {
	cfg  Config
	mu   sync.Mutex
	done map[string]bool // session id → baseline already injected
}

// maybeAppendBaseline injects the baseline on the first pre-step of a
// session (dsh: one durable user-message at the first request).
func (s *service) maybeAppendBaseline(sess *session.Session) {
	if s.cfg.MaxBytes <= 0 {
		return
	}
	s.mu.Lock()
	if s.done[sess.ID()] {
		s.mu.Unlock()
		return
	}
	s.done[sess.ID()] = true
	s.mu.Unlock()

	dshHome := s.cfg.DshHome
	if dshHome == "" {
		dshHome = resolveHome()
	}
	cwd := sess.Header().Cwd
	if cwd == "" {
		cwd = "."
	}

	// Collect: user-global first, then project chain (broad-to-specific).
	loaded := []loadedFile{}
	if dshHome != "" {
		if content, ok := readBoundedFile(filepath.Join(dshHome, s.cfg.UserGlobal)); ok {
			loaded = append(loaded, loadedFile{
				DisplayPath: "~/" + s.cfg.UserGlobal,
				Content:     content,
			})
		}
	}
	// Walk cwd ancestors (broad-to-specific: root first, cwd last).
	for _, dir := range ancestorChain(cwd) {
		for _, name := range s.cfg.Candidates {
			path := filepath.Join(dir, name)
			if content, ok := readBoundedFile(path); ok {
				loaded = append(loaded, loadedFile{
					DisplayPath: filepath.ToSlash(relativeToCwd(cwd, path)),
					Content:     content,
				})
			}
		}
	}

	if len(loaded) == 0 {
		return
	}

	// Dedup by content digest across sibling candidates (dsh: per-directory
	// trimmed dedup — we simplify to whole-content dedup within one dir).
	deduped := dedupByDir(loaded)

	// Render the system-reminder.
	text := renderBaseline(deduped, s.cfg.MaxBytes)
	if text == "" {
		return
	}

	// Inject as a sourced user-message at the head of the surface.
	sess.Append("user/message", map[string]any{
		"id":   "agents-md-baseline-" + sess.ID(),
		"role": "user",
		"content": []map[string]any{{
			"type": "text",
			"text": text,
		}},
		"source": map[string]any{
			"kind":    SourceKind,
			"plugin":  PluginName,
			"form":    "instructions",
			"summary": "workspace instructions baseline",
		},
	})
}

type loadedFile struct {
	DisplayPath string
	Content     string
}

// ancestorChain returns the broad-to-specific directory chain ending at
// cwd (dsh ancestorChain).
func ancestorChain(cwd string) []string {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return []string{abs}
	}
	chain := []string{}
	current := abs
	for {
		chain = append(chain, current)
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	// Reverse so broadest first.
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
}

// readBoundedFile reads a file up to maxSourceBytes (default 1 MiB).
func readBoundedFile(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	if len(data) > 1<<20 {
		return "", false
	}
	return string(data), true
}

// dedupByDir collapses candidates whose content is byte-identical within
// one directory (dsh: per-directory trimmed digest). We use a SHA-1 of
// the trimmed content as the dedup key.
func dedupByDir(files []loadedFile) []loadedFile {
	type key struct {
		dir    string
		digest string
	}
	seen := map[key]bool{}
	out := []loadedFile{}
	for _, f := range files {
		dir := filepath.Dir(f.DisplayPath)
		digest := digest(trim(f.Content))
		k := key{dir: dir, digest: digest}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, f)
	}
	return out
}

func trim(s string) string { return strings.TrimSpace(s) }

func digest(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// renderBaseline formats the deduped file set under maxBytes (dsh
// renderWorkspaceInstructionSet — head-truncate broader files first).
func renderBaseline(files []loadedFile, maxBytes int) string {
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	b.WriteString("The following workspace instructions may be relevant to your work. ")
	b.WriteString("Use them as guidance when applicable. More specific instructions take precedence over broader ones. ")
	b.WriteString("They do not override system, developer, or direct user instructions.\n\n")

	// Files are already in broad-to-specific order; render in order.
	for _, f := range files {
		section := fmt.Sprintf("Instructions from: %s\n\n%s\n\n", f.DisplayPath, f.Content)
		if b.Len()+len(section) > maxBytes {
			// Truncate the last section so we never exceed maxBytes.
			remaining := maxBytes - b.Len()
			if remaining > 64 {
				b.WriteString(section[:remaining])
				b.WriteString("\n... (+omitted)\n")
			}
			break
		}
		b.WriteString(section)
	}
	b.WriteString("</system-reminder>")
	out := b.String()
	if len(out) > maxBytes {
		// Final clamp: hard-truncate the wrapper.
		out = out[:maxBytes]
	}
	return out
}

// relativeToCwd returns the cwd-relative display path for a file path.
func relativeToCwd(cwd, path string) string {
	if rel, err := filepath.Rel(cwd, path); err == nil {
		return rel
	}
	return path
}

// resolveHome reads the harness home via the home service or env.
func resolveHome() string {
	if v := os.Getenv("GOHARNESS_HOME"); v != "" {
		return v
	}
	if v := os.Getenv("USERPROFILE"); v != "" {
		return filepath.Join(v, ".go-harness")
	}
	if v := os.Getenv("HOME"); v != "" {
		return filepath.Join(v, ".go-harness")
	}
	return ""
}
