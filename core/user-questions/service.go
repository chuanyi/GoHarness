package userquestions

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"
)

// PluginName is the cordis plugin name.
const PluginName = "user-questions"

// ServiceName is the cordis service key (dsh ctx.userQuestions).
const ServiceName = "userQuestions"

// ErrorCode values for UserQuestionError (dsh error taxonomy).
const (
	ErrCodeAskAborted     = "ASK_ABORTED"
	ErrCodeAskCancelled   = "ASK_CANCELLED" //nolint:misspell
	ErrCodeNoProvider     = "NO_PROVIDER"
	ErrCodeEmptyQuestions = "EMPTY_QUESTIONS"
	ErrCodeBadIntent      = "BAD_INTENT"
)

// UserQuestionError is the typed error returned by ask() (dsh
// UserQuestionError). Code is one of the ErrCode* constants.
type UserQuestionError struct {
	Code    string
	Message string
	Cause   error
}

// Error implements the error interface.
func (e *UserQuestionError) Error() string {
	if e.Cause != nil {
		return "user-questions/" + e.Code + ": " + e.Message + ": " + e.Cause.Error()
	}
	return "user-questions/" + e.Code + ": " + e.Message
}

// Unwrap exposes the inner error so errors.Is / errors.As can traverse.
func (e *UserQuestionError) Unwrap() error { return e.Cause }

// Service is the ctx service "userQuestions" (dsh UserQuestionService).
type Service struct {
	ctx *cordis.Context
}

// NewService creates a service bound to ctx.
func NewService(ctx *cordis.Context) *Service {
	return &Service{ctx: ctx}
}

// Ask posts a question set to the answerer waterfall and waits for the
// human answer. Mirrors dsh UserQuestionService.ask() — see
// packages/interaction/user-questions/src/index.ts:86 for the full
// contract.
func (s *Service) Ask(req AskUserQuestionRequest) (*AskUserQuestionAnswer, error) {
	// 1. AbortSignal check.
	if req.Signal != nil {
		select {
		case <-req.Signal.Done():
			return nil, &UserQuestionError{
				Code:    ErrCodeAskAborted,
				Message: "ask_user_question was aborted before the user answered",
				Cause:   req.Signal.Err(),
			}
		default:
		}
	}

	// 2. Empty questions check.
	if len(req.Questions) == 0 {
		return nil, &UserQuestionError{
			Code:    ErrCodeEmptyQuestions,
			Message: "ask_user_question requires at least one question",
		}
	}

	// 3. Validate presentation intents.
	for _, q := range req.Questions {
		intent := q.Intent
		if intent == nil {
			continue
		}
		if !HasApproveLabel(q, intent.Approve) {
			return nil, &UserQuestionError{
				Code: ErrCodeBadIntent,
				Message: fmt.Sprintf(
					"question %q declares intent %q whose approve label %q names none of its options",
					q.ID, intent.Kind, intent.Approve),
			}
		}
		if q.Detail == "" {
			return nil, &UserQuestionError{
				Code: ErrCodeBadIntent,
				Message: fmt.Sprintf(
					"question %q declares intent %q without the detail it reviews",
					q.ID, intent.Kind),
			}
		}
	}

	// 4. Dispatch via the waterfall. A no-op fallback rejects with
	// NO_PROVIDER — exactly one of the listeners must settle with an
	// answer, or the fallback's rejection surfaces.
	noProvider := func() (*AskUserQuestionAnswer, error) {
		return nil, &UserQuestionError{
			Code:    ErrCodeNoProvider,
			Message: "no user-questions answerer accepted the request",
		}
	}

	answer, err := cordis.Waterfall(s.ctx, RequestEvent, &req, noProvider)
	if err == nil && answer != nil && answer.resolve != nil {
		answer, err = answer.resolve()
	}
	if err != nil {
		// Map any aborted-signal throw into ASK_ABORTED so callers can
		// distinguish it from domain errors.
		if req.Signal != nil {
			select {
			case <-req.Signal.Done():
				return nil, &UserQuestionError{
					Code:    ErrCodeAskAborted,
					Message: "ask_user_question was aborted before the user answered",
					Cause:   req.Signal.Err(),
				}
			default:
			}
		}
		return nil, err
	}
	if answer == nil {
		return nil, &UserQuestionError{
			Code:    ErrCodeNoProvider,
			Message: "no user-questions answerer accepted the request",
		}
	}
	return answer, nil
}

// Plugin wires the service into the cordis context.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide(ServiceName, NewService(ctx), nil)
			return err
		},
	}
}

func init() { loader.Register(PluginName, Plugin()) }
