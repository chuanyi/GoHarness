// Package spillpolicy is the Go port of @deepseek-ai/dsh-spill-policy: the
// result shaper that keeps oversized plain-text tool results out of the
// model's context. When an accepted result's UTF-8 size exceeds
// maxInlineBytes, it saves the FULL text to a session-scoped spill
// artifact (ctx spillStore) and replaces the model-facing result with a
// bounded head/tail preview plus the backend's locator and retrieval
// guidance.
//
// Go adaptations (§3.1 discipline): dsh registers an async
// tools/post-execute listener; the Go port installs the runtime's
// lock-external PostHook instead — storage I/O must not run under the
// scheduler lock. The durable dispatch-log arm (tool/code-dispatch) has no
// go-harness equivalent and is not ported.
//
// Deliberately narrow (dsh): maxInlineBytes omitted ⇒ true no-op;
// plain-text results only; read skipped (avoids read → spill → read
// loops); best-effort — no session owner, no backend, or a save failure
// keeps the original inline result and never turns a success into isError.
package spillpolicy

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/spill"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// flattenPlainText flattens an all-text content to one UTF-8 string; a
// non-text block yields "" (dsh flattenPlainText).
func flattenPlainText(content []llm.ContentBlock) (string, bool) {
	var b strings.Builder
	for _, blk := range content {
		if blk.Type != llm.BlockText {
			return "", false
		}
		b.WriteString(blk.Text)
	}
	return b.String(), true
}

// preview splits budget bytes across the two ends, rune-boundary safe
// (dsh preview via TextRetainer{kind:'headTail'}).
func preview(text string, budget int) (string, int) {
	if budget <= 0 || text == "" {
		return "", len(text)
	}
	headBytes := (budget + 1) / 2
	tailBytes := budget / 2
	total := len(text)
	// head: 最多 headBytes，回退到 rune 边界。
	head := text
	if len(head) > headBytes {
		head = head[:headBytes]
		for len(head) > 0 && !utf8.ValidString(head) {
			head = head[:len(head)-1]
		}
	}
	// tail: 最后 tailBytes 字节，前进到 rune 边界。
	tail := ""
	if tailBytes > 0 && total > 0 {
		start := total - tailBytes
		if start < 0 {
			start = 0
		}
		tail = text[start:]
		for len(tail) > 0 && !utf8.ValidString(tail) {
			tail = tail[1:]
		}
	}
	omitted := total - len(head) - len(tail)
	return head + tail, omitted
}

// notice renders the spill-notice line (dsh spillNotice):
// (Omitted N bytes. Full formatted result stored at: <locator>. <hint>)
func notice(omittedBytes int, ref spill.Ref) string {
	return fmt.Sprintf("(Omitted %d bytes. Full formatted result stored at: %s. %s)",
		omittedBytes, ref.Locator, ref.RetrievalHint)
}

// Policy is the spill-policy state (config cap + service refs).
type Policy struct {
	ctx *cordis.Context
	cap int
}

func init() { loader.Register("spill-policy", Plugin()) }

// Plugin installs the post-execute result shaper. maxInlineBytes omitted ⇒
// the plugin registers nothing (a true no-op, dsh behavior).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "spill-policy",
		Inject: []string{"tools"},
		Apply: func(ctx *cordis.Context, config any) error {
			cap, ok := 0, false
			if m, ok2 := config.(map[string]any); ok2 {
				if v, ok3 := m["maxInlineBytes"].(int); ok3 {
					cap, ok = v, true
				} else if f, ok3 := m["maxInlineBytes"].(float64); ok3 {
					cap, ok = int(f), true
				}
			}
			if !ok {
				return nil // 未配置 ⇒ 完全无操作
			}
			if cap < 0 {
				return fmt.Errorf("spill-policy: maxInlineBytes must be a non-negative integer (got %d)", cap)
			}
			rt, ok2 := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok2 {
				return fmt.Errorf("spill-policy: tools service missing")
			}
			p := &Policy{ctx: ctx, cap: cap}
			rt.SetPostHook(p.shapeResult)
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					rt.SetPostHook(nil)
					return nil
				}, nil
			})
		},
	}
}

// shapeResult is the PostHook: bound one accepted oversized plain-text
// result (dsh spill-policy post-execute arm).
func (p *Policy) shapeResult(input tools.ExecutionInput, post *tools.PostExecuteRequest) {
	if post.Decision == tools.DecisionReplace || post.Decision == tools.DecisionBlock {
		return // 值替换与 block 决策原样通过（dsh）
	}
	res := &post.Result
	if res.IsError {
		return
	}
	// read 跳过：避免 read → spill → read 循环（dsh 跳过 read）。
	if input.Name == "read" {
		return
	}
	text, ok := flattenPlainText(res.Content)
	if !ok {
		return // 非纯文本结果不整形
	}
	total := len(text)
	if total <= p.cap {
		return
	}
	if input.Session == nil {
		p.ctx.Logger().Warn("spill-policy: no session owner; keeping the inline content", "tool", input.Name)
		return
	}
	store, ok := cordis.GetAs[spill.Store](p.ctx, "spillStore")
	if !ok {
		p.ctx.Logger().Warn("spill-policy: no spillStore backend loaded; keeping the inline content", "tool", input.Name)
		return
	}
	ref, err := store.SaveText(spill.SaveText{
		Owner:         spill.Owner{SessionID: input.Session.ID()},
		Source:        spill.Source{ToolName: input.Name, CallID: input.CallID, Label: "result"},
		SuggestedName: input.Name + ".txt",
		Content:       text,
	})
	if err != nil {
		// Best-effort：存储失败绝不让成功调用变 isError、也不藏起内联结果。
		p.ctx.Logger().Warn("spill-policy: saveText failed; keeping the inline content", "tool", input.Name, "error", err)
		return
	}
	// 预告字节成本记入预算：替换（preview + 空行 + notice）绝不超 cap。
	reserve := len(notice(total, ref)) + 2
	budget := p.cap - reserve
	if budget < 0 {
		budget = 0
	}
	kept, omitted := preview(text, budget)
	replaced := notice(omitted, ref)
	if kept != "" {
		replaced = kept + "\n\n" + replaced
	}
	if len(replaced) > p.cap {
		// notice 本身超预算：无 within-cap 替换，保留内联（孤儿 spill
		// 文件无害，dsh 同语义）。
		p.ctx.Logger().Warn("spill-policy: spill notice exceeds maxInlineBytes; keeping the inline content", "tool", input.Name)
		return
	}
	res.Content = []llm.ContentBlock{llm.NewTextBlock(replaced)}
}
