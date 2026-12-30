// Package testkit is the in-process test harness for go-harness (Phase C
// of the test plan; see docs/testing.md §3.1). It is the Go analog of
// dsh packages/test-support/agent-loop-testkit (mountAgentLoopTestHarness)
// and packages/test-support/session-snapshot (runScenario).
//
// # What this package is
//
// testkit mounts the real core/agent-loop plugin stack on a freshly built
// cordis.Context, swaps the LLM adapter for a deterministic ScriptedAdapter,
// and exposes:
//
//   - Boot(t, opts...) returns *Harness which owns the cordis.Context, the
//     adapter, and (when requested) the gateway Hub with an InMemoryTransport
//     attached. Tests drive the loop via ctx or the harness's gateway helpers
//     — never by inventing a fake plugin tree.
//   - ScriptedAdapter (llm.go) plays a per-call deterministic turn list:
//     textTurn / toolTurn / errorTurn / hang-after-N-chunks. Every fixture
//     is built on the real llm.StreamChunk protocol, so a regression in the
//     assembler surfaces here, not in production.
//   - InMemoryTransport (transport.go) is a frame recorder that hooks into
//     the real gateway.Hub via SetTestRecorder — it never constructs a
//     second gateway. The cross-wire bytes are byte-identical to what a
//     real browser would receive, so a wire-shape regression surfaces at
//     unit-test time.
//   - SnapshotDir (snapshot.go) writes / reads a Phase C.1 snapshot fixture
//     (session.v1.jsonl + stdout.expected.jsonl + snapshot.yml) so a test
//     can record once and replay deterministically.
//
// # What this package is NOT
//
// testkit MUST NOT bypass the wire-name conventions enforced by
// gateway.RegisterTyped[T] and gateway.RegisterTypedStream[T]
// (see docs/testing.md §4 for the boundary infrastructure this builds on). In particular:
//
//   - Do not register RPCs with the bare gateway.Register(name, fn) form
//     when an option to register via RegisterTyped[T] exists — bare-Register
//     callers are not introspected, and the wire-diff gate will report
//     `parameters: []` for them.
//   - Do not introduce alternate JSON-tag schemes for test-only structs.
//     The testkit fixtures use the same canonical field names that go to
//     the wire; if a snapshot fixture diverges, the wire-diff gate is the
//     signal that something leaked.
//   - Do not invent a "mock remote" type. The cross-wire recorder sits
//     inside the real gateway.Hub, so the wire bytes are the real bytes —
//     if you need to assert a wire-shape invariant, assert against the
//     recorded frame, not against a synthetic struct.
//
// # Boot discipline
//
// Boot is the canonical entry — it mirrors dsh's
// `mountAgentLoopTestHarness` (packages/test-support/agent-loop-testkit/src/harness.ts).
// Tests that need a different plugin set should compose PluginMounts via
// WithPlugins(...) rather than re-mounting by hand; that keeps the
// LLM-registration step idempotent across tests.
package testkit
