package toolstrreplaceeditor

import (
	"context"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// LoaderName is the cordis.yml entry / loader.Register key.
const LoaderName = "tool-str-replace-editor"

// DefaultMaxOutputChars is the byte cap on view / read output. dsh
// default 16000; Phase 2 ships the same.
const DefaultMaxOutputChars = 16000

// DefaultDescription is the model-facing tool description. The dsh
// description is multi-line and config-overridable; Phase 2 ships
// the dsh default verbatim.
const DefaultDescription = `str_replace_editor 工具（dsh @deepseek-ai/dsh-tool-str-replace-editor）。

四个命令：
- "view"：查看文件内容（带行号）或两层级目录列表。可选 view_range [start, end]（1-based，-1 表示到文件末尾）。
- "create"：创建新文件。文件已存在则失败。必须提供 file_text。
- "str_replace"：将文件中唯一出现的 old_str 替换为 new_str。0 个匹配或 ≥2 个匹配都会失败；new_str 为 null 表示删除。
- "insert"：在 insert_line（零基行索引）之后插入 new_str。insert_line 范围 [0, lines.length]。

所有写入操作在 sandboxPolicy.ModeFor(agentID) == "read-only" 时被拒绝。`

// Config is the composition entry (dsh Config subset).
type Config struct {
	MaxOutputChars int
	Description    string
}

// defaultConfig returns the dsh defaults.
func defaultConfig() Config {
	return Config{
		MaxOutputChars: DefaultMaxOutputChars,
		Description:    DefaultDescription,
	}
}

// resolveConfig decodes the loader config map.
func resolveConfig(cfg any) Config {
	c := defaultConfig()
	if m, ok := cfg.(map[string]any); ok {
		if v, ok := m["maxOutputChars"].(int64); ok && v > 0 {
			c.MaxOutputChars = int(v)
		} else if v, ok := m["maxOutputChars"].(int); ok && v > 0 {
			c.MaxOutputChars = v
		}
		if v, ok := m["description"].(string); ok && v != "" {
			c.Description = v
		}
	}
	return c
}

// Plugin wires the str_replace_editor tool onto the runtime.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{"tools", "fs"},
		Apply:  apply,
	}
}

func init() { loader.Register(LoaderName, Plugin()) }

func apply(ctx *cordis.Context, cfg any) error {
	conf := resolveConfig(cfg)
	toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return fmt.Errorf("tool-str-replace-editor: tools service missing")
	}
	fsys, ok := fsProvider(ctx)
	if !ok {
		return fmt.Errorf("tool-str-replace-editor: fs service missing")
	}
	dispose, err := toolls.Register(&tools.ToolDefinition{
		Name:             "str_replace_editor",
		Description:      conf.Description,
		Parameters:       toolParameters(),
		ConcurrencySafe:  false,
		RequiresApproval: true,
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			callFS := fsys
			if adapter, ok := fsys.(*fsLocalAdapter); ok {
				callFS = &fsLocalAdapter{local: adapter.local.ForCall(rc)}
			}
			return runCommand(ctx, args, rc, callFS, conf)
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			return renderCommand(value)
		},
	})
	if err != nil {
		return fmt.Errorf("tool-str-replace-editor: register: %w", err)
	}
	_ = ctx.Effect(func() (func() error, error) {
		return func() error { dispose(); return nil }, nil
	})
	return nil
}
