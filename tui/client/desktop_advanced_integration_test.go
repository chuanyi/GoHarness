package client_test

import (
	"errors"
	"strings"
	"testing"

	"go-harness/core/schedule"
	"go-harness/tui/client"
)

func TestAttachChildReplacesParentAndChecksAddress(t *testing.T) {
	s := attachedStore(t, t.TempDir())
	s.SkipChildFollow = true
	parent := s.Conv.ID
	s.Prompt(`mocktool subagent {"description":"desktop child","prompt":"child-only text"}`)
	pump(t, s, "parent finished and child catalog recorded", func() bool {
		return len(s.Conv.Children) == 1 && !s.Conv.Running
	})
	child := s.Conv.Children[0]
	if s.Child(child.ID) != nil {
		t.Fatal("attaching the parent should not follow the child")
	}
	if err := s.AttachChild("wrong-parent", child); err != nil {
		t.Fatal(err)
	}
	pump(t, s, "invalid parent refused", func() bool { return s.FollowError != nil })
	if err := s.AttachChild(parent, child); err != nil {
		t.Fatal(err)
	}
	pump(t, s, "child-only transcript", func() bool {
		_, _, last := s.Conv.Stats()
		return s.Conv.Header.ID == child.ID && strings.Contains(last, "我收到了：child-only text")
	})
	if err := s.Attach(parent); err != nil {
		t.Fatal(err)
	}
	pump(t, s, "parent restored", func() bool {
		return s.Conv.Header.ID == parent && len(s.Conv.Children) == 1
	})
}

func TestScheduleCreateValidatesSessionAndPublishesRecord(t *testing.T) {
	s := attachedStore(t, t.TempDir())
	req := map[string]any{"sessionId": "missing-session", "title": "build check", "prompt": "check the build", "every_seconds": 3600}
	var remote *client.RemoteError
	if err := s.Transport().Call("schedule/create", req, nil); !errors.As(err, &remote) || remote.Code != "session/not-found" {
		t.Fatalf("invalid session: %v", err)
	}
	req["sessionId"] = s.Conv.ID
	req["after_seconds"] = 3600
	if err := s.Transport().Call("schedule/create", req, nil); !errors.As(err, &remote) || remote.Code != schedule.CodeInvalidSelector {
		t.Fatalf("multiple selectors: %v", err)
	}
	delete(req, "after_seconds")
	var record schedule.ScheduleRecord
	if err := s.Transport().Call("schedule/create", req, &record); err != nil {
		t.Fatal(err)
	}
	pump(t, s, "created reminder projected", func() bool {
		return len(s.Reminders) == 1 && s.Reminders[0].ID == string(record.ID)
	})
	s.DeleteReminder(string(record.ID))
	pump(t, s, "reminder deleted", func() bool { return len(s.Reminders) == 0 })
}
