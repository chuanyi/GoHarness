// Package toolpresent is the Go port of @deepseek-ai/dsh-tool-present: the
// `present` tool declares existing files as final deliverables. A
// successful final result appends `deliverables/presented` to the owning
// Session; the Web client renders a file card per declared path and opens
// the current source file (contents are never copied).
package toolpresent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	agentloop "go-harness/core/agent-loop"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// ToolName is the model-facing tool name.
const ToolName = "present"

// description is the dsh tool description, verbatim.
const description = "Declare existing files as final deliverables for the user. " +
	"Use it when the user needs a separate file, especially Office documents, spreadsheets, and slide decks; " +
	"prefer your final response when that suffices. The user opens the current files; their contents are not copied."

var parameters = losslessjson.MustUnmarshal([]byte(`{"type":"object","properties":{` +
	`"files":{"type":"array","description":"Usually the 1-2 most important deliverables; at most 4 per call.",` +
	`"items":{"type":"object","additionalProperties":false,"properties":{` +
	`"path":{"type":"string","description":"Path of an existing regular file. Relative paths use the Session working directory."},` +
	`"description":{"type":"string","description":"Brief description for the user."}},` +
	`"required":["path"]}}},` +
	`"required":["files"]}`))

// presentedFile is one declared file (dsh PresentedFile).
type presentedFile struct {
	Path        string `json:"path"`
	Description string `json:"description,omitempty"`
}

type delivery struct {
	session *session.Session
	turn    int
	files   []presentedFile
}

// Tool owns the definition and the executions awaiting their final result.
type Tool struct {
	maxFiles    int
	projections *sessionproj.SessionProjectionRegistry

	mu      sync.Mutex
	pending map[string]delivery // by session id + call id
}

func pendingKey(sessionID, callID string) string { return sessionID + "\x00" + callID }

// Definition is the registered tool.
func (t *Tool) Definition() *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:        ToolName,
		Description: description,
		Parameters:  parameters,
		Execute:     t.execute,
		Render: func(_, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			var lines []string
			files, _ := m["files"].([]any)
			for _, f := range files {
				fm, _ := f.(map[string]any)
				p, _ := fm["path"].(string)
				lines = append(lines, "Presented "+p)
			}
			return []llm.ContentBlock{llm.NewTextBlock(strings.Join(lines, "\n"))}, nil
		},
	}
}

func (t *Tool) execute(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
	sess := rc.Session
	if sess == nil {
		return nil, errors.New("present requires an agent Session")
	}
	var boundary agentloop.TurnBoundaryProjection
	if t.projections != nil {
		boundary, _ = t.projections.StateOf(sess, agentloop.TurnBoundaryProjectionKey).(agentloop.TurnBoundaryProjection)
	}
	if boundary.OpenTurnStartSeq == nil {
		return nil, errors.New("present requires an open turn")
	}
	m, _ := args.(map[string]any)
	raw, _ := m["files"].([]any)
	if len(raw) == 0 || len(raw) > t.maxFiles {
		return nil, fmt.Errorf("present accepts 1 to %d files", t.maxFiles)
	}
	cwd := sess.Header().Cwd
	if cwd == "" {
		return nil, errors.New("present requires a workspace")
	}
	files := make([]presentedFile, 0, len(raw))
	for _, item := range raw {
		fm, _ := item.(map[string]any)
		p, _ := fm["path"].(string)
		if strings.TrimSpace(p) == "" {
			return nil, errors.New("present requires a non-empty file path")
		}
		target := p
		if !filepath.IsAbs(target) {
			target = filepath.Join(cwd, target)
		}
		if entry, err := os.Lstat(target); err == nil && !entry.Mode().IsRegular() {
			return nil, fmt.Errorf("Cannot present %s: not a regular file", p) //nolint:staticcheck // dsh message, verbatim
		}
		info, err := os.Stat(target)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("Cannot present %s: file not found. Check the path, create the file if needed, and retry.", p) //nolint:staticcheck // dsh message, verbatim
			}
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("Cannot present %s: not a regular file", p) //nolint:staticcheck // dsh message, verbatim
		}
		f := presentedFile{Path: p}
		if d, ok := fm["description"].(string); ok {
			f.Description = d
		}
		files = append(files, f)
	}
	t.mu.Lock()
	t.pending[pendingKey(sess.ID(), rc.CallID)] = delivery{session: sess, turn: boundary.LastTurn, files: files}
	t.mu.Unlock()
	out := make([]any, 0, len(files))
	for _, f := range files {
		entry := map[string]any{"path": f.Path}
		if f.Description != "" {
			entry["description"] = f.Description
		}
		out = append(out, entry)
	}
	return map[string]any{"turn": boundary.LastTurn, "files": out}, nil
}

// onResult appends the declaration once the call's final result succeeded
// (dsh tools/result listener).
func (t *Tool) onResult(p tools.ResultPayload) {
	if p.Input.Session == nil {
		return
	}
	key := pendingKey(p.Input.Session.ID(), p.Input.CallID)
	t.mu.Lock()
	d, ok := t.pending[key]
	delete(t.pending, key)
	t.mu.Unlock()
	if !ok || p.Result.IsError {
		return
	}
	files := make([]any, 0, len(d.files))
	for _, f := range d.files {
		entry := map[string]any{"path": f.Path}
		if f.Description != "" {
			entry["description"] = f.Description
		}
		files = append(files, entry)
	}
	d.session.Append("deliverables/presented", map[string]any{"turn": d.turn, "callId": p.Input.CallID, "files": files})
}

// New builds the tool with a per-call file limit.
func New(maxFiles int, projections *sessionproj.SessionProjectionRegistry) *Tool {
	return &Tool{maxFiles: maxFiles, projections: projections, pending: map[string]delivery{}}
}

// Plugin mounts `present` (dsh config maxFiles, default 8).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "tool-present",
		Inject: []string{"tools", "sessionProjections"},
		Apply: func(ctx *cordis.Context, config any) error {
			maxFiles := 8
			if m, ok := config.(map[string]any); ok {
				if v, present := m["maxFiles"]; present {
					n, ok := v.(int)
					if f, isFloat := v.(float64); isFloat && f == float64(int(f)) {
						n, ok = int(f), true
					}
					if !ok || n < 1 {
						return errors.New("present requires a positive integer maxFiles")
					}
					maxFiles = n
				}
			}
			rt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return errors.New("tool-present: tools service missing")
			}
			proj, _ := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
			tool := New(maxFiles, proj)
			if _, err := cordis.On(ctx, tools.ResultEvent, tool.onResult); err != nil {
				return err
			}
			dispose, err := rt.Register(tool.Definition())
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

func init() { loader.Register("tool-present", Plugin()) }
