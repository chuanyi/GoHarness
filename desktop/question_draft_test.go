package main

import (
	"go-harness/tui/client"
	"testing"
)

func TestQuestionDraftLifetime(t *testing.T) {
	var asks []*client.Ask
	for i, id := range []string{"A", "A", "A", "B"} {
		q := client.Question{ID: "same"}
		if i == 2 {
			q.Intent = &client.QuestionIntent{Kind: "plan-review", Approve: "OK"}
		}
		asks = append(asks, &client.Ask{EventID: string(rune('a' + i)), AgentID: id, Questions: []client.Question{q}})
	}
	a := &desktop{store: &client.Store{Asks: asks}}
	for _, ask := range asks {
		a.focusID = ask.AgentID
		d := a.draftForAsk(ask)
		if *d.custom["same"] != "" || len(d.choices) != 0 {
			t.Fatal("leaked edit")
		}
		*d.custom["same"] = "反馈" + ask.EventID
		if ask.Questions[0].Intent == nil {
			d.choices["same"] = []string{ask.EventID}
		}
	}
	// A failed answer leaves the request pending.
	a.pruneQuestionDrafts()
	for _, ask := range asks {
		d := a.draftForAsk(ask)
		if *d.custom["same"] != "反馈"+ask.EventID || (ask.Questions[0].Intent == nil && d.choices["same"][0] != ask.EventID) {
			t.Fatal("lost edit")
		}
	}
	a.store.Asks = asks[1:]
	a.pruneQuestionDrafts()
	if len(a.questionDrafts) != 3 || a.questionDrafts[asks[0]] != nil {
		t.Fatal("resolved draft retained")
	}
	a.store.Asks = nil
	a.pruneQuestionDrafts()
	if len(a.questionDrafts) != 0 {
		t.Fatal("canceled drafts retained")
	}
}
