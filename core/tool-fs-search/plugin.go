package toolfssearch

import (
	"context"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/tools"
	"go-harness/host/subprocess"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// LoaderName is the cordis.yml entry / loader.Register key.
const LoaderName = "tool-fs-search"

// ServiceName is the cordis service key (held for future Phase-2
// extensions that want to query search state; not used yet).
const ServiceName = "toolfssearch"

// Plugin wires the two model-facing search tools onto the runtime.
// Inject: tools + subprocess + systemPrompt (the last is a
// future-proofing for Phase 2 cards; Phase 1 reads no system-prompt
// shape).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{"tools", "subprocess"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, cfg any) error {
	conf := resolveConfig(cfg)
	if err := validateConfig(conf); err != nil {
		return err
	}
	toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return fmt.Errorf("tool-fs-search: tools service missing")
	}
	var runtime subprocess.Runtime
	if r, ok := cordis.GetAs[subprocess.Runtime](ctx, "subprocess"); ok {
		runtime = r
	}
	_ = runtime
	// Resolve the binary up front so an unsupported platform fails
	// the plugin's Apply (not at first tool call) — dsh fail-closed
	// gate.
	rgPath, err := ResolvePath()
	if err != nil {
		return fmt.Errorf("tool-fs-search: %w", err)
	}
	_ = rgPath // used inside the closures via the resolve-memoized path

	spawner, err := newRgSpawner(ctx)
	if err != nil {
		return err
	}

	// Register the two tools. The closures capture conf + spawner;
	// the workdir + signal are read fresh from each rc.
	if err := registerGlobTool(ctx, toolls, conf, spawner); err != nil {
		return fmt.Errorf("tool-fs-search: register glob: %w", err)
	}
	if err := registerGrepTool(ctx, toolls, conf, spawner); err != nil {
		return fmt.Errorf("tool-fs-search: register grep: %w", err)
	}
	return nil
}

func init() { loader.Register(LoaderName, Plugin()) }

// registerGlobTool wires the `glob` tool onto the runtime.
func registerGlobTool(ctx *cordis.Context, toolls *tools.ToolRuntime, cfg Config, spawner RipgrepSpawner) error {
	conf := cfg
	dispose, err := toolls.Register(&tools.ToolDefinition{
		Name:        "glob",
		Description: "在工作目录（或指定 path）下按 glob 模式查找文件。模式按 ripgrep 语法（不带 `/` 的模式匹配任何深度的 basename）。返回 workdir-relative 路径列表（最多 globMaxResults 项）。",
		Parameters: losslessjson.MustUnmarshal([]byte(
			`{"type":"object","properties":{"pattern":{"type":"string","description":"glob 模式，例如 *.go 或 src/**/*.ts"},"path":{"type":"string","description":"搜索根目录；省略则使用会话 cwd"}},"required":["pattern"]}`)),
		ConcurrencySafe: true,
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rd := projectRunContext(rc)
			res, err := applyGlobTool(ctx, args, rd, conf, spawner)
			if err != nil {
				return nil, err
			}
			return res.Value, nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			// Render-as-text fallback (dsh parity when no Meta field):
			// unwrap the canonical sample, format the path list,
			// emit one text block.
			m, _ := value.(map[string]any)
			raw, _ := m["paths"].([]any)
			paths := make([]string, 0, len(raw))
			for _, p := range raw {
				if s, ok := p.(string); ok {
					paths = append(paths, s)
				}
			}
			root, _ := m["root"].(string)
			if root == "" {
				root = "."
			}
			text := root + "\n" + formatGlobOutput(paths, len(paths), false)
			return []llm.ContentBlock{llm.NewTextBlock(text)}, nil
		},
	})
	if err != nil {
		return err
	}
	_ = ctx.Effect(func() (func() error, error) {
		return func() error { dispose(); return nil }, nil
	})
	return nil
}

// registerGrepTool wires the `grep` tool onto the runtime.
func registerGrepTool(ctx *cordis.Context, toolls *tools.ToolRuntime, cfg Config, spawner RipgrepSpawner) error {
	conf := cfg
	dispose, err := toolls.Register(&tools.ToolDefinition{
		Name:        "grep",
		Description: "用 ripgrep 在工作目录（或指定 path）下搜索正则匹配；返回每条匹配的 path:lineNumber:line。include 是单一 glob 过滤（接受 brace 展开），最多 grepMaxMatches 条。",
		Parameters: losslessjson.MustUnmarshal([]byte(
			`{"type":"object","properties":{"pattern":{"type":"string","description":"ripgrep 正则"},"path":{"type":"string","description":"搜索文件或目录"},"include":{"type":"string","description":"单一 glob 过滤（例 *.go 或 src/**/*.{ts,tsx}）"}},"required":["pattern"]}`)),
		ConcurrencySafe: true,
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rd := projectRunContext(rc)
			res, err := applyGrepTool(ctx, args, rd, conf, spawner)
			if err != nil {
				return nil, err
			}
			return res.Value, nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			raw, _ := m["matches"].([]any)
			matches := make([]GrepMatch, 0, len(raw))
			for _, r := range raw {
				rec, ok := r.(map[string]any)
				if !ok {
					continue
				}
				path, _ := rec["path"].(string)
				lineNum, _ := rec["lineNumber"].(int)
				line, _ := rec["line"].(string)
				matches = append(matches, GrepMatch{Path: path, LineNumber: lineNum, Line: line})
			}
			text := formatGrepMatches(matches, false, len(matches))
			return []llm.ContentBlock{llm.NewTextBlock(text)}, nil
		},
	})
	if err != nil {
		return err
	}
	_ = ctx.Effect(func() (func() error, error) {
		return func() error { dispose(); return nil }, nil
	})
	return nil
}

// projectRunContext extracts the workdir + signal from a real
// tools.RunContext. Tests can pass a plain runContextLite; the
// closures only need these two fields.
func projectRunContext(rc tools.RunContext) runContextLite {
	wd := ""
	if rc.Session != nil {
		wd = rc.Session.Header().Cwd
	}
	return runContextLite{
		Workdir: wd,
		Signal:  rc.Signal,
	}
}

// Compile-time guard: confirm the newRgSpawner return satisfies the
// RipgrepSpawner interface (the linter catches mismatches at the
// call sites but the assertion documents intent).
var _ RipgrepSpawner = (*rgSpawner)(nil)
