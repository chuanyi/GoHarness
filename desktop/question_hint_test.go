package main

import (
	"go-harness/tui/client"
	"testing"
)

func TestQuestionOptionHint(t *testing.T) {
	const label = "核对发布报告后再继续"
	for _, test := range []struct{ description, want string }{
		{"", label}, {label, label}, {"仅预览", label + "\n仅预览"},
	} {
		if got := questionOptionHint(client.QuestionOption{Label: label, Description: test.description}); got != test.want {
			t.Errorf("got %q want %q", got, test.want)
		}
	}
}
