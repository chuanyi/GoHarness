package main

import "testing"

func TestApprovalScope(t *testing.T) {
	for tool, want := range map[string]string{
		"permission_preset": "更改该会话权限，重启后仍生效",
		"write":             "授权仅用于这次工具请求",
		"bash":              "授权仅用于这次工具请求",
	} {
		if got := approvalScope(tool); got != want {
			t.Errorf("%s: %q, want %q", tool, got, want)
		}
	}
}
