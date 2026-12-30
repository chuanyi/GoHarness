// Package compactionbasic is the Go port of @deepseek-ai/dsh-compaction-basic:
// the replay-aware basic compaction backend — token pressure policy, retained
// verbatim tail, one-shot llm.stream summarization, and the durable
// compaction/start..summary..end transaction over a surface span.
//
// Go adaptations (docs/migration.md §3.1 discipline): automatic pressure
// checking runs from the agent loop between steps (outside every waterfall —
// it may block on the summarization LLM call), not from an agent/pre-step
// waterfall listener. The context window comes from config, not an adapter
// registry. The token estimator lives here instead of a separate token-meter
// service.
package compactionbasic

import (
	"context"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/attachment"
	"go-harness/core/compaction"
	"go-harness/core/session"
	"go-harness/llm/llm"
)

// Engine is the basic compaction service (dsh BasicCompactionEngine).
type Engine struct {
	ctx   *cordis.Context
	llmrt *llm.LlmRuntime
	cfg   Config

	warned map[string]bool
}

// AutoEnabled reports whether the agent loop should consult pressure
// compaction between steps (config auto).
func (e *Engine) AutoEnabled() bool { return e.cfg.Auto }

// routedTarget resolves the exact provider/model durably routed for the
// latest request (dsh routedTarget).
func routedTarget(sess *session.Session) (string, string, bool) {
	_, _, provider, model, ok := compaction.RequestHeader(sess)
	if !ok || provider == "" || model == "" {
		return "", "", false
	}
	return provider, model, true
}

// summarizeTarget resolves the summarization model: configured pair wins,
// then the conversation target (latest routed request), then the agent
// options fallback (dsh summarizeWithLlm target resolution).
func (e *Engine) summarizeTarget(a agent.Agent) (string, string, error) {
	if e.cfg.SummarizationProvider != "" {
		return e.cfg.SummarizationProvider, e.cfg.SummarizationModel, nil
	}
	if p, m, ok := routedTarget(a.Session()); ok {
		return p, m, nil
	}
	opts := a.Options()
	if opts.Provider != "" && opts.Model != "" {
		return opts.Provider, opts.Model, nil
	}
	return "", "", fmt.Errorf("no provider/model available for summarization: set both summarization fields, route one request, or set both agent options")
}

// CompactIfNeeded considers automatic compaction (dsh compactIfNeeded).
func (e *Engine) CompactIfNeeded(a agent.Agent, trigger compaction.Trigger, signal context.Context) (*compaction.Result, error) {
	_, _, routed := routedTarget(a.Session())
	if !routed {
		return nil, nil
	}
	spec := e.cfg.resolveSpec()
	meas := measure(a.Session())
	retain := spec.RetainTokens
	if trigger == compaction.TriggerContextOverflow {
		retain = 0 // 溢出强制一次有效缩减（dsh）
	}
	if trigger == compaction.TriggerPressure && meas.total < spec.ThresholdTokens {
		return nil, nil
	}
	var last *compaction.Result
	for attempt := 0; attempt <= e.cfg.CompactionRetries; attempt++ {
		sel, err := selectCompactableRange(a.Session(), meas, retain)
		if err != nil {
			return nil, err
		}
		if sel == nil {
			break
		}
		res, err := e.compactRegionTurn(a, sel, signal)
		if err != nil {
			return nil, err
		}
		last = res
		if trigger == compaction.TriggerContextOverflow {
			return res, nil
		}
		meas = measure(a.Session())
		if meas.total < spec.ThresholdTokens {
			return res, nil
		}
	}
	if trigger == compaction.TriggerPressure && last == nil {
		return nil, nil
	}
	if trigger == compaction.TriggerPressure {
		return nil, fmt.Errorf("compaction still above threshold after %d compaction attempts (%d estimated tokens >= threshold %d)",
			e.cfg.CompactionRetries+1, meas.total, spec.ThresholdTokens)
	}
	return last, nil
}

// CompactNow forces one useful compaction on an idle agent (dsh
// compactNow; the Go port has no runMaintenance seam — idle-ness is
// checked directly and the compaction lock serializes transactions).
func (e *Engine) CompactNow(a agent.Agent, signal context.Context, sourceCommandID string) (*compaction.Result, error) {
	if signal != nil && signal.Err() != nil {
		return nil, &compaction.ManualCompactionError{Code: compaction.CodeCancelled, Err: fmt.Errorf("manual compaction was canceled: %w", signal.Err())}
	}
	if a.Status() != "idle" {
		return nil, &compaction.ManualCompactionError{Code: compaction.CodeBusy, Err: fmt.Errorf("manual compaction requires an idle agent with no waking queued work")}
	}
	meas := measure(a.Session())
	sel, err := selectCompactableRange(a.Session(), meas, 0)
	if err != nil {
		return nil, err
	}
	if sel == nil {
		return nil, nil
	}
	return e.compactRegionStandalone(a, sel, sourceCommandID, signal)
}

// CompactRegion forcibly compacts one inclusive positional span (dsh
// compactRegion; automatic path — must be enclosed in an open turn).
func (e *Engine) CompactRegion(start, end int64, a agent.Agent, signal context.Context) (*compaction.Result, error) {
	sel, err := validateRegion(a.Session(), start, end)
	if err != nil {
		return nil, err
	}
	return e.compactRegionTurn(a, sel, signal)
}

// compactRegionTurn runs the transaction with turn-owned markers.
func (e *Engine) compactRegionTurn(a agent.Agent, sel *selection, signal context.Context) (*compaction.Result, error) {
	return compactRegion(a.Session(), sel.start, sel.end, "turn", "", e.summarizeFor(a), nil, signal)
}

// compactRegionStandalone runs the manual transaction with standalone
// markers and the post-commit durability flush (session/flush).
func (e *Engine) compactRegionStandalone(a agent.Agent, sel *selection, sourceCommandID string, signal context.Context) (*compaction.Result, error) {
	checkpoint := func() error {
		return cordis.Parallel(e.ctx, session.FlushEvent, struct{}{})
	}
	return compactRegion(a.Session(), sel.start, sel.end, "standalone", sourceCommandID, e.summarizeFor(a), checkpoint, signal)
}

// summarizeFor binds the engine's llm.stream summarizer to one agent.
func (e *Engine) summarizeFor(a agent.Agent) summarizeFunc {
	return func(messages []llm.Message, system string, tools []llm.ToolSchema, sessID string, signal context.Context) (summaryResult, error) {
		provider, model, err := e.summarizeTarget(a)
		if err != nil {
			return summaryResult{}, err
		}
		instruction := llm.NewUserMessage(compaction.SummaryInstruction)
		msgs := append(append([]llm.Message(nil), messages...), instruction)
		// A summarized region keeps its images: over the route's request
		// image budget, offload the oldest occurrences of this summary
		// request only (dsh compaction/summary-error records a durable
		// decision inside the region; the region is replaced by the summary
		// anyway, so Go keeps the omission request-local).
		if n := llm.RequiredImageOffload(msgs, e.llmrt.MaxRequestImageBytes(provider, model)); n > 0 {
			msgs = llm.OffloadOldestInRequest(msgs, n)
		}
		opts := llm.GenerateOptions{
			Provider:  provider,
			Model:     model,
			Messages:  msgs,
			System:    system,
			Tools:     tools,
			MaxTokens: e.cfg.MaxTokens,
			SessionID: sessID,
			Signal:    signal,
			// Images and files in the region must resolve like in a turn
			// request; without a resolver every adapter rejected an image
			// block ("ResolveImage is nil"), failing compaction of any
			// region holding a read_image result or an attachment.
			ResolveImage:    e.resolveImage(),
			ResolveFilePath: e.resolveFilePath(),
		}
		asm := llm.NewBlockAssembler()
		var usage *llm.TokenUsage
		var finishReason string
		var finishFail *llm.LlmFailure
		if err := e.llmrt.Stream(e.ctx, opts, func(ch llm.StreamChunk) error {
			asm.Add(ch)
			switch ch.Type {
			case llm.ChunkUsage:
				usage = ch.Usage
			case llm.ChunkFinish:
				finishReason = ch.Reason
				finishFail = ch.Failure
			}
			return nil
		}); err != nil {
			return summaryResult{}, err
		}
		switch finishReason {
		case llm.FinishError, llm.FinishAborted:
			msg := "summarization failed"
			if finishFail != nil {
				msg = finishFail.Message
			}
			return summaryResult{}, fmt.Errorf("%s", msg)
		case llm.FinishMaxTokens:
			return summaryResult{}, fmt.Errorf("summarization truncated at the token cap (incomplete checkpoint)")
		}
		rawOutput := asm.Blocks()
		summary, err := compaction.SummaryText(rawOutput)
		if err != nil {
			return summaryResult{}, err
		}
		nonEmpty := false
		for _, b := range summary {
			if len(b.Text) > 0 && !allWhitespace(b.Text) {
				nonEmpty = true
				break
			}
		}
		if !nonEmpty {
			return summaryResult{}, fmt.Errorf("summarization produced no text summary content")
		}
		return summaryResult{
			summary:   summary,
			rawOutput: rawOutput,
			provider:  provider,
			model:     model,
			maxTokens: e.cfg.MaxTokens,
			usage:     usage,
		}, nil
	}
}

// resolveImage reads normalized image bytes from the mounted attachment
// store (the agent loop's resolver).
func (e *Engine) resolveImage() func(attachmentID string) ([]byte, string, error) {
	store := attachment.Provider(e.ctx)
	if store == nil {
		return nil
	}
	return func(id string) ([]byte, string, error) {
		raw, mime, err := store.ReadBytes(e.ctx.Std(), attachment.AttachmentRef{Kind: attachment.KindImage, ID: id})
		if err != nil {
			return nil, "", err
		}
		return raw, string(mime), nil
	}
}

// resolveFilePath maps a stored file to its read-only path.
func (e *Engine) resolveFilePath() func(attachmentID, name string, bytes int) (string, bool) {
	files := attachment.Files(attachment.Provider(e.ctx))
	if files == nil {
		return nil
	}
	return func(id, name string, bytes int) (string, bool) {
		path, err := files.FilePath(attachment.FileAttachmentRef{AttachmentID: id, Name: name, Bytes: int64(bytes)})
		return path, err == nil
	}
}

func allWhitespace(s string) bool {
	for _, r := range s {
		if r != ' ' && r != '\t' && r != '\n' && r != '\r' {
			return false
		}
	}
	return true
}

func init() { loader.Register("compaction-basic", Plugin()) }

// Plugin mounts the compaction service (dsh: BasicCompactionEngine extends
// CompactionEngine, static inject = ['llm','sessions']).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "compaction-basic",
		Inject: []string{"llm"},
		Apply: func(ctx *cordis.Context, config any) error {
			llmrt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
			if !ok {
				return fmt.Errorf("compaction-basic: llm service missing")
			}
			cfg, err := resolveConfig(asMap(config))
			if err != nil {
				return err
			}
			e := &Engine{ctx: ctx, llmrt: llmrt, cfg: cfg, warned: map[string]bool{}}
			_, err = ctx.Provide("compaction", e, nil)
			return err
		},
	}
}

func asMap(config any) map[string]any {
	if m, ok := config.(map[string]any); ok {
		return m
	}
	return nil
}
