package sessiontitle

// The model revision: one cheap auxiliary call that replaces the
// deterministic fallback with an actual summary of what the user asked for.
// Port of dsh session-title-llm + session-title-first-prompt-llm, following
// the same shape as core/compaction-basic's summarizer.
//
// Every failure here is non-fatal by design. The fallback title is already
// in the log before this runs, so a missing API key, a timeout, a refusal or
// a truncated response all degrade to "the title stays deterministic" — never
// to "the session has no name".

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// providerName identifies this generator in the title event's provenance
// (dsh registers the plugin name; go-harness folds both plugins into one).
const providerName = "session-title-first-prompt-llm"

// systemPrompt is dsh's stable language-aware instruction, verbatim.
func systemPrompt(cfg LlmConfig) string {
	return strings.Join([]string{
		"Create a concise title for an AI coding-assistant session from the supplied human messages.",
		"Return only the title on one line, **in plain text of natural language**, with no quotes, prefix, explanation, Markdown, XML, or terminal control codes. No code is allowed.",
		"Use the language of the messages.",
		fmt.Sprintf("Aim for about %d words in non-CJK languages or %d CJK characters.", cfg.TargetWords, cfg.TargetCjkCharacters),
	}, "\n")
}

// frameMessages renders the selected messages as JSON so user text cannot
// break the structural delimiters (dsh frameMessages).
func frameMessages(msgs []UserMessage) (string, error) {
	wire := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		wire = append(wire, map[string]any{"seq": m.Seq, "text": m.Text})
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		return "", err
	}
	return "Generate the session title from this JSON array of human messages:\n" + string(raw), nil
}

// selectMessages applies the configured cadence (dsh shouldSchedule +
// the provider's own message selector). Returns nil when this message must
// not trigger a revision.
//
// first-prompt (the bundle default) revises exactly once, from the first
// human message of a ROOT session. Subagent children are excluded: their
// display name comes from the catalog label their parent gave them, so an
// extra model call per child would buy nothing.
func selectMessages(cfg LlmConfig, header session.Header, msgs []UserMessage) []UserMessage {
	if len(msgs) == 0 {
		return nil
	}
	if cfg.Mode == ModeAllPrompts {
		return msgs
	}
	if len(msgs) != 1 || header.ParentSession != "" {
		return nil
	}
	return msgs[:1]
}

// routedTarget reads the provider/model the conversation actually used, from
// the log's last request/header.
//
// This is deliberately a local read rather than a call into core/compaction:
// core/agent imports core/session-persistence, which imports this package, so
// this package cannot import agent or compaction without a cycle. The need
// here is also narrower — only the route, never the system prompt or tools.
func routedTarget(events []session.Event) (string, string, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != "request/header" {
			continue
		}
		var payload struct {
			Header struct {
				Config struct {
					Provider string `json:"provider"`
					Model    string `json:"model"`
				} `json:"config"`
			} `json:"header"`
		}
		raw, err := losslessjson.Marshal(events[i].Data)
		if err != nil {
			continue
		}
		if json.Unmarshal(raw, &payload) != nil {
			continue
		}
		cfg := payload.Header.Config
		if cfg.Provider == "" || cfg.Model == "" {
			continue
		}
		return cfg.Provider, cfg.Model, true
	}
	return "", "", false
}

// resolveRoute picks the revision's target: an explicitly configured pair
// wins, else the conversation's own route (dsh resolveRoute).
func (s *Service) resolveRoute(events []session.Event) (string, string, bool) {
	if s.cfg.LLM.Provider != "" && s.cfg.LLM.Model != "" {
		return s.cfg.LLM.Provider, s.cfg.LLM.Model, true
	}
	return routedTarget(events)
}

// reviseWithLlm runs the optional model revision for one job.
func (s *Service) reviseWithLlm(gctx context.Context, sess *session.Session, j job, msgs []UserMessage) {
	if !s.cfg.LLM.Auto || s.llmrt == nil {
		return
	}
	selected := selectMessages(s.cfg.LLM, sess.Header(), msgs)
	if len(selected) == 0 {
		return
	}
	provider, model, ok := s.resolveRoute(sess.Events())
	if !ok {
		// 首条消息落地时通常还没有 request/header（模型请求尚未发出）。
		// 把任务停在这里，等本回合的路由事件把它放行——这样辅助调用
		// 用的正是用户为这次对话选定的模型。
		s.awaitRoute(j)
		return
	}
	framed, err := frameMessages(selected)
	if err != nil {
		return
	}
	if len(framed) > s.cfg.LLM.MaxInputBytes {
		s.ctx.Logger().Warn("session-title: framed messages exceed maxInputBytes; keeping the fallback",
			"session", j.sessionID, "bytes", len(framed))
		return
	}

	callCtx, cancel := context.WithTimeout(gctx, s.timeout())
	defer cancel()
	s.mu.Lock()
	st := s.state(j.sessionID)
	if st.pinned || st.revision != j.revision {
		s.mu.Unlock()
		return
	}
	st.cancel = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if st := s.states[j.sessionID]; st != nil && st.revision == j.revision {
			st.cancel = nil
		}
		s.mu.Unlock()
	}()

	text, err := s.generate(callCtx, provider, model, framed, sess.ID())
	if err != nil {
		failureCode, status := "unknown", 0
		if le, ok := llm.AsLlmError(err); ok {
			failureCode, status = le.Failure.Code, le.Failure.Status
		}
		s.ctx.Logger().Warn("session-title: model revision failed; keeping the fallback",
			"session", j.sessionID, "provider", provider, "model", model, "code", failureCode, "status", status)
		return
	}
	title := NormalizeTitle(text, s.cfg.MaxTitleBytes)
	if title == "" {
		return
	}
	seqs := make([]int64, 0, len(selected))
	for _, m := range selected {
		seqs = append(seqs, m.Seq)
	}
	s.appendTitle(sess, j, title, seqs, Source{
		Kind:     SourceProvider,
		Provider: providerName,
		Model:    &ModelRoute{Provider: provider, Model: model},
	})
}

// generate performs the one-shot auxiliary call and returns its text.
func (s *Service) generate(callCtx context.Context, provider, model, framed, sessionID string) (string, error) {
	opts := llm.GenerateOptions{
		Provider:        provider,
		Model:           model,
		ReasoningEffort: s.cfg.LLM.ReasoningEffort,
		Messages:        []llm.Message{llm.NewUserMessage(framed)},
		System:          systemPrompt(s.cfg.LLM),
		MaxTokens:       s.cfg.LLM.MaxOutputTokens,
		SessionID:       sessionID,
		Signal:          callCtx,
	}
	asm := llm.NewBlockAssembler()
	var (
		finishReason string
		finishFail   *llm.LlmFailure
	)
	if err := s.llmrt.Stream(s.ctx, opts, func(ch llm.StreamChunk) error {
		asm.Add(ch)
		if ch.Type == llm.ChunkFinish {
			finishReason = ch.Reason
			finishFail = ch.Failure
		}
		return nil
	}); err != nil {
		return "", err
	}
	switch finishReason {
	case llm.FinishError, llm.FinishAborted:
		if finishFail != nil {
			return "", &llm.LlmError{Failure: *finishFail}
		}
		return "", fmt.Errorf("title generation %s", finishReason)
	case llm.FinishMaxTokens:
		// 截断的标题是半句话，不如保留确定性兜底。
		return "", fmt.Errorf("title generation truncated at the token cap")
	}
	parts := make([]string, 0, 2)
	for _, block := range asm.Blocks() {
		switch block.Type {
		case llm.BlockText:
			parts = append(parts, block.Text)
		case llm.BlockToolCall:
			// 标题调用不给工具；模型仍要调用说明它没在回答这个问题。
			return "", fmt.Errorf("title generation returned a tool call")
		}
	}
	return strings.Join(parts, ""), nil
}
