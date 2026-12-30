// Package testmockserver hosts the JSON-RPC handler for the
// go-harness subagent-acp mock binary. The Behavior type implements
// the scripted agent-side behavior driven by MOCK_TEXT / MOCK_STOP /
// MOCK_HANG / MOCK_PERMISSION / MOCK_TOOL_KIND environment variables,
// matching dsh packages/subagent/subagent-acp/tests/mock-acp-server.ts
// behavior so the go-harness port exercises the same protocol surface.
//
// Why a sub-package: L1 tests can drive Behavior.Handle directly with
// synthetic frames, sub-millisecond per test. The cmd/mock-acp-server
// binary is the integration boundary that proves the real stdio
// transport + JSON-RPC framing works end-to-end.
//
// MOCK_HANG coverage: that branch blocks inside Handle until Cancel
// is called; only the subprocess integration test exercises it. L1
// tests cover the four non-blocking branches.
package testmockserver
