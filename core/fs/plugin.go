// Package fs is the Go port of @deepseek-ai/dsh-fs + dsh-fs-local +
// dsh-tool-fs + dsh-tool-str-replace-editor (Phase 2c consolidation;
// v0.1.5-rc.2 parity additions across this package). The abstract
// FileSystem (ctx service "fs"), a local workspace-rooted
// implementation, and the file tools read / write / edit /
// list_dir live here.
//
// Adaptations (docs/migration.md §3):
//   - Until the sandbox phase lands, Local enforces workspace
//     containment itself (no path escapes the configured root);
//   - write/edit tools remain gated through the approval hook
//     (RequiresApproval); fs-observation-policy adds the dsh
//     read-before-edit / version-guarded write layer on top of that
//     (a future refinement collapses the two — for now the approval
//     hook stays as the user-visible gate);
//   - fs/write-intent (waterfall), fs/edit-intent (waterfall), and
//     fs/observed (emit) events carry the dsh payload shape so
//     fs-observation-policy can mount without an adapter.
package fs

import (
	"context"
	"fmt"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/attachment"
	"go-harness/core/sandbox"
	sandboxpolicy "go-harness/core/sandbox-policy"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

func init() { loader.Register("fs", Plugin()) }

// Plugin provides the fs service and registers the file tools
// (dsh: fs-local + tool-fs + tool-str-replace-editor consolidated
// into one plugin). When the sandboxPolicy service is present,
// write/edit calls consult it: the read-only mode denies writes.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "fs",
		Inject: []string{"tools"},
		Apply: func(ctx *cordis.Context, config any) error {
			root := "."
			if m, ok := config.(map[string]any); ok {
				if r, ok := m["root"].(string); ok && r != "" {
					root = r
				}
			}
			local := NewLocal(root)
			if _, err := ctx.Provide("fs", local, nil); err != nil {
				return err
			}
			// 可选依赖：sandbox 策略（无沙箱时保持原有行为）。
			var policy *sandboxpolicy.Policy
			if p, ok := cordis.GetAs[*sandboxpolicy.Policy](ctx, "sandboxPolicy"); ok {
				policy = p
			}
			return RegisterFileTools(ctx, local, policy)
		},
	}
}

// RegisterFileTools registers read / write / edit (dsh tool-fs) and
// list_dir on the runtime, bound to the plugin's lifetime.
func RegisterFileTools(ctx *cordis.Context, l *Local, policy *sandboxpolicy.Policy) error {
	toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return fmt.Errorf("fs: tools service missing")
	}
	// Filesystem sandbox (dsh fs-sandbox + tool-fs escalation): confining
	// whenever a sandbox policy is composed.
	var sb *fsSandbox
	if policy != nil {
		sb = &fsSandbox{
			mode: policy.ModeFor,
			approver: func() sandbox.Approver {
				asker, _ := cordis.GetAs[sandbox.EscalationAsker](ctx, "approval")
				return sandbox.ApproverOf(asker)
			},
		}
	}
	// 事件发射绑定插件 ctx（dsh 作用域事件；本阶段树级广播）。
	emitObserved := func(target FsTarget, observation FsObservation, agentID string) {
		cordis.Emit(ctx, Observed, ObservedPayload{
			Target: target, Observation: observation, AgentID: agentID,
		})
	}
	emitWriteIntent := func(target FsTarget, agentID string, size int) *FsWriteIntent {
		// waterfall: fs-observation-policy supplies the real intent;
		// no listener ⇒ default createIfAbsent.
		res, err := cordis.Waterfall(ctx, WriteIntent,
			IntentPayload{Target: target, AgentID: agentID, Size: size},
			func() (*FsWriteIntent, error) { return nil, nil })
		if err != nil || res != nil {
			if res == nil {
				res = &FsWriteIntent{Kind: IntentCreateIfAbsent}
			}
			return res
		}
		return &FsWriteIntent{Kind: IntentCreateIfAbsent}
	}
	emitEditIntent := func(target FsTarget, agentID string, size int) (*FsVersion, error) {
		// waterfall: fs-observation-policy supplies the expected
		// version (or vetoes via FS_NOT_OBSERVED / FS_NOT_FOUND);
		// no listener ⇒ no version guard (the executor falls back
		// to createIfAbsent).
		res, err := cordis.Waterfall(ctx, EditIntent,
			IntentPayload{Target: target, AgentID: agentID, Size: size},
			func() (*FsVersion, error) { return nil, nil })
		return res, err
	}
	reg := func(def *tools.ToolDefinition) error {
		dispose, err := toolls.Register(def)
		if err != nil {
			return err
		}
		return ctx.Effect(func() (func() error, error) {
			return func() error { dispose(); return nil }, nil
		})
	}

	if err := registerDshFileTools(reg, l, fileToolHooks{
		sb:              sb,
		emitObserved:    emitObserved,
		emitWriteIntent: emitWriteIntent,
		emitEditIntent:  emitEditIntent,
	}); err != nil {
		return err
	}
	// read_image resolves the attachment store and the calling route lazily:
	// both may mount after fs.
	if err := reg(readImageTool(l, fileToolHooks{emitObserved: emitObserved}, imageRouteHooks{
		images: func() attachment.ImageSaver { return attachment.Images(attachment.Provider(ctx)) },
		route: func(agentID string) (string, string, bool) {
			agents, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			if !ok {
				return "", "", false
			}
			a, ok := agents.Get(agentID)
			if !ok {
				return "", "", false
			}
			// The session's latest routed request, then the agent options.
			if p, m, _, ok := agent.FoldLastRequestConfig(a.Session()); ok {
				return p, m, true
			}
			o := a.Options()
			return o.Provider, o.Model, o.Provider != ""
		},
		modelInfo: func(c context.Context, provider, model string) (llm.ResolvedModelInfo, error) {
			rt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
			if !ok {
				return llm.ResolvedModelInfo{}, fmt.Errorf("llm service missing")
			}
			return rt.ResolveModelInfo(c, provider, model)
		},
	})); err != nil {
		return err
	}
	// Tool guidance (dsh tool:read / tool:write / tool:edit sections);
	// optional — a harness without systemPrompt still gets the tools.
	if sp, ok := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt"); ok {
		for _, sec := range [][2]string{{"tool:read", readGuidance}, {"tool:write", writeGuidance}, {"tool:edit", editGuidance}} {
			dispose, err := sp.Section(sec[0], sec[1])
			if err != nil {
				return err
			}
			if err := ctx.Effect(func() (func() error, error) {
				return func() error { dispose(); return nil }, nil
			}); err != nil {
				return err
			}
		}
	}

	if err := reg(&tools.ToolDefinition{
		Name:            "list_dir",
		Description:     "列出工作区内的目录内容。",
		Parameters:      losslessjson.MustUnmarshal([]byte(`{"type":"object","properties":{"path":{"type":"string","description":"相对工作区的目录路径，默认 '.'"}}}`)),
		ConcurrencySafe: true,
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			path := "."
			if m, ok := args.(map[string]any); ok {
				if p, ok := m["path"].(string); ok && p != "" {
					path = p
				}
			}
			entries, err := l.ForCall(rc).List(ctx, path)
			if err != nil {
				return nil, err
			}
			list := make([]any, 0, len(entries))
			for _, e := range entries {
				list = append(list, map[string]any{"name": e.Name, "dir": e.Dir, "size": e.Size})
			}
			return map[string]any{"path": path, "entries": list}, nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			entries, _ := m["entries"].([]any)
			var b strings.Builder
			fmt.Fprintf(&b, "目录 %v:\n", m["path"])
			for _, e := range entries {
				em, _ := e.(map[string]any)
				mark := ""
				if em["dir"] == true {
					mark = "/"
				}
				fmt.Fprintf(&b, "  %v%v\n", em["name"], mark)
			}
			return []llm.ContentBlock{llm.NewTextBlock(b.String())}, nil
		},
	}); err != nil {
		return err
	}
	return nil
}
