// Package userquestions is the Go port of @deepseek-ai/dsh-user-questions:
// the UI-backed human-question seam (`ctx.userQuestions.ask(...)`).
//
// The service publishes pending questions on a session-scoped waterfall and
// waits for the registered answerer(s) to settle. The model-facing tool
// (interaction/tool-ask-user, future work) and the plan-review exit tool
// (`exit_plan_mode` in interaction/exit-plan-mode) are the two consumers.
//
// Wire shape mirrors dsh `AskUserQuestionRequestEvent` + `AskUserQuestionAnswer`
// (the `kind:'question'` push frame is a session/event-kind distinction made
// by the host's session-controller wire bridge; the `userQuestions.answer`
// RPC accepts the same `AskUserQuestionAnswer`).
package userquestions

import (
	"context"

	"gocordis/cordis"
)

// AskUserQuestionOption is one selectable answer offered to the user
// (dsh AskUserQuestionOption).
type AskUserQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// AskUserQuestionIntent declares a presentation intent for a question that
// is a known kind of decision. Capable UIs may render it as such instead
// of the generic option list. The answer encoding is identical either way
// — an intent changes presentation only, never the protocol.
type AskUserQuestionIntent struct {
	// Kind discriminates known intents. Today: "plan-review".
	Kind string `json:"kind"`
	// Approve is the option label that approves the decision. Every other
	// option declines. An `approve` naming no option of its own question
	// is rejected at ask().
	Approve string `json:"approve"`
}

// AskUserQuestionItem is one question in a user-questions request.
type AskUserQuestionItem struct {
	ID          string                  `json:"id"`
	Question    string                  `json:"question"`
	Detail      string                  `json:"detail,omitempty"`
	Header      string                  `json:"header,omitempty"`
	Options     []AskUserQuestionOption `json:"options,omitempty"`
	MultiSelect bool                    `json:"multiSelect,omitempty"`
	Intent      *AskUserQuestionIntent  `json:"intent,omitempty"`
}

// AskUserQuestionAnswerItem is the answer to one question.
type AskUserQuestionAnswerItem struct {
	ID       string   `json:"id"`
	Selected []string `json:"selected"`
	Custom   string   `json:"custom,omitempty"`
}

// AskUserQuestionAnswer is the human's structured answer (dsh
// AskUserQuestionAnswer).
type AskUserQuestionAnswer struct {
	Answers []AskUserQuestionAnswerItem `json:"answers"`
	resolve func() (*AskUserQuestionAnswer, error)
}

// DeferredAnswer lets an answerer return a pending response from the
// waterfall. The service resolves it after Cordis has released its scheduler.
func DeferredAnswer(resolve func() (*AskUserQuestionAnswer, error)) *AskUserQuestionAnswer {
	return &AskUserQuestionAnswer{resolve: resolve}
}

// AskUserQuestionRequest is the ask() payload (dsh AskUserQuestionRequest).
type AskUserQuestionRequest struct {
	Questions []AskUserQuestionItem `json:"questions"`
	// AgentID is the agent identity projected to the corresponding client
	// context in transit. Empty when no agent owns the ask.
	AgentID string `json:"agent,omitempty"`
	// Signal is the cancellation lifetime of the pending request. When
	// aborted, the ask() rejects with UserQuestionError code=ASK_ABORTED.
	Signal context.Context `json:"-"`
}

// RequestEvent is the waterfall event published on user-questions/request
// (dsh Events 'user-questions/request'). Listeners consume via
// cordis.Waterfall on this event.
var RequestEvent = cordis.NewWaterfallEvent[*AskUserQuestionRequest, *AskUserQuestionAnswer]("user-questions/request")

// HasApproveLabel reports whether one of question.Options carries the
// given label exactly.
func HasApproveLabel(question AskUserQuestionItem, approve string) bool {
	for _, opt := range question.Options {
		if opt.Label == approve {
			return true
		}
	}
	return false
}

// FindAnswer returns the answer item for one question id, or nil.
func FindAnswer(answer AskUserQuestionAnswer, id string) *AskUserQuestionAnswerItem {
	for i := range answer.Answers {
		if answer.Answers[i].ID == id {
			return &answer.Answers[i]
		}
	}
	return nil
}
