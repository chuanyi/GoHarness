package client_test

import (
	"testing"
)

func TestStoreRemindersModelsGoalJobs(t *testing.T) {
	s := attachedStore(t, t.TempDir())

	s.Prompt(`mocktool schedule_create {"title":"喝水","prompt":"记得喝水","every_seconds":3600}`)
	pump(t, s, "reminder listed", func() bool {
		return len(s.Reminders) == 1 && s.Reminders[0].Title == "喝水" && !s.Conv.Running
	})
	s.DeleteReminder(s.Reminders[0].ID)
	pump(t, s, "reminder deleted", func() bool { return len(s.Reminders) == 0 })

	var loaded bool
	s.LoadModels(func(err error) { loaded = err == nil })
	pump(t, s, "models", func() bool { return loaded && len(s.Models) > 0 })
	s.SelectModel("mock", "mock-vision")
	pump(t, s, "model switched", func() bool { return s.Conv.Model.Model == "mock-vision" })

	s.Prompt(`mocktool subagent_fork {"description":"bg task","prompt":"后台","run_in_background":true}`)
	pump(t, s, "background job row", func() bool {
		for _, j := range s.Jobs {
			if j.Label != "" {
				return true
			}
		}
		return false
	})

	s.Execute("/goal 把测试跑绿")
	pump(t, s, "goal projection", func() bool {
		return s.Conv.Goal.Goal != nil && s.Conv.Goal.Goal.Objective == "把测试跑绿"
	})
	if ref := s.Conv.Goal.Goal.Ref; ref.ID == "" || ref.Revision < 1 {
		t.Fatalf("goal projection lacks mutation ref: %+v", ref)
	}
}
