# 插件移植对照

记录 DeepSeek Harness 0.1.7 系列移植时的服务映射，供追溯接口来源。当前启用情况以 boot/register.go 和各入口 YAML 为准。浏览器客户端不随本仓提供。

## 2. 已移植 plugin 总表（按 dsh group）

### 2.1 boot/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/boot/app-boot` + `cmdline` | `boot/` | full | 启动序列入口，无外部 wire | gocordis loader 装载清单；进程退出**不调** root.Dispose()（避免 loader 写回误判） | L |

### 2.2 core/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/core/agent` | `core/agent` | full | RPC: `agents.*`；event: `agent/created` `agent/disposed` `agent/error` `agent/turn-stopping` `agent/pre-step` `agent/request` | `TurnStoppingEvent` 必须按 dsh parity 在 loop.go L650+ fire（migration §9a） | L |
| `packages/core/agent-default-model` | `core/agent-default-model` | full | settings 命名空间；cordis.yml 装 `provider/model` 兜底 | 无 | L |
| `packages/core/agent-loop` | `core/agent-loop` | full | 见 `agent`；`request/header` 移到 waterfall 之后 | `legacyMaxSteps` 默认 0，与 dsh parity；>0 启用 9b178fe STEP_LIMIT 兜底。**RunMaintenance + CancelKeepInbox 已 port**（`loop.go:418-469`, `loop.go:478`）；**CreatedPayload.Source/Signal 已 port**（Phase 1 commit `111f1d35`，`core/agent/agent.go:217`）。**durable inbox 已 port（批次 R）**：`inbox.go`——每次变更记 `agent/inbox/spliced`，`inbox` 投影进推送与快照键表；恢复时从日志重建；认领每回合一条 next-turn；`session.cancel` keepInbox、`Cancel` 清空；未做 dsh `wakeRequested` 锁存 | L |
| `packages/core/agent-tool-presentation` | — | not-ported | — | PTC mode（Phase 4） | — |
| `packages/core/scope` | （内嵌到 gocordis） | full | — | — | L |
| `packages/core/session` | `core/session` | full | RPC: `session.{create,list,history,prompt,cancel,rename}` + `session.export`；event: `session/created` `session/disposed` `session/event`；projection: `title, todos, tokenUsage, contextBreakdown` | 46 种日志词汇子集；surface 投影由日志折叠 | L |
| `packages/core/system-prompt` | `core/system-prompt` | full | event: `system-prompt/assemble` `system-prompt/change` | waterfall 锁内只做变换，O(1) | L |
| `packages/core/tools` | `core/tools` | full | event: `tools/pre-execute` `tools/execute` `tools/post-execute` `tools/result` `tools/change` | 锁内只标记 `runBody`，真实 body 锁外执行。**v0.1.6-alpha.2 verified**：dsh 端 src delta 5 文件 / +169/-62 lines 全部属 PTC mode (`requireCode→requirePtc` rename / `ToolExecutionInput.schema` / `ToolErrorInfo.reason` / `PreToolDecision.cancel+deny.info` / `resolveSandboxPolicy` agent-guard / `peekApprover`) + experimental Auto review (`PtcDispatchEventData.error`) + TS lint/doc。PTC not-ported (Phase 4) + experimental §4 P3 暂不动 → go-harness 零 port 工作；通用 PreToolDecision 用 `string allow|deny`，approval/cancel 走独立 `SetApprovalHook`（与 dsh 通用路径一致） | L |

### 2.3 session/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/session/session` | `core/session` | full | 同 `core/session` | — | L |
| `packages/session/session-checkpoint-policy` | （内嵌到 `core/session-persistence`） | full | 请求前 checkpoint | — | L |
| `packages/session/session-log-deepseek` | `core/session-log-deepseek` | full | DeepSeek API 顶层字段 `dsh_session_log`；event: `session-log-deepseek/delivery-accepted` | 默认 `enabled: false`（与 dsh 一致） | L |
| `packages/session/session-persistence` | `core/session-persistence` | **partial** | zstd JSONL 落盘路径 | **缺 `-jsonl` / `-sqlite` 拆分**；当前只有一个 unified implementation | M |
| `packages/session/session-persistence-jsonl` | — | not-ported | — | 已在 partial 中覆盖 | — |
| `packages/session/session-persistence-sqlite` | — | not-ported | — | — | — |
| `packages/session/session-projection` | `core/session-projection` | full | projection registry；必须先于 token-meter | — | L |
| `packages/session/session-projection-cache` | `core/session-projection-cache` | full | per-record `session_projcache` 域；`writeEveryEvents: 200` | 写前 await `sessionPersistence.Checkpoint` | L |
| `packages/session/session-stats` | `core/session-stats` | **full** | projection `sessionStats`（轮 / 步计数 + 模型 / 工具 / 首 token / 解码耗时） | 纯折叠，检查点行可从 JSON 解码续折 | L |
| `packages/session/session-telemetry` | — | not-ported | — | — | — |
| `packages/session/session-telemetry-otel` | — | not-ported | — | — | — |
| `packages/session/session-title` | `core/session-title` | full | projection key `title`；`session/title` last-wins 折叠；`session.rename` 钉住 | `session.title.first-prompt-llm` 行为：辅助调用默认 `reasoningEffort: off`（go-harness 特有，否则 64 token 预算耗光在思考里） | L |
| `packages/session/session-title-llm` | （合并到 `core/session-title`） | full | — | 缺独立 `registerSessionTitleLlmProvider` seam（go-harness 合成一个） | L |
| `packages/session/session-title-all-prompts-llm` | — | not-ported | — | 仅 LLM mode = `all-prompts` 时挂载 | — |
| `packages/session/session-title-first-prompt-llm` | （合并到 `core/session-title`） | full | — | 走 dsh 同语义；当前为默认 | L |
| `packages/session/session-turn-outline` | `core/session-turn-outline` | **full** | projection `turnOutline`（turn/start seq + 提示 / 回复预览，UTF-16 截断同 dsh） | 纯折叠，检查点行可从 JSON 解码续折 | L |

### 2.4 session-query/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/session-query/session-query` | `core/session-query` | **partial** | tool: `session_query`；仅 substring 搜索 | **Phase 2 #4 Option A**：substr 保留为 sibling fallback；SQLite 是主路径；corpus 合并走 live-first | M |
| `packages/session-query/session-query-sqlite` | `core/session-query-sqlite` | **full** | service: `ctx.sessionQuerySqlite`；方法 `SearchSessions` / `SearchEvents` | modernc.org/sqlite 纯 Go（FTS5 + unicode61 tokenizer）；TEMP live 表 + persistent 表 live-preferred 合并；corpus sync 通过 `session/flush` + `session/created` + `session/event` 监听异步触发；`session.search` RPC stub 升级为真后端；**0 wire 新增**（v0.1.5-rc.2 stub 已存在） | M |
| `packages/session-query/session-log-export` | （由 `session.export` 覆盖） | full | RPC: `session.export` | 无 zod schema 校验（仅 zip 落盘） | L |
| `packages/session-query/tool-session-query` | `interaction/tool-session-query` | **partial** | tools: `session_search`, `session_event_search` (FTS5 真) + `session_trace` / `session_event_trace` / `session_event_read` (3 stub) | **5 个 dsh 工具中 2 个真 + 3 个 stub**：search 走 FTS5 backend；trace/trace_event/event_read 依赖 dsh base `SessionQueryEngine`（corpus + tracing + cold-read），暂未移植，返回 `SESSION_QUERY_TOOL_FAILED` 含"P3 deferred"消息；stub 在 `ctx.tools` 仍注册，前端 FE 工具列表显式标注 unavailable | L |

### 2.5 llm/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/llm/llm` | `llm/llm` | full | service: `llm`；event: `llm/stream` waterfall + `llm/adapters-updated` | waterfall fallback 只解析 adapter（O(1)），真实流式锁外 | L |
| `packages/llm/llm-deepseek` | `llm/llm-deepseek` | full | route: `deepseek-official`；config `apiKeyEnv/baseURL/model/apiVersion/maxTokens/maxUses` | reasoning 阶梯 `none\|minimal\|low\|medium\|high\|xhigh\|max`（2026-08-30 更正：`off\|high\|max` 与端点不符） | M |
| `packages/llm/llm-pi-ai` | `llm/llm-pi-ai` | **full** | settings 命名空间 `llm-pi-ai`（schema ref 1-40）；多 provider 适配器三协议 switch：`openai-completions` / `openai-responses` / `anthropic-messages`；`models` 列表 + `modelOverrides` map | **v0.1.6 partial → full**（commit `a8dee511`）：14 route-level 字段落地（`defaultInput` / `headers` / `thinkingBudgets` / `cacheRetention` / `transport` / `timeoutMs` / `websocketConnectTimeoutMs` / `streamIdleTimeoutMs` / `maxRequestImageBytes` / `requestImagePixelBudget` / `requestImageMaxBytes` / `compat` / `retryPolicy` / `modelOverrides`）；5 helper（`parseCompatProfile` / `parseHeaders` / `parseThinkingBudgets` / `parseRetryPolicy` / `parseModelOverrides`）；`validatePiaiSettings` 接受多类型数字 README ）。三 wire adapter Request 扩 per-route 开关：`openaicompat.ThinkingFormat`（"deepseek" 省略 `reasoning_effort`）/ `MaxTokensField`（`max_tokens` vs `max_completion_tokens`）/ `SkipReasoningContentPassback`（DeepSeek passback 默认开，memory `go-harness-deepseek-reasoning-passback-2026-09-16`）；`openairesponses.SkipMaxOutputTokens`（Azure Responses / Codex mirrors）；`anthropicmessages.ForceAdaptiveThinking` / `SupportsTemperature` / `AllowEmptySignature`。**仍跳过**：pi-ai installed catalog（无 `builtinProviders` / `builtinModels`）、OAuth login（缺 `core/authorization` + catalog）、`replay.ts` envelope（用 harness native ContentBlock + ContentBlock.Signature/ItemID）。**未接**：agent-loop `agent/request-error` retry 触发链；retryPolicy 仅解析 + emit 给 adapter Request，运行时未触发。27 L1 test 锁定（16 piai + 3 openaicompat + 2 openairesponses + 2 anthropicmessages + 4 caller 改 4 参回归测试）。**0 wire RPC / event / tool 增量**——只 settings schema ref 12-40 新增，前端 `protocolChoices` 仍读 ref 9/10/11 union 不变 | M |
| `packages/llm/deepseek-llm-api-extensions` | `llm/deepseek-llm-api-extensions` | full | service: `deepseekLlmApiExtensions`；`register(field, provider)` | — | L |
| `packages/llm/llm-retry` | `llm/llm-retry` | full | retry policy 包装层 | — | L |
| `packages/llm/token-meter` | `llm/token-meter` | full | projection key `tokenUsage` + `contextBreakdown` + `contextPressure` | 4 char/token 启发式；contextPressure 读 agent-loop 的 `request/context`（批次 Y）；无 shadow-price，压缩 replace 增量按 0 | L |
| `packages/llm/plugin-package-inventory-deepseek` | — | not-ported | — | go-harness 用 W2b 只读快照替代 | — |

### 2.6 web/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/web/web` | `core/web` | full | service: `web`；顶层 selector `web.searchProvider` / `web.fetchProvider` | — | L |
| `packages/web/tool-web` | `core/web/tool-web` | full | tool: `web_search` `web_fetch` `web_download`；参数 `format: text\|markdown\|html`（go-harness 特有） | format 选择权给模型；默认 markdown | M |
| `packages/web/web-fetch-http` | `core/web/web-fetch-http` | full | fetch provider；SSRF / 同源 redirect / 公网 IP 钉死 | `pinnedDialContext` 共享 helper（memory `webfetch-port-zero`） | M |
| `packages/web/web-search-deepseek` | `core/web/web-search-deepseek` | full | search provider；`/anthropic/v1/messages` 协议 | — | L |
| `packages/web/web-search-exa` | — | not-ported | — | 按需补 | — |
| `packages/web/web-search-perplexity` | — | not-ported | — | 按需补 | — |
| —（dsh 无） | `core/web/web-download-http` | **go-only** | tool: `web_download`；100 MiB 默认 cap | SSRF / 同源 redirect / 公网 IP 钉死继承自 `web-fetch-http` 通过 `core/web/webhttp` 共享 | M |
| —（dsh 无） | `core/web/webhttp` | **go-only** | 共享 HTTP 网络层 helper（pin DNS、DefaultPort） | 解决 `pinnedDialContext` 的 port 0 bug | L |

### 2.7 interaction/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/interaction/commands` | `interaction/commands` | full | service: `commands`；RPC: `commands.list` `commands.execute` | — | L |
| `packages/interaction/permission-presets` | `interaction/permission-presets` | full | service: `permission`；tool: `permission_preset` | 切换走 `commands.execute("/permission <preset>")` → `ApplyPreset`（读唯一 presetTable）；read-only = sandbox read-only + approval **ask**（dsh 出厂组合，批次 L；此前 never 使提权不可能） | L |
| `packages/interaction/tool-ask-user` | `interaction/tool-ask-user` | full | tool: `ask_user_question`；弹框走 `user-questions-controller` 推 `MuxHub(type:"question")` | **Go interface 装箱 slice 字段会丢失更新**（memory `tool-ask-user-port`） | M |
| `packages/interaction/user-approval` | `interaction/user-approval` | full | service: `approval`（`Request` = dsh approval.request；`AskEscalation` 供 sandbox 提权）；tool 门控 `RequiresApproval`；浏览器应答走 `approval/request` 远程 waterfall（批次 L 修：此前发 `approval/asked` 且参数颠倒，0.1.7 审批面板从不出现） | headless 失败关闭；audit pair `{id,toolName,callId?,reason?}` / `{id,outcome}`；严格提权的调用不再过工具门控（由提权询问） | L |
| `packages/interaction/user-questions` | `core/user-questions` | full | service: `userQuestions`；wire 走 `user-questions-controller` | RPC: `userQuestions.answer` `userQuestions.cancel` | L |

### 2.8 subagent/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/subagent/subagent` | `core/subagent` | full | service: `subagents`；RPC: `subagent.{list,history,prompt,interrupt}`；settings `subagent`（maxDepth / maxActiveSubagents，live） | capability 校验 + lifecycle event + descriptor v2 + depth；0.1.7 `ResolveMaxDepth` + 续传子 ActivationPool 配额；**批次 P**：`subagent/catalog` 事件 + `subagentCatalog` / `subagent` / `subagentTiming` 投影（`catalog.go`，UI 子智能体发现面） | L |
| `packages/subagent/subagent-in-process-driver` | `core/subagent-inprocess` | **partial** | 共享 `startInProcessRun` | 同时覆盖 spawn + fork 两个 dsh 包；fork 带 completed-turn 前缀 seed | L |
| `packages/subagent/subagent-spawn-in-process` | （合并到 `core/subagent-inprocess`） | full | provider `spawn` | — | L |
| `packages/subagent/subagent-fork-in-process` | （合并到 `core/subagent-inprocess`） | full | provider `fork` | — | L |
| `packages/subagent/subagent-acp` | `core/subagent-acp` | full | provider `acp`；外部 CLI 进程 | `disabled: false` 默认开；`maxDepth: provider-managed` | M |
| `packages/subagent/subagent-claude-code` | — | not-ported | — | — | — |
| `packages/subagent/subagent-codex` | — | not-ported | — | — | — |
| `packages/subagent/subagent-dsh-sdk` | — | not-ported | — | — | — |
| `packages/subagent/tool-subagent` | `interaction/tool-subagent` | full | tool: `subagent` `subagent_fork` `subagent_acp` `list_subagent_models`（spawn 实例 `modelSelectionSettings: true`，仅对会话捕获了路由策略的 agent 可见；`subagent` 的 provider/model/reasoning_effort 字段同样按会话出现——`ToolDefinition.VisibleTo`/`SchemaFor`） | `subagents/<method>` 复数斜杠（memory `subagents-wire-name`）；interrupt export = `interruptByParent`；**spawn 默认 `backgroundMode: continuable`（批次 P，dsh 同）**，fork one-shot | M |
| `packages/subagent/tool-subagent-control` | `interaction/tool-subagent-control` | full | tool: `send_message` `interrupt_agent` `list_agents` | `send_message(agent_id, message)` 双向（父↔续传子，两向皆 steer，来源 `agent-message`）；续传子初始任务附返回指引（2026-10-04） | L |
| ~~`packages/subagent/tool-subagent-report`~~ | — | removed | — | dsh `b91e7ce366`（2026-08-30）已删，由 `send_message` 取代；Go 于 2026-10-04 一并删除（含 `registerContinuableSetup`） | — |
| （tool-subagent 内的 model-selection seam） | `core/subagent-model-selection` | **partial** | settings 命名空间 + projection unit `subagentModelSelectionPolicy` | go-harness 拆成独立包；dsh 是内嵌。2026-09-28 修 `PolicyFromSnapshot` 只断言 `PolicyState`（View 实为 `[]AllowedModelRoute`）→ 捕获策略从未读回、每次查找重复追加捕获事件。已知偏差：Go 对任何会话都会在首次查找时采样 live 设置，dsh 只对全新会话采样 | L |

### 2.9 goal/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/goal/goal` | `core/goal` | full | service: `goalRuntime`；event: `goal/change`；projection key `goal` | `GoalRef = {id, revision}` revision 严格 +1；session-start 强制 disarm | L |
| `packages/goal/goal-round-driver` | `core/goal-round-driver` | full | race-fenced driver；8 event listener + requestDrive coalescing | pre-step fence 在 `agent/pre-step` waterfall 跑；`validReservation` 校验 | M |
| `packages/goal/command-goal` | `interaction/command-goal` | full | slash command `/goal`（5 subcommand + bare view） | — | L |
| `packages/goal/tool-goal` | `interaction/tool-goal` | full | tool: `get_goal` `create_goal` `update_goal` + system-prompt section | v1 authority 仅检查 AgentID 非空；full requireDirectHuman 待补 | M |

### 2.10 skill/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/skill/skill` | `core/skill` | full | service: `skills`；event: `skills/change`；RPC: `skills.list` `skills.get` | 必须先于 tool-skill | L |
| `packages/skill/skill-filesystem` | `core/skill-filesystem` | full | provider；YAML frontmatter + 多 root + fsnotify | — | L |
| `packages/skill/skill-badge` | — | not-ported (intentional) | — | dsh 默认 `disabled: true` | — |
| `packages/skill/tool-skill` | `core/tool-skill` | full | tool: `skill`；agent/pre-step catalog + `/name` slash scanner | — | L |

### 2.11 attachment / file-reference / image

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/attachment/attachment` | `core/attachment` | full | service: `attachments`；内容寻址 | — | L |
| `packages/attachment/attachment-local` | `core/attachment-local` | full | base64 → `$GOHARNESS_HOME/attachments/v1/objects/<sha256>`；0.1.7 逐字节文件 `files/<aa>/<sha256>/<name>`（FileStore，注册为 fs 只读根）；`SaveImage` 归一化（批次 K：像素预算 2048² / 长边 8192 / 4MiB、EXIF 方向、干净 8-bit sRGB 原样直存、JPEG 85/75/60 阶梯） | 透明图重编码为 PNG（dsh 有损 WebP，Go 无纯 Go 编码器）；ICC 色彩配置丢弃不转换；WebP EXIF 方向不读 | L |
| `packages/client/file-upload`（host 半） | `host/typert/controllers/session-controller/file_uploads.go` | full | RPC `fileUploads/upload` + 路由 `POST /api/session/uploadFileBinary`；receipt 在 prompt 接受后退役 | — | M |
| `packages/context/file-reference` | `core/file-reference` | full | service: `fileReferences`；RPC: `fileReferences.list` | — | L |
| `packages/context/file-reference-local` | `core/file-reference/local` | full | local FS provider | — | L |

### 2.12 context/ (其余)

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/context/agent-instructions` | `core/agent-instructions` | full | `maxBytes: 65536` | AGENTS.md / 移植约定 注入 | L |
| `packages/context/session-reference` | `core/session-reference` | **full** | RPC `sessionReferenceResolver/candidates`（agentId, query → 带 canonical mention 的候选；同工作区优先、排除自身）；发送侧 prepare：`@[label](dsh-session:…)` → `@label` + 紧随的 `session-reference`/`recall` 快照消息 | dsh 在 prepended pre-step 监听器里 prepare；Go waterfall 持调度锁，改由 agent-loop 在 pre-step 之后调 `agent.MessagePreparer`；预算按 agent 创建选项的模型（dsh 用 system-prompt 装配后的路由）；冷会话标题取 summary sidecar、子智能体显示名仅 live 会话可得 | M |
| `packages/context/time-context` | — | not-ported | — | — | — |
| `packages/context/tmux-context` | — | not-ported | — | — | — |

### 2.13 credentials/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/credentials/credentials` | `core/credentials` | full | service: `credentials`；event: `credentials/reference-updated` | Ref 语法 + Provider 接口 | L |
| `packages/credentials/credentials-local` | `core/credentials-local` | full | `$GOHARNESS_HOME/.credentials.yaml` 的 `version:1`+`refs:` 段；四层分层 | fsnotify 热发布；0600 POSIX 权限校验 | L |
| `packages/credentials/authorization` | — | not-ported | — | — | — |

### 2.14 fs/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/fs/fs` | `core/fs` | full | service: `fs`；tool: `read_file` `write_file` `edit_file` `list_dir` | workspace 根限定；写改经审批门控 | L |
| `packages/fs/fs-local` | （内嵌到 `core/fs`） | full | — | — | L |
| `packages/fs/fs-sandbox` | （内嵌到 `core/sandbox`） | full | — | read-only 拒 mutate；workspace-write 限定 root | L |
| `packages/fs/fs-observation-policy` | `core/fs-observation-policy` | **full** | event: `fs/observed` (emit) + `fs/write-intent` / `fs/edit-intent` (waterfall) | WeakMap-style cache（owner→targetKey→FsObservation）；PreWrite 返回 `createIfAbsent` / `replaceIfVersion`；PreEdit 返回 version 或 veto `FS_NOT_OBSERVED` / `FS_NOT_FOUND`。**go-harness 特有**：Local.Write 的 createIfAbsent 用 `O_EXCL`；replaceIfVersion 通过 `os.WriteFile + os.Rename` 原子替换。状态不入持久化，HMR/重启清零 | M |
| `packages/fs/tool-fs` | （合并到 `core/fs`） | full | tool: `read` `write` `edit` `read_image`（0.1.7 名称/信封/presentationMeta 对齐；read_image 路由须声明 image 输入、预读关卡全部先于读盘） | 旧 `read_file`/`write_file`/`edit_file` 已退役 | L |
| `packages/fs/tool-fs-search` | `core/tool-fs-search` | full | tool: `glob` `grep`；内嵌 ripgrep 二进制 | `--files-with-matches` 误用 + 缺 `--` 分隔符 + 缺 VCS 排除 已修；`Render` 类型断言失败已修 | M |
| `packages/fs/tool-str-replace-editor` | `core/tool-str-replace-editor` | full | tool: `str_replace_editor`（view/create/str_replace/insert） | `maxOutputChars: 16000`；与 `edit_file` 并存（旧随后续清理） | L |

### 2.15 shell/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/shell/shell` | `core/shell` | full | service: `shell`；tool: `bash` | 4 层 env 合并 + Windows case-insensitive；优雅 kill 阶梯；OutputCollector tail-keep + spill-to-temp + 非消费偏移读窗口；`Start` 返回 `Process` 句柄（Done/Result/Kill/Stdout/Stderr），`NoDeadline`=onExpiry none；设置按 entry id `bash-sandbox`/`pwsh-sandbox` 实时生效（旧 `shell` 段导入） | L |
| `packages/shell/bash-local` | （内嵌到 `core/shell`） | full | — | — | L |
| `packages/shell/bash-sandbox` | `core/bash-sandbox` | full | tool: `bash`（沙箱消费） | 非 danger-full-access 走 `policy.Confine` | L |
| `packages/shell/pwsh-local` | （内嵌到 `core/shell`） | full | — | — | L |
| `packages/shell/pwsh-sandbox` | `core/pwsh-sandbox` | full | tool: `pwsh`（Windows-only） | 探测到 pwsh.exe/powershell.exe 才装载；缺则静默跳过 | L |
| `packages/shell/shell-env` | `core/shell-env` | full | DSH_* 注册表 | ambient 进程的 DSH_* 一律丢弃（防嵌套泄漏） | L |
| `packages/shell/tool-bash` | `core/shell` 同管线 | full | tool.go `RegisterShellTool` | 0.1.7：前台即 job（等待至超时→`promoted`）、`run_in_background`、`description`/`timeoutMs`/`workdir` 参数、kind foreground/background/promoted、dsh 渲染（exit 0 无标记、`(no output)`、`[stopped: …]`）；接 shell-env DSH_*；未做 sandbox_permissions 升级 | L |
| `packages/shell/tool-bash-persistent` | — | not-ported（不移植） | — | 仅 dsh `sdk-minimal` bundle 挂载，web-app/base 不含；PTY 持久会话已由 §2.26 terminal/* 覆盖（2026-09-29 定） | — |
| `packages/shell/tool-pwsh` | `core/shell` 同管线 | full | — | argv `[pwsh, -NoProfile, -NonInteractive, -Command, ...]` | L |
| `packages/shell/tool-pwsh-persistent` | — | not-ported | — | — | — |

### 2.16 sandbox/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/sandbox/sandbox` | `core/sandbox` | full | service: `sandbox`；Confine 契约；`escalation.go`（WIDER_MODES / ESCALATION_TARGETS / validateEscalationArgs / 标记文案 / approveEscalation，dsh 原文） | `SANDBOX_UNAVAILABLE` fail-closed | L |
| `packages/sandbox/sandbox-policy` | `core/sandbox-policy` | full | 三模式（read-only / workspace-write / danger-full-access）；event: `sandbox/mode` 持久化 | — | L |
| `packages/sandbox/sandbox-local` | `core/sandbox-local` | **partial** | 平台后端文件分离 | **Windows runner 已实现**（受限令牌 + KILL_ON_JOB_CLOSE）；Linux/macOS fail-closed（bwrap/Landlock/seatbelt 待 Phase 2d） | H |
| `packages/sandbox/sandbox-windows-acl` | `core/sandbox-local` Windows 端 | **partial** | — | WRITE_RESTRICTED + logon SID + Everyone + workspace/temp SID；子进程 spawn stub | H |

### 2.17 settings / spill / compaction / storage

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/settings/settings` | `core/settings` | full | service: `settings`；event: `settings/updated`；RPC: `settings.{describe,mutate,list,watch}` | `namespaceView` schema 字段必须有合法 `type` README 铁律）；`Validate` 必须接受 float64/int/float32/int64 README ） | H |
| `packages/settings/settings-file` | `core/settings-file` | full | 提供方：YAML/JSON + 外部编辑热发布 | — | L |
| `packages/spill/spill` | `core/spill` | full | service: `spillStore` 接口 | — | L |
| `packages/spill/spill-local` | `core/spill-local` | full | 会话作用域私有文件 + 安全命名 + 独占写 | 0600 / Windows 默认 DACL | L |
| `packages/spill/spill-policy` | `core/spill-policy` | full | `maxInlineBytes: 50000`；head/tail 预览 + 定位 notice | PostHook 锁外整形 | L |
| `packages/compaction/compaction` | `core/compaction` | full | service: `compaction` | replace 折叠词汇 + 工具配对配平 + 引擎接口 | L |
| `packages/compaction/compaction-basic` | `core/compaction-basic` | full | token 压力 + 保留尾部 + LLM 摘要 + durable 事务 | `auto: false` 兜底（mock 适配器无上下文容量语义） | L |
| `packages/compaction/compaction-image-offload` | `core/compaction-image-offload` | full | `agent/request-error` 监听：IMAGE_OFFLOAD_REQUIRED → `image/offload` 决策 + retry（批次 N） | 决策由 loop 在 waterfall 外经 `RequestErrorAction.Repair` 落盘（调度锁）；消息投影在 `core/session` （Go 无 registerMessageProjection）；loop 请求前预检预算，不发失败请求；摘要请求内卸载替代 `compaction/summary-error` | M |
| `packages/compaction/compaction-tool-result-pruner` | `core/compaction-tool-result-pruner` | full | compaction 前 over-budget tool/result 剪枝 | surrogate-pair 安全的 code-point 切片 | L |
| `packages/compaction/command-compact` | `interaction/command-compact` | full | slash command `/compact` | — | L |
| `packages/storage/storage` | `core/storage` | full | service: `storage`；KV JSON 原子写 | lossless-JSON | L |
| `packages/storage/storage-domain` | `core/storage-domain` | full | service: `storageDomain`；`open(spec)` | schema 校验的域层 | L |
| `packages/storage/storage-json` | — | not-ported | — | 当前内嵌到 `core/storage` | — |
| `packages/storage/storage-sqlite` | — | not-ported | — | — | — |

### 2.18 todo / plan / preset / guard / host

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/todo/tool-todo` | `core/todo` | full | tool: `todo_write`；投影 key `todos` | last-write-wins 折叠；`allowParallelInProgress: true` | L |
| `packages/plan/plan-mode` | `core/plan-mode` | **full** | service: `planMode`；event: `plan/mode`；projection key `plan`（wire `{active, pending}`）；tool: `exit_plan_mode`（via `interaction/exit-plan-mode`） | 已实现完整 state machine + 4 dsh parity tests port（`plan_dsh_parity_test.go` 649 行）+ 9 个 controller_test；turnBoundary projection 已注册（fix #5，`core/agent-loop/projection.go`）使 SetOutcome.Queued 分支可达；PlanModeConfig.section 部署级可定制（fix #4，`core/plan-mode/config.go`）。**invariant companion** 已 port：`core/plan-mode/invariant.go` 184 行（dsh `invariant.ts` 完整镜像），cordis.yml:142-143 单独挂载，通过 transitive init 由 `interaction/exit-plan-mode`（boot/register.go:98 blank-import）拉起。**presentCall runtime hook NOT ported**：dsh `packages/core/tools/README.md:89` 明示 `presentCall()` 是 Host-only（"The built-in Web Client does not consume those values"），Agent Note `2026-08-23-client-derived-tool-presentation.md` L35/L83/L295 文档化：Session Controller 不 invoke，Session log 不存 `ToolCallView`，FE 不读。go-harness 当前 `DisplayTitle:"Plan"` 静态兜底（`interaction/exit-plan-mode/plugin.go:114`）与 dsh FE 行为完全一致（双方都走 `classifyTool('others')` fallthrough 到 generic card）。要 wire 到 FE 需改 web-frontend，违反 README ——故维持 dsh-equivalent 行为 | M |
| `packages/preset/agent-presets` | `core/agent-presets` | **partial** | RPC: `agentPresets.list` `agentPresets.read` | 仅 shipped standard preset；user CRUD + 3 个其他 shipped 留待 follow-up；`includeShippedRoot/includeUserRoot`。**v0.1.6-alpha.2 partial → partial (selection policy landed; user CRUD + 3 shipped presets 仍为 follow-up)**：`Service.CurrentDefault()` + `Service.ModeSelectionEnabled()` 实现 dsh `selectionPolicy()`（safe-default boundary：modeSelectionEnabled=false 时强制回 `config.default`，避免 stale user choice 静默拼装）；`agentPresets.list` wire emit `modeSelectionEnabled` 字段（FE seat-store 已消费，commit `01689e6b`）。`compositionProblem` try/catch package lookup isolation + `inactiveRows` async + `ctx.get('pluginPackages')` resolver 三项**不 port**：go-harness 无 runtime package registry（plugin 走 compile-time loader.Resolve），loader-rejected semantics 已等价 | M |
| `packages/preset/persona` | `core/persona` | full | persona prompt section | preset-only 行；宿主 composition 不挂 | L |
| `packages/guard/repeat-tool-reminder` | `core/guard/repeat-tool-reminder` | full | thresholds `[3,5,8]`；`argumentsPreviewChars: 500` | 仅注入上下文，不阻止调用；提醒经 post-execute `AdditionalContexts` 进 next-step inbox（2026-10-04，原先在 tool/call 与 tool/result 之间写 user/message → DeepSeek 400） | L |
| `packages/guard/timeout-policy` | `core/guard/timeout-policy` | full | per-tool-call deadline | 当前 go-harness 30s 写死 | M |
| `packages/host/webserver` | `infra/httpserver` | full | service: `webserver`；HTTP + 升级 + fallback + index tap | loopback 双栈监听 | L |
| `packages/host/frontend-static` | `host/frontend-static` | full | SPA 服务 + `__DSH_BOOT__` 清单注入 | dist 来自 `./web-dist` | L |
| `packages/host/plugin-inventory` | `host/typert/controllers/plugin-inventory` | full | RPC: 静态挂载插件只读快照；挂了 `pluginManager` 服务时带 `managementAvailable:true` | `agentId: "host"`；`stopFromPanel/undefineFromPanel` 以 `plugin-missing` 诚实降级；dsh cordis-host-runner 运行面 7 个方法（runHostHalf / getClientCode / resolveRequestRun / settleUserRun / reportRenderFailure / reportClientGuardFailure / invoke）按「插件不存在」答复的 stub（P3 收尾） | L |
| `packages/boot/plugin-manager` | `host/typert/controllers/plugin-manager-controller` | partial（Go 可实现子集） | RPC: `pluginManager/*` 12 个 + `pluginRegistryProbe/fastest`；`listPlugins` = cordis.yml 顶层条目（运行态 + patchId，托管/管理管线 `management-required`，非顶层行 `unaddressable`）；`listBundles` = 一个只读伪 bundle「go-harness」承载全部行；`setPluginEnabled` 就地改写条目 `disabled:` 行、恒 `restart-required`；event `plugin-manager/changed`；tool `plugin_manager`（`tool-plugin-manager`，默认 disabled） | Go 宿主无法加载 npm/TS bundle：安装/卸载/bundle 启停/版本豁免仍回 failed ChangeResult，`inspect` 一律 refused；无 HMR（开关保存后界面仍显示运行态，重启生效，与 dsh 无 HMR profile 一致）；loader 自带写回会整文件重序列化丢注释，故不用 | M |
| `packages/host/directory-picker` | — | not-ported | — | abstract seam | — |
| `packages/host/directory-picker-auto` | — | not-ported | — | — | — |
| `packages/host/directory-picker-browse` | `host/directory-picker-browse` | full | `directoryPicker.list` / `directoryPicker.createDirectory` | `maxEntries: 1000`；纯 stdlib | L |
| `packages/host/directory-picker-native` | — | not-ported | — | — | — |
| `packages/host/apiproxy` | （已并入 `host/typert/gateway`，旧路径 `host/apiproxy/permission.go` 为历史残留） | retired/inlined | — | README 第 125 行仍引用旧路径；判定字段名歧义时第一参考 | L |

### 2.19 api/ (controllers)

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/api/gateway` | `host/typert/gateway` | full | 四象限信封 + 业务错误 200+ok:false | 信封/路径一致性校验；信任围栏；`/api` 分派；`host.describe` 首方法 | L |
| `packages/api/remotes` | （由 `typert-loader` 自动生成） | full | — | — | L |
| `packages/api/session-controller` | `host/typert/controllers/session-controller` | full | 6 方法 `session.{create,list,history,prompt,cancel,rename}` + `session.export` | projection `seed` 一次带齐全部 key | L |
| `packages/api/settings-controller` | `host/typert/controllers/settings-controller` | full | RPC: `settings.{describe,mutate,list,watch}` | `wireNamespaces` 白名单；plugin-owned 不在白名单（web-* / web-search-*） | H |
| `packages/api/job-controller` | `host/typert/controllers/job-controller` | full | stream `job/list`（rows）/ stream `job/follow`（opened / output / status，结束发 end）/ unary `job/kill` | dsh 0.1.7 新包；jobs 已不走 session/control。follow 经 `ReadAt` 读输出环（绝对字节偏移、channel、lossy，非消费）+ `OnJobOutput` 唤醒，按 64KiB 软预算分帧（批次 F） | M |
| `packages/api/workspace-controller` | `host/typert/controllers/workspace-controller` | full | workspace CRUD + reconnect-safe；`archiveSession{stopActivity}` 活动检查（turn / subagent / job / schedule，`workspace/session-active`）+ archived-session gate（pre-step → turn `blocked`） | 无跨包 waterfall，族在控制器内按调用时服务应答 | L |

### 2.20 typert/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/typert/loader` | `host/typert/loader` | full | 装载 generated package 贡献 | 顺序：typert-gateway 必须在 controllers 之前；controllers 必须在依赖服务之后 | L |
| `packages/typert/registry` | `host/typert/registry` | full | runtime registry + Zod schemas | — | L |
| `packages/typert/protocol` | `host/typert` | full | compiler-independent Remote metadata | — | L |
| `packages/typert/generator` | — | not-ported (consumer-only) | — | go-harness 只用 loader/registry；ts→Go 代码生成待 P2 | — |

### 2.21 workflow/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/workflow/workflow` | `core/workflow` | full | service: `workflowEngine`；events: `workflow/start` `workflow/phase` `workflow/log` `workflow/agent-start` `workflow/agent-end` `workflow/end`；10 个 `WorkflowErrorCode` enum | `WorkflowError.Fatal` 永远 true；`IsFatalWorkflowError` 用 errors.As（host-only forgery barrier） | L |
| `packages/workflow/workflow-worker-thread` | `core/workflow-runtime` + `core/workflow-worker` + `core/workflow-subagent-bridge` | full | script-side goja runtime（per-run goroutine）+ engine-side `WorkerRun` 结算状态机 + JS↔subagent 桥 | goja per-run goroutine（不池化 — Realm 有 mutable globals）；`vm.Interrupt` channel 容量 1；sync.Once 替代 dsh 双标志位；runtime 内联 bridge 避免 import 环 | L |
| `packages/workflow/tool-workflow` | `interaction/tool-workflow` | full | tool: `workflow`（0.1.7：value `kind` foreground / background、文本渲染、非 completed → 工具错误、调用方 agent 作为 run parent；`run_in_background` 默认开 → `workflow` job + record mirror：phase→progress + `▸ title` / log / agent 起止写 `log` 通道）；session events: `tool-workflow/run-start` `tool-workflow/agent-start` `tool-workflow/agent-end` `tool-workflow/run-end` | 4 listener 全 `Global:true`（memory `cordis-emitscoped-vs-emit`）；recorder drop on append failure；ordering `run-end` only after dispose；**0.1.7 文案（批次 Q2）**：描述逐字节同 dsh、无 `subagentProvider` 参数 | M |
| `packages/workflow/tool-ralph` | `interaction/tool-ralph` | full | tool: `ralph`；system-prompt section `tool:ralph`；no settings namespace | `RALPH_SCRIPT` 保留为 JS 字符串常量（byte-equivalent to dsh index.ts:88-175）；`requireFreshProvider` 强制 `OutputSchema + !InheritsParentContext`；maxHandoffChars 16384 | M |

### 2.22 schedule/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/schedule/schedule` | `core/schedule` + `host/typert/controllers/schedule-controller` | **full** | dsh 0.1.7 Host 存储模型：storage 域 `schedule`（tasks 表，键=全局 id）；RPC `schedule/{catalog,list,update,delete,history}`；事件 `schedule/changed`；tool `schedule_create` / `schedule_list` / `schedule_delete` / `schedule_update`；rule after/at/every/daily/weekly/cron（title 必填，every 下限 60s） | 单 Host runtime 经 session-controller `ResolveAgent` 冷恢复投递 follow-up（source `schedule`）+ 会话落盘确认，投递历史 30 天/200 条；周期任务只补最近一次、同会话合批；时区内嵌 tzdata，别名不规范化（Go 保留输入拼写）；旧 `schedule/change` 事件只读+告警不迁移；删除 `schedule` 会话投影；归档活动族 `schedule`。工具仍单例注册按 AgentID 分派（`2a6cbbc8` 坑）；Go inbox 非持久，排在长回合后的提醒以会话落盘为确认 | M |

### 2.23 mcp/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/mcp/mcp-client` | `core/mcp-client` | **full** | service: `mcpClient`；`mcp/install` `mcp/uninstall` `mcp/list` `mcp/list-tools` RPC；tool 透传；资源 provider → `mcpResources`；initialize instructions → prompt 段 `mcp:<serverName>`（批次 Z） | 4 步移植 dsh `@deepseek-ai/dsh-mcp-client`：自写 stdio + Streamable HTTP transport（不引 go-sdk）；supervisor generation swap；syncQueue 串行化；tools.go paginated sync；image projection 三层 admission；memory `go-harness-mcp-client-port-2026-09` | M |
| `packages/mcp/mcp-resources` | `core/mcp-resources` | **full** | service `mcpResources`；tool: `list_mcp_resources` `list_mcp_resource_templates` `read_mcp_resource`；prompt 段 `mcp-resource-servers` | 有 server 注册时才有工具；blob 对模型描述、value 保留；Go 单一全局 scope（dsh 按 agent scope 分层） | L |

### 2.24 jobs/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/jobs/jobs` | `core/jobs` | **full** | service: `jobs`；抽象 `JobRegistry` seam（abstractMarker 占位，concrete 由 jobs-local install） | 0.1.7：输出环（`JobChunk`/pull `JobOutputSource`/`ReadAt`/`Remove`/`OnJobOutput`/`RenderModelDelta`），`JobOutcome.Output`=dsh result（首次终态读交付一次）；`Awaited`/`SettleCause`；生产者面 `JobStart.Run(JobHandle)`（`Append`/`UpdateProgress`，启动器内写入随注册可见、结算后丢弃）+ `JobHooks.Err`（启动器拒绝 = 不注册） | L |
| `packages/jobs/jobs-local` | `core/jobs-local` | **full** | concrete `JobRegistry` impl；tracked task lifecycle | 0.1.7：OutputRing（256KiB 活 / 16KiB 终态保留）+ 150ms pump（结算前末次 drain）+ 模型游标；kill 原因并入 killed detail、不再标 reported（人工 kill 仍通知）；旧 `ReadOutput` 作为消费型源泵入环；owner 清理（批次 J）：订阅全局 `agent/disposed`（Go agent ctx 非可释放 fiber）→ 取消其名下 job（cause teardown、原因 `owner disposed`）→ 结算后移除；带 owner 的 Start 要求 owner 为 live agent | L |
| `packages/jobs/tool-jobs` | `core/tool-jobs` | **full** | tool: `job_output` `job_list` `job_kill`；`job_output` 支持 `wait` + `timeout_ms`；0.1.7 完成通知真投递（idle→Followup / busy→Steer，source `tool-jobs` notice；跳过 awaited / 模型自 kill / teardown）+ `tool:jobs` 提示段 | jobs/broadcaster 用 `cordis.GetAs[jobs.JobRegistry]`（接口）而非 `*jobs.JobRegistry`（指针），否则 sc.jobs=nil 静默断链（memory `go-harness-jobs-2026-09`）；registerJobsBroadcaster 早-return 修后 WS created/settled 帧全通 | M |

### 2.25 feedback/

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/feedback/command-feedback` | `interaction/command-feedback` | **full** | slash `/feedback` + RPC `sessionFeedback/record`（仅 live 会话，否则 `session-not-found`）；log-only `feedback/record`（text 去首尾空白、空则省略，可带 category） | 走 `commands` service 注册；recordInput=false 走专用 path | L |

### 2.26 terminal/ (PTY)

| dsh path | go-harness path | 状态 | wire 契约 | 关键行为约束 | 风险 |
|---|---|---|---|---|---|
| `packages/terminal/terminal` | `core/terminal` | **full** | service `ctx.terminals` (PluginName="terminals"); 6 个 model-facing tool + projection 注册（**未接入**，PTY 不进 projection） | 8 个 error codes (DUPLICATE_BACKEND / DUPLICATE_NAME / FOREIGN_SESSION / NO_BACKEND / NO_SESSION / OWNER_NOT_LIVE / SEND_ACTIVE / SERVICE_DISPOSING)；owner-scoped spawn / read / send / signal / kill / list；lifecycle fence + 双重 best-effort dispose | M |
| `packages/terminal/terminal-bash` | `core/terminal-bash` + `core/terminal-pty-{conpty,unix}` | **partial** | backend 注册到 `ctx.terminals.registerBackend("shell")` | bash/pwsh dialect；CSI/OSC strip sanitizer + prompt-marker `133;D;<exitcode>` 探测；bounded scrollback；CGO 必需（aymanbagabas/go-pty Windows / creack/pty POSIX）。**未做**：dsh `subprocess-local/src/process-inspector.ts` 的 foreground pgid 探测（Go 端用 pid 兜底）；dsh `@xterm/headless` headless terminal emulator（Go 端用 200 行 CSI/OSC stripper 替代） | M |
| `packages/terminal/tool-terminal` | `core/tool-terminal` | **full** | tools: `terminal_open` / `terminal_send` / `terminal_read` / `terminal_signal` / `terminal_close` / `terminal_list`；system-prompt section `tool:pty` | DefaultMaxResultBytes=256 KiB / Min=64；bg 模式走 `core/jobs` JobKind=`pty-send`；render 函数对齐 dsh `render.ts`（TextRetainer-style byte cap + `[output truncated]` marker）。**未做**：dsh `presentCall` runtime hook README 不动 FE 通用 card） | M |
| `packages/feedback/message-feedback` | `interaction/message-feedback` | **full** | RPC: `messageFeedback/list·put·delete`（业务结果 `{ok,value/error}`）；log-only `feedback/message-put`/`feedback/message-delete`；event `feedback/committed`（parallel） | CAS 版本号（uuid）/ 匹配 no-op 不写 / 删除幂等 / fork 继承项归父会话；冷会话经 session-controller `Materialize` 恢复后按 live 路径 append+Flush（dsh 冷路径不构造 Session）；故 `feedback/committed` 每次持久化变更都发（dsh 仅冷路径发） | M |
| `packages/deliverables/workspace-changes` | `deliverables/workspace-changes` | **full** | service `workspaceChanges`（summary / diff）；session event `workspace/changes {turn}` | 私有 index + 私有 object 目录的 git 快照（仓库不变）+ 文件工具改写前备份；jsdiff 同构 hunk；Go 适配：记录经 `agent.TurnStoppingHook`、备份经 `tools.PreRunHook`（锁外）；无工具结果的回合 stopping 不等基线快照 | M |
| `packages/deliverables/tool-present` | `deliverables/tool-present` | **full** | tool: `present`（standard 预设）；session event `deliverables/presented` | 描述 / 参数 / 失败文案同 dsh | L |
| `packages/client/ui-deliverables`（宿主半边） | `deliverables/ui-deliverables` | **full** | prompt 段 `ui:deliverable-file-references`；HTTP `/api/present.host`·`present.open`·`changes.summary`·`changes.diff`·`changes.open` | Go 无宿主桌面打开器：`available:false`、open 路由 409（同 dsh 无桌面宿主）；prompt 段按挂载顺序（无 SECTION_ORDERS） | L |

---

## 3. go-harness-only plugins（dsh 上游无对应）

| go-harness path | 用途 | rationale | 风险 |
|---|---|---|---|
| `host/typert/controllers/llm-controller` | 暴露 `llm.{models,providers}` + `session.models` + `session.selectModel` | dsh 没有独立 llm-controller 概念（直接由 llm service 暴露） | M |
| `host/typert/controllers/goal-controller` | 6 个 goal RPC（create/edit/pause/resume/complete/clear）；故意无 `get`（读侧走 projection cell） | dsh 无独立 controller；通过 service seam 暴露 | L |
| `host/typert/controllers/subagent-controller` | web 四命令 `subagent.{list,history,prompt,interrupt}` + 通用入口 `agent-busy` 围栏 | dsh 无独立 controller；前端通过 typert remote 直调 | L |
| `host/typert/controllers/user-questions-controller` | `userQuestions.answer` `userQuestions.cancel` 两个 RPC | dsh 通过 `interaction/user-questions` 自带 wire；go-harness 拆出来 | L |
| `core/web/web-download-http` | 100 MiB 下载落盘；MIME 任意 | dsh 无 `web_download` 工具 | M |
| `core/web/webhttp` | HTTP 网络层/policy 共享（pin DNS、DefaultPort、SSRF） | dsh 把这些分散在各 provider；go-harness 抽出共享包 | L |
| `llm/llm-mock` | 确定性 mock 适配器（无 API key 时演示 + 测试兜底） | dsh 等价物在 `packages/test-support/llm-mock-server`（test-only，非产品代码） | L |
| `llm/openaicompat` | 独立 chat-completions 客户端实现 | dsh 走 pi-ai catalog；go-harness 共享给 deepseek + pi-ai | L |
| `llm/anthropicmessages` | Anthropic Messages API 直连适配器 | dsh 通过 pi-ai；go-harness 直连（M3 provider） | M |
| `llm/openairesponses` | OpenAI Responses API 直连适配器 | dsh 通过 pi-ai；go-harness 直连 | M |
| `interaction/command-permission` | slash `/permission`；dsh 通过 user-approval/permission-presets 承载 | 早期结构残留 | L |
| `interaction/exit-plan-mode` | 退出 plan 模式的 tool（fix #2 已加 disposed check） | dsh 内联到 `packages/plan/plan-mode` | M |
| `util/losslessjson` | lossless JSON 解析（json.Number 保精度） | dsh 等价物在 `packages/util/values`，未拆独立包 | L |
| `util/sse` | SSE 解析工具 | dsh 内嵌到 `llm-deepseek/src/sse.ts` | L |
| `cmd/dump-manifest` | 开发诊断工具 | 内部 | L |
| `cmd/dump-session` | 开发诊断工具 | 内部 | L |
| `cmd/mock-acp-server` | 测试用 mock ACP server | 内部 | L |
| `cmd/planmode-e2e` | plan-mode e2e 测试入口 | 内部 | L |
| `cmd/repair-message-ids` | 历史 message_id 修复工具 | 内部（zombie text block 案例衍生） | L |

### 前端独享文件 README ）

无。原 6 个 Bing 设置卡片文件已于 2026-09-27（dsh 0.1.7 升级）删除——自 0.1.6 镜像起即为孤儿、UI 不可见；Bing 后端 provider 也已于 2026-10-07 移除（二进制瘦身）。

---

## 4. 未移植的 dsh server 包（高优先级回顾）

本节只列未移植的 P0/P1 关键项；已决定不移植的见 §4.2。

| dsh path | 优先级 | 说明 |
|---|---|---|
| `packages/acp/acp` + `bundle/acp-app` | P0 | ACP server + profile；用户明确点名 |
| `packages/plan/plan-mode` | **partial** | 状态机 + 4 dsh parity tests port；turnBoundary projection 已注册使 queued 分支可达；PlanModeConfig 部署级可定制；剩余 invariant companion + presentCall 完整运行时 hook（见 manifest §2.18 partial 行） |
| `packages/subagent/subagent-claude-code` | P0/P1 | Claude Code 子代理后端 |
| `packages/subagent/subagent-codex` | P0/P1 | Codex 子代理后端 |
| `packages/subagent/subagent-dsh-sdk` | P1 | TypeScript SDK 子代理后端 |
| `packages/preset/agent-presets`（完整） | P1 | 当前仅 shipped standard preset；user CRUD + 3 个其他 shipped 留待 follow-up |
| ~~`packages/session-query/session-query-sqlite` + `tool-session-query`~~ | — | ✅ 2026-09-22 ported — see §2.4 session-query/ status; partial (3 read 工具 P3 follow-up) |
| `packages/session/session-stats` | ✅ 批次 Y | turn/step 计数投影 |
| `packages/session/session-telemetry` + `session-telemetry-otel` | P2 | OTLP 遥测 |
| `packages/session/session-turn-outline` | ✅ 批次 Y | turn outline 投影 |
| `packages/session/session-persistence-sqlite` + `session-persistence-jsonl` | P2 | 当前 unified `core/session-persistence` partial（zstd JSONL 落盘路径）；dsh JSONL/SQLite 拆分未拆 |
| `packages/session/session-title-all-prompts-llm` | P2 | 仅 LLM mode = `all-prompts` 时挂载 |
| `packages/llm/plugin-package-inventory-deepseek` | P2 | 动态 plugin 目录（go-harness 用 W2b 只读快照替代） |
| `packages/credentials/authorization` | P2 | 授权 seam |
| `packages/sandbox/sandbox-windows-acl`（完整） | partial | Windows runner 已实现（受限令牌 + KILL_ON_JOB_CLOSE）；Linux/macOS fail-closed（bwrap/Landlock/seatbelt 待续）；跨平台后端矩阵待续 |
| `packages/storage/storage-sqlite` + `storage-json` | P2 | 当前内嵌到 `core/storage` |
| `packages/extensions/tool-cordis` + `extensions/ui-cordis` | 不移植（§4.2） | 模型面 cordis 自省工具 + 卡片（7 个 tool：cordis_define / cordis_inspect_list / cordis_inspect_query / cordis_inspect_self / cordis_run / cordis_stop / cordis_undefine + present） |
| `packages/e2b/*` | P3 | 远程沙箱 |
| `packages/lsp/*` | P3 | LSP 集成 |
| `packages/webhook/*` | P3 | webhook |
| `packages/hooks/*` | P3 | Claude Code / Codex hooks |
| `packages/code-runtime/*` | P3 | PTC code mode |
| `packages/sdk/*` | P3 | TypeScript SDK |
| `packages/feedback/message-feedback` | ✅ 批次 T | 每消息 like/dislike |
| `packages/context/{time-context,tmux-context}` | P3 | 时间 + tmux 上下文（session-reference ✅ 批次 U） |
| `packages/identity/anonymous-user-id` | P3 | 匿名用户 ID |
| `packages/runtime-diagnostics/invariants` | P3 | 运行时不变式 |
| `packages/experimental/agent-team*` | 不移植（§4.2） | 多 agent 团队（4 个 tool：spawn_teammate / team_task_create / get / list / update + list_subagent_models + wait_agent + report） |
| `packages/shell/tool-bash-persistent` + `tool-pwsh-persistent` | 不移植 | PTY 持久 shell 工具（已被 §2.26 terminal/* 取代） |
| `packages/subprocess/win32-process` | P3 | Windows Job Object 桥 |
| `packages/host/directory-picker`（abstract）+ `directory-picker-auto` + `directory-picker-native` | P2/P3 | 当前仅有 `directory-picker-browse` README 完整）；abstract seam / auto / native 未拆 |

### 4.2 已决定不移植（0.1.7 P3 盘点，2026-09-30）

按 dsh 默认组合（base + web-app + standard 预设）逐项核对后决定；wire-diff 剩余缺口全部落在本表或 Snapshot「wire-diff 剩余缺口说明」的事件逐条评估里。

| dsh 包 | 挂载面 / 缺口 | 理由 |
|---|---|---|
| `document/office-to-pdf` | web-app；RPC `officeToPdf/render`·`generation`（文档预览打开 doc/docx/ppt/pptx） | 用户决定不做：依赖 dsh 独立发布的 libreoffice-kit（原生 LibreOffice 或 Node WASM），本机未装 LibreOffice，dsh 的 win32-x64 原生包也为空；前端缺方法时已显示「Office 预览不可用」 |
| `account/deepseek-account-platform` + `api/account-controller` + `llm/llm-deepseek-account` | web-app / base；RPC `account/*` ×11、事件 `deepseek-account/*`、设置 `ui-settings-account` | 已决策只做前端降级（不做 DeepSeek 平台登录）；2026-09-29 真浏览器核对：设置页无账户分区、DeepSeek 提供商编辑框无登录入口、0 个 account 请求、0 console 错误 |
| `skill/tool-workspace-dependencies` | 仅 sdk-app 与 desktop-host；tool `load_workspace_dependencies` | web-app / base 均不挂载，Web 面无入口 |
| `extensions/tool-cordis`（+ `cordis-inspect-providers`） | 仅 `cordis` 预设（预设编写智能体）；tool `cordis_inspect_list`·`cordis_inspect_query` | Go 只随附 standard 预设；查询还要浏览器半边经 cordis-client-runner 回答 inspect 请求 |
| `experimental/agent-team*`（4 包） | 实验性可选 bundle「Agent Teams」，默认不装；tool `team_task_*` ×4、`wait_agent`，投影 `agentTeam` | 需在插件页安装 npm bundle 才启用，Go 不支持 bundle 安装（批次 V 决定） |
| `experimental/speech-to-text`（voice-input-bundle） | 实验性可选 bundle「语音输入」，默认不装 | 同上，另依赖原生 `sherpa-onnx-node` |
| `extensions/cordis-host-runner` 运行面 | web-app；RPC `dynamicCordisRunner/*` 7 个 | 动态定义只来自程序化调用（dsh README：no model tool creates dynamic definitions），宿主半边在 `node:vm` 里跑 TS；Go 定义表恒空，已补按「插件不存在」答复的 stub（wire 对齐），不移植运行面 |

### 4.1 已完成 / 已落 §2 的（同步后从 §4 移除，仅留 audit 痕迹）

- ✅ `packages/mcp/mcp-client` — 2026-09-13 后完整 port，见 §2.23
- ✅ `packages/workflow/{workflow, workflow-worker-thread, tool-workflow, tool-ralph}` — 2026-09-14 移植完成（4 包 → 6 Go 包），见 §2.21
- ✅ `packages/fs/fs-observation-policy` — WeakMap cache + 3 listeners，见 §2.14
- ✅ `packages/api/workspace-files` — 7 RPC + stream 已落 `host/typert/controllers/workspace-files-controller`
- ✅ `packages/jobs/{jobs, jobs-local, tool-jobs}` — 见 §2.24
- ✅ `packages/feedback/command-feedback` — 见 §2.25
- ✅ `packages/goal/{goal, goal-round-driver, command-goal, tool-goal}` — 见 §2.9（Phase 3b 完成 + e2e 验过）
- ✅ `packages/terminal/{terminal, terminal-bash, tool-terminal}` + `api/terminal-controller` — 2026-09-23 → 09-26 port（commit `000eb630` 起 13 个 fix commit），见 §2.26
- ✅ `packages/session-query/session-query-sqlite` + `tool-session-query` — commit `5b0fcd9f`（2026-09-22），`ec7a3a2d` 修内容搜索，见 §2.4
- ✅ `packages/llm/llm-pi-ai`（v0.1.6 完整化，commit `a8dee511`，2026-09-22）— 见 §2.5 partial → full。跳过 pi-ai installed catalog / OAuth login / `replay.ts` envelope（harness native ContentBlock + Signature/ItemID 已覆盖）；未接 agent-loop `agent/request-error` retry 触发链（retryPolicy 仅 emit，运行时未触发，下阶段 follow-up）

---
