# Testing GoHarness on Windows

Use Go 1.27.3, Git for Windows and PowerShell 7. Start from a clean project without inherited provider keys, dotenv files or private configuration. Use disposable user and temp directories for end-to-end tests. The checks below use local fixtures. Public module downloads and optional native libraries can require network access.

```powershell
$env:GOWORK = 'off'
$env:GOHARNESS_HOME = Join-Path $env:TEMP ([guid]::NewGuid())
./scripts/verify.ps1 -Stage Root
./scripts/verify.ps1 -Stage Desktop
./scripts/verify.ps1 -Stage Dependencies
./scripts/verify.ps1 -Stage Portable
./scripts/verify.ps1 -Stage Lint
```

- **Root** and **Desktop** run vet, build packages and run full tests in the root and Desktop modules. Run each independently with `go test -count=1 -p=1 ./...` from its directory. Put Git Bash ahead of system Bash on PATH when running by hand. In PowerShell with a standard installation use `$env:PATH = "C:\Program Files\Git\bin;$env:PATH"`.
- **Dependencies** tests gocordis, Go TUI and selected MyGo packages (root, i18n, UI, editor, Markdown and terminal). Terminal tests may fetch libghostty-vt. Shell-specific cases depend on platform.
- **Portable** builds both Windows executables in a fresh temporary folder, checks YAML and preset hashes and exercises the packaged CLI through ACP. For an interactive smoke test follow [getting started](getting-started.md). Check native input, session replay, a file read, a rejected edit and the diff view with synthetic data.
- **Lint** needs a Git checkout and [the pinned linter](development.md). Pass -Base with a commit SHA for incremental checks. Without a base (including all-zero push SHAs) every finding from full lint fails the stage. Each stage fails on command errors.

## ACP integration and mock providers

Run `go test -count=1 ./acp` without short mode. The focused test builds a real CLI, loads a temporary configuration with `mock/mock-1`, validates JSON-RPC, kills the agent during an approval, restarts, loads history, continues the conversation and verifies interrupted tool results in the session log.

```powershell
go test -count=1 ./acp -run '^TestBinaryNewPromptRestartLoad$'
# Also exercise an existing candidate from the build guide
$cli = (Resolve-Path ./build/preview/GoHarness/go-harness.exe).Path
go test -count=1 ./acp -run '^TestBinaryNewPromptRestartLoad$' -args -acp-cli $cli
```

Use [the ACP fixtures](../acp/server_test.go) for an offline plugin tree, [llm-mock](../llm/llm-mock) for scripted replies and a loopback HTTP server for provider wire tests. Do not send real keys. A disconnected peer can indicate an early process exit. Inspect the PID, exit status, stderr and local protection events before attributing the cause.

## Extended framework regression

From `internal-deps/mygo` run `go test -count=1 ./...` separately in a disposable environment. This includes installer and cross-build tests, system font expectations and generated API comparisons. Prepare the corresponding SDKs, compilers, fonts and interactive graphics environment. Investigate mismatches before regenerating any tables. Record failures separately from the application gates.

修改 API 时在 host/typert 下验证请求字段、响应、事件和错误封装。用 go test ./acp 验证 stdio 协议与重启恢复，详见 [ACP](acp.md)。原生端验证见 [Desktop](../desktop/README.md)。

## Go 单测与 testkit

### `core/testkit`

dsh `test-support/agent-loop-testkit` 的 Go 对应物：

- `llm.go`：`ScriptedAdapter`，按脚本吐 `StreamChunk`，`HangAfter` 用于测中途 abort。
- `transport.go`：`InMemoryTransport`，WS 字节级对接，不走真网络。
- `harness.go`：`Boot(t, opts...)` 装配核心插件 + 测试替身，返回 `*Harness`。
- `snapshot.go`：快照语料的加载与回放（§3.2）。

`core/mcp-client/testmockserver` 是 MCP 客户端的进程内 mock server。

### 会话快照（`snapshots/`）

每个场景目录一份 `snapshot.yml` + canonical 侧车文件（`session.v1.jsonl`、
`stdout.expected.jsonl`、`system-prompt.expected.md`、`tool-schemas.expected.json`、
`replay.override.json` 允许的差异如时间戳 / request id）。字段名与 dsh
`packages/test-support/session-snapshot` 一致。现有场景：`session-cancel`、
`session-multi-step`、`session-model-switch`。录制纪律见 `snapshots/README.md`。
