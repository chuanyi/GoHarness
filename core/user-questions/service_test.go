package userquestions_test

import (
	"context"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/user-questions"
)

func mountService(t *testing.T) (*cordis.Context, *userquestions.Service) {
	t.Helper()
	ctx := cordis.New()
	if _, err := ctx.Plugin(userquestions.Plugin(), nil); err != nil {
		t.Fatalf("mount user-questions: %v", err)
	}
	svc, _ := cordis.GetAs[*userquestions.Service](ctx, userquestions.ServiceName)
	return ctx, svc
}

func registerAnswerer(
	ctx *cordis.Context,
	answer func(*userquestions.AskUserQuestionRequest) *userquestions.AskUserQuestionAnswer,
) (func(), error) {
	return cordis.OnWaterfall(ctx, userquestions.RequestEvent,
		func(req *userquestions.AskUserQuestionRequest, next func() (*userquestions.AskUserQuestionAnswer, error)) (*userquestions.AskUserQuestionAnswer, error) {
			return answer(req), nil
		})
}

func TestAskForwardsRequestToAnswerer(t *testing.T) {
	ctx, svc := mountService(t)
	received := make(chan userquestions.AskUserQuestionRequest, 1)
	dispose, err := registerAnswerer(ctx, func(req *userquestions.AskUserQuestionRequest) *userquestions.AskUserQuestionAnswer {
		received <- *req
		return &userquestions.AskUserQuestionAnswer{
			Answers: []userquestions.AskUserQuestionAnswerItem{
				{ID: "q1", Selected: []string{"yes"}},
			},
		}
	})
	if err != nil {
		t.Fatalf("register answerer: %v", err)
	}
	defer dispose()

	got, err := svc.Ask(userquestions.AskUserQuestionRequest{
		Questions: []userquestions.AskUserQuestionItem{
			{ID: "q1", Question: "Proceed?", Options: []userquestions.AskUserQuestionOption{{Label: "yes"}}},
		},
	})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if got == nil || len(got.Answers) != 1 || got.Answers[0].ID != "q1" {
		t.Fatalf("unexpected answer: %+v", got)
	}
	select {
	case r := <-received:
		if len(r.Questions) != 1 || r.Questions[0].ID != "q1" {
			t.Fatalf("answerer saw wrong questions: %+v", r.Questions)
		}
	case <-time.After(time.Second):
		t.Fatal("answerer not called")
	}
}

func TestAskFailsWithNoProvider(t *testing.T) {
	_, svc := mountService(t)
	_, err := svc.Ask(userquestions.AskUserQuestionRequest{
		Questions: []userquestions.AskUserQuestionItem{{ID: "q1", Question: "Proceed?"}},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	var uqe *userquestions.UserQuestionError
	if !errAs(err, &uqe) || uqe.Code != userquestions.ErrCodeNoProvider {
		t.Fatalf("want NO_PROVIDER, got %v", err)
	}
}

func TestAskRejectsEmptyQuestions(t *testing.T) {
	_, svc := mountService(t)
	_, err := svc.Ask(userquestions.AskUserQuestionRequest{Questions: nil})
	var uqe *userquestions.UserQuestionError
	if !errAs(err, &uqe) || uqe.Code != userquestions.ErrCodeEmptyQuestions {
		t.Fatalf("want EMPTY_QUESTIONS, got %v", err)
	}
}

func TestAskRespectsAbortedSignal(t *testing.T) {
	_, svc := mountService(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := svc.Ask(userquestions.AskUserQuestionRequest{
		Questions: []userquestions.AskUserQuestionItem{{ID: "q1", Question: "Proceed?"}},
		Signal:    ctx,
	})
	var uqe *userquestions.UserQuestionError
	if !errAs(err, &uqe) || uqe.Code != userquestions.ErrCodeAskAborted {
		t.Fatalf("want ASK_ABORTED, got %v", err)
	}
}

func TestAskRejectsIntentWithoutApproveOption(t *testing.T) {
	_, svc := mountService(t)
	_, err := svc.Ask(userquestions.AskUserQuestionRequest{
		Questions: []userquestions.AskUserQuestionItem{{
			ID: "review", Question: "Approve?", Detail: "the plan",
			Options: []userquestions.AskUserQuestionOption{{Label: "no"}},
			Intent:  &userquestions.AskUserQuestionIntent{Kind: "plan-review", Approve: "Approve"},
		}},
	})
	var uqe *userquestions.UserQuestionError
	if !errAs(err, &uqe) || uqe.Code != userquestions.ErrCodeBadIntent {
		t.Fatalf("want BAD_INTENT, got %v", err)
	}
}

func TestAskRejectsIntentWithoutDetail(t *testing.T) {
	_, svc := mountService(t)
	_, err := svc.Ask(userquestions.AskUserQuestionRequest{
		Questions: []userquestions.AskUserQuestionItem{{
			ID: "review", Question: "Approve?",
			Options: []userquestions.AskUserQuestionOption{{Label: "Approve"}},
			Intent:  &userquestions.AskUserQuestionIntent{Kind: "plan-review", Approve: "Approve"},
		}},
	})
	var uqe *userquestions.UserQuestionError
	if !errAs(err, &uqe) || uqe.Code != userquestions.ErrCodeBadIntent {
		t.Fatalf("want BAD_INTENT, got %v", err)
	}
}

func errAs(err error, target any) bool {
	if err == nil {
		return false
	}
	if uqe, ok := err.(*userquestions.UserQuestionError); ok {
		if p, ok := target.(**userquestions.UserQuestionError); ok {
			*p = uqe
			return true
		}
	}
	return false
}
