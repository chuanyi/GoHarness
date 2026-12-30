package main

import (
	"context"
	"errors"
	"go-harness/tui/client"
	"strings"
	"testing"
)

func TestSubmissionFailure(t *testing.T) {
	for _, tc := range []struct {
		err               error
		prepared, unknown bool
	}{
		{context.DeadlineExceeded, false, false},
		{context.DeadlineExceeded, true, true},
		{errors.New("decode response"), true, true},
		{&client.RemoteError{Code: "session/attachment-invalid"}, true, false},
	} {
		got := submissionFailure(tc.err, tc.prepared)
		if strings.Contains(got, "未确认") != tc.unknown || !strings.Contains(got, tc.err.Error()) {
			t.Errorf("unexpected feedback %q", got)
		}
	}
}
