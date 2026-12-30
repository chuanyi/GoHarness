# go-harness snapshot corpus

Phase C.1 fixture set (docs/testing.md §3.2).

## Layout

```
snapshots/
├── README.md                              # this file
├── session-cancel/                        # cancel-mid-stream scenario
│   ├── snapshot.yml
│   ├── session.v1.jsonl
│   ├── stdout.expected.jsonl
│   ├── system-prompt.expected.md
│   ├── tool-schemas.expected.json
│   └── replay.override.json
├── session-multi-step/                    # tool-call → tool-result → final
│   └── ...
└── session-model-switch/                  # change header mid-session
    └── ...
```

Every scenario directory owns a `snapshot.yml` manifest + the canonical
sidecars. Field names match dsh `packages/test-support/session-snapshot`
(`name`, `profile`, `recorded`, `hasModelTurn`, `pinsHeader`,
`expectedHeaderChanges`, `expectedPromptChanges`) so Phase E tooling can
share parsing with dsh if it ever needs to.

## Recording discipline

Fixtures are recorded once and committed. Re-recording requires an
explicit `RECORD=1` opt-in so the suite never silently drifts. The
current fixtures are **authored canonical traces** (minimal canonical
JSONL that matches the wire shape, written by hand to lock the
contract); a future Phase D step swaps them for **recorded** traces
driven by `RECORD=1` against a real session-controller boot.

To re-record (developer-only):

```bash
RECORD=1 go test ./core/testkit/... -run TestSnapshot_Record
```

Default CI runs only the structural replay tests
(`TestSnapshot_*` in `core/testkit/snapshot_replay_test.go`), which
verify every fixture is parseable, has the right structural
properties (session header first, `system/message` before
`request/header`, stdout frame shape), and matches the sidecar
manifest.

## Scenarios — what each one locks

| Scenario | Locks |
|---|---|
| `session-cancel` | turn-end kind=aborted path; the ScriptedAdapter.HangAfter cancel-mid-stream branch; the projection baseline that surfaces `assistantStream.baseline` on cancel. |
| `session-multi-step` | tool-call → tool-result → final-text loop; the `todo` tool's whole-list replace (dsh parity: a single `todo_write` tool, no per-add / per-list split). |
| `session-model-switch` | mid-session `request/header` change; the projection baseline that re-emits `modelSelection`; the `expectedHeaderChanges: 1` invariant. |

## Not here (deferred)

- `session-subagent-spawn` — uses the in-process subagent provider; the
  spawn → settle wire path needs additional fixtures. Deferred to
  Phase D per the user's "in-process provider 可能阻塞" guidance.
- `interaction/tool-workflow` + `interaction/command-goal` + `core/compaction`
  — these are the Phase B-deferred packages.
  Their snapshot fixtures land with the package-level L1 work in
  Phase D.
