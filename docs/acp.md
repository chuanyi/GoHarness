# GoHarness ACP agent

[首次使用](getting-started.md) · [Windows 构建](building.md) · [测试](testing.md)

统一包内的 go-harness.exe acp 使用同目录的 cordis.acp.yml 和共享 cordis.yml。请先退出使用同一数据目录的桌面版或 TUI。

go-harness 的第四个用户面：按 [Agent Client Protocol](https://agentclientprotocol.com)（ACP v1，stdio 上逐行 JSON-RPC）
当 agent，让编辑器或 go-tagd daemon 的通用 `acp` 运行时把它当成和 claude / codex 并列的一种 agent。
代码在 `acp/`（插件 `acp-server`，包 `acphost`），配置 `cordis.acp.yml`，SDK 是 `github.com/coder/acp-go-sdk v0.13.5`。

```bash
go-harness acp                               # 默认只找 EXE 同目录的 cordis.acp.yml
go-harness -config /abs/cordis.acp.yml acp   # 优先于 GOHARNESS_CONFIG，显式相对路径以 cwd 为准
go run ./cmd/go-harness -config cordis.acp.yml acp
```

- **stdout 只有协议消息**：`runACP` 在 boot 之前留下真正的 stdout 给协议，再把 `os.Stdout` 指到 stderr（插件里漏网的 `fmt.Print*`
  不会弄脏协议流）；日志（slog 默认）本来就在 stderr。e2e 测试逐行校验 stdout 都是 JSON-RPC。
- **一个进程一个客户端连接**；stdin 关闭即退出（会话已持久化在 `$GOHARNESS_HOME/sessions`）。
- **插件树**：`cordis.acp.yml` include `cordis.yml`，webserver 改为 `127.0.0.1:0`（typert gateway 硬依赖 `webServer` 服务，
  不能整个关掉；仅绑定本机回环地址，端口由系统分配）、关掉 frontend-static，追加 `acp-server`。
- **只走 typert wire**（同 TUI，`tui/client` 的 InProc 传输），绕开 wire 的只有两处：每会话系统提示词（`systemPrompt`
  动态 section `acp:client`）与客户端给的 MCP 服务器（`core/mcp-client.Mount`，工具 `VisibleTo` 只对点名它的会话可见）。

## 协议映射

| ACP | go-harness |
|---|---|
| `initialize` | `loadSession: true`、`mcpCapabilities.http: true`、`promptCapabilities.embeddedContext: true`；无鉴权方法；`agentInfo.name = go-harness` |
| `session/new {cwd, mcpServers, _meta}` | 会话 id `session-<uuid>`；先挂 MCP、登记系统提示词，再 `session.create {sessionId, cwd}`；`_meta.model` → `session.selectModel`；插件配置 `permissionPreset` → `/permission <preset>`；打开 `session/follow`，等首个 snapshot 再返回 |
| `session/load {sessionId, cwd, mcpServers, _meta}` | `session.history` 判存在（不存在 → invalid params）；同 new 的挂载步骤（含权限预设）；首个 snapshot 的记录按 `user_message_chunk`（仅 `source.kind == user`）/ `agent_message_chunk` 回放后才返回 |
| `session/prompt` | `session.prompt {sessionId, requestId: acp-N, content}`；以 `user/message.source.rpcId == requestId` 认领这一回合，之后的事件转成 `session/update`，`turn/end` 结束：`completed` → `end_turn`、`aborted` → `cancelled`、`max-tokens` → `max_tokens`、`error` → JSON-RPC 错误（message = 失败原因）；同一会话并发 prompt 回 invalid request |
| `session/cancel` | `session.cancel`；挂起的 `request_permission` 一并结束（客户端答 cancelled）；prompt 等真正的 `turn/end`（最多 15s）再答 `cancelled`，下一个 prompt 不会撞上"仍在运行" |
| harness `approval/request`（waterfall ask） | 先等该 callId 的工具调用经 follow 流到达（ask 走 `$events`，可能抢在前面；最多 3s），再发 `session/request_permission`：`toolCall` = 该 callId 的工具（`title` 与 `_meta.toolName` 为工具名，`rawInput` 为参数，`kind` 按名字归类），选项 `allow`（allow_once）/ `reject`（reject_once）；选中 allow → `allowed-once`，reject → `rejected`，取消 / 出错 → `cancelled` |
| harness `user-questions/request` | ACP 没有提问 UI：每个问题以固定文字作答（"自己决定，或在回复里问"） |

`session/update` 的来源（只在本 prompt 认领之后）：

| harness 事件 | session/update |
|---|---|
| `assistant/message` 的 reasoning 块 | `agent_thought_chunk`（整块，不推 token 级增量） |
| `assistant/message` 的 text 块 | `agent_message_chunk`（整块） |
| `assistant/message` 的 tool-call 块 / `tool/call` | `tool_call`（pending / in_progress，`_meta.toolName`，MCP 工具名是 `mcp__<server>__<tool>`）+ `tool_call_update in_progress` |
| `tool/result` | `tool_call_update completed / failed`，content 为结果文本（截 4000 字节） |
| `todo/write` | `plan`（content / status，priority 固定 medium） |

## `_meta` 约定（session/new 与 session/load 都读）

| 键 | 类型 | 含义 |
|---|---|---|
| `systemPrompt` | string，或 `{append: string}`（claude-code-acp 的写法） | 追加到 harness 系统提示词末尾的一个 section（`acp:client`），只对这个会话生效；不落会话日志，所以 `session/load` 要再传一次 |
| `model` | `"provider/model"` 或裸 model id | `session.selectModel`；裸 id 在 `session.models` 里找 provider，找不到 → session/new 失败 |
| `reasoningEffort` | string | 随 `model` 一起传给 `session.selectModel` |

## 权限

`cordis.acp.yml` 的 `acp-server.permissionPreset` 在 session/new 和 session/load 时都执行 `/permission <preset>`（ACP 没有客户端可用的模式切换，以配置为准）：

- 默认 `danger-full-access`：不审批，`session/request_permission` 不会出现（隔离交给 ACP 客户端，如 tagd 给每个 agent 的工作目录）。
- `workspace-write`：bash 等工具经 `session/request_permission` 问客户端（tagd `approvals: ask` 时变成审批卡）。注意终端工具（`terminal_*`）不走审批。
- 留空：宿主默认（`settings.yaml` 的 `permission.defaultPreset`）。

## MCP 服务器

- 支持 `http`（streamable HTTP，headers 原样带上）与 `stdio`（command / args / env）；`sse` 拒绝（未声明）。
- 工具注册在全局工具运行时，所以**同名服务器一个进程只挂一份**：配置相同的会话共享（工具对这些会话可见），同名不同配置 → 新会话的配置替换旧的
  （典型：token 轮换），旧会话从此看不到它。服务器的 instructions 只进可见会话的系统提示词。
- 初次连接最多等 30s，失败则 session/new 失败（客户端拿到错误，不会建一个缺工具的会话）。
- 会话的 MCP 只存在这个进程里：`session/load` 用请求里的 `mcpServers` 重新挂（不在新列表里的旧服务器释放）。

## 查看 trace

ACP 会话就是普通 harness 会话（`$GOHARNESS_HOME/sessions/<id>.jsonl.zst`）。先退出 ACP 进程，再使用同一个 `GOHARNESS_HOME`。以下命令分别运行，将 ID 换成实际会话 ID。

```bash
go-harness serve                                     # Go API，未附带浏览器客户端
go-harness tui -resume "$SESSION_ID"                 # 便携 CLI 读取程序旁配置
go run ./cmd/dump-session "${GOHARNESS_HOME:-$HOME/.go-harness}/sessions/$SESSION_ID.jsonl.zst"
```

## 续会话与崩溃

- `session/load` 时 harness 照 dsh `interruptedTurnClosers` 收尾：上次进程在回合中途死掉（如工具调用等审批时被杀），会先补上未答工具调用的错误结果、
  `step/end` 与 `turn/end {kind: interrupted}`（`core/agent` 接管会话时执行，TUI 的 resume 同样受益）；否则下一轮请求带着没有结果的 tool call，模型端拒绝，会话永久坏掉。
- MCP 走 streamable HTTP 时连接可以长时间空闲（回合在等人审批）：传输层不设空闲超时（`core/mcp-client` `httpTransport.Recv`）。

## 测试

- `go test ./acp/`：真插件树（mock 模型）+ SDK 客户端（io.Pipe）：文本回合、todo → plan、MCP（httptest 假 MCP 服务器，验证 Authorization 头、
  其他会话看不到工具）、系统提示词按会话隔离、审批 allow / reject、cancel（含挂起的审批）、load 回放、`_meta.model`。
- `TestBinaryNewPromptRestartLoad` 使用真实 CLI 和 stdio。第一进程建立会话并完成首轮，在下一轮等待工具审批时被强制终止。第二进程加载同一会话，校验回放、续聊、stdin 关闭后正常退出以及日志中的中断收尾。两个进程的 stdout 都须逐行满足 JSON-RPC。源码与便携 CLI 验证命令见[测试指南](testing.md)。

## 已知限制

- 不推 token 级流式增量（整块消息 / 思考）；不支持图片 / 音频 prompt（未声明）。
- 不实现 `session/list`、`session/resume`、`session/close`、`set_mode`、`set_config_option`（未声明）。
- 没有客户端提问 UI：`ask_user` 一律收到固定回答；计划模式的批准问题同理（ACP 会话不建议进计划模式）。
