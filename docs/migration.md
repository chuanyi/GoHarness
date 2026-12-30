# deepseek-harness → go-harness 迁移手册

本手册是移植工作的对照工具书：概念映射表逐条勾销，事件名/服务名与 TS 版
（`deepseek-harness`，cordis 4.0.1 vendored）逐字一致。

## 1. 总体原则

1. **架构 1:1 对映，实现 idiomatic Go**：插件划分、服务名、事件名、会话日志
   事件词汇保持与 TS 版一致（正确性的锚点，可双跑 diff）；实现用 goroutine +
   channel、context.Context、errors.Join。
2. **一切编译进二进制**：所有插件都是编译插件，扩展即新增插件并重编译。
   早期的 Yaegi 脚本插件已于 2026-10-07 移除（标准库反射表 +8.5 MiB 二进制与
   常驻内存，换来的"动态性"在 Go 里不值得）。
3. **先闭环，后加宽**：Phase 1 目标 = 单 agent 对话 + 流式 + 工具调用（M1）；
   持久化/沙箱/子代理排后，但接口从第一天按 TS 版服务边界设计。
4. **缺口分层**：框架层缺口（`${ENV:}` 模板等）回馈 gocordis；harness 层缺口
   （HTTP 服务、schema 校验）在 go-harness 内建编译插件。
5. **工具书**：gocordis 自带的 `docs/02-tutorial-migration.md`（TS→Go 逐章对照）。

## 2. 概念映射表（移植时逐条对照）

| TS cordis / dsh 模式 | gocordis 对应 | 状态 |
|---|---|---|
| `class X extends Service { super(ctx,'x') }` | Apply 里 `ctx.Provide("x", svc, nil)`；消费 `cordis.GetAs[X](ctx, "x")` | ✅ |
| `static inject = ['a','b']` | `Plugin.Inject: []string{"a","b"}` | ✅ |
| `ctx.effect(() => cleanup)` | `ctx.Effect(func() (func() error, error){...})` | ✅ |
| `ctx.on('agent/created', cb)` / `ctx.emit` | 类型化 `On/Emit`（包级函数） | ✅ |
| `ctx.waterfall('llm/stream', ...)` | `Waterfall` 事件（⚠️ 适配见 §3.1） | ✅ |
| `ctx.serial/bail/parallel` | `Serial`/`Bail`/`Parallel`（Go 中 Serial=Bail 合一） | ✅ |
| `createScope(ctx, key)` agent 作用域 | agent ctx = `owner.IsolateShared("agents", agentID)`；事件 `EmitScoped` + `ScopeFilter("agents")`（⚠️ 见 §3.3） | ✅ |
| `AsyncLocalStorage` initiator 因果链 | 显式传递：agent 子 ctx 即因果链；跨协程经 `ctx.Std()` 携带（§3.2） | ✅ |
| `static Config` (schemastery) | 配置 struct + `yaml.Unmarshal` + `Plugin.Validate` | 部分（schema 生成未做） |
| `!!js` 配置表达式 | 未实现（gocordis 规划中）；Phase 0/2 补 `${ENV:VAR}` 求值器 | ❌ |
| `AbortSignal/AbortController` | `context.Context` | ✅ |
| `AsyncIterable<StreamChunk>` | yield 回调 `func(StreamChunk) error` | ✅ |
| `ctx.logger` | `ctx.Logger()` (slog) | ✅（WithGroup 不支持） |
| `ctx.setTimeout/Interval/Throttle/Debounce` | 同名 ctx 内置方法 | ✅ |
| `reusable` 插件标志 | 无对等物 | ❌（按需补 gocordis） |
| start/stop/fork 生命周期钩子 | Fiber 状态机 + Apply/Effect | 语义等价 |

## 3. Go 侧的三处设计适配（与 TS 有意不同）

### 3.1 waterfall 非阻塞纪律（最重要的适配）

gocordis 的 `Waterfall` 在调度器锁内同步执行，**监听器与 fallback 禁止阻塞**；
而 TS 的 waterfall 是 async 中间件。适配规则：

- 同步中间件链（system-prompt assemble、agent/pre-step、agent/request、
  tools/pre-execute/post-execute、llm/stream）→ 保持 Waterfall，但只做**快速
  变换**（改载荷字段、改 yield 包装、改 signal 包装）；
- 真正的阻塞操作（LLM 网络流、工具 body）在 **waterfall 之外**执行：
  `llm/stream` 的 fallback 只解析适配器（O(1) map 查表），随后在锁外调用
  `adapter.Stream`；`tools/execute` 的 fallback 只标记 `runBody`，随后在锁外
  执行工具 body，再回到 `tools/post-execute`。
- 事件顺序保持 `pre-execute → execute → post-execute → result` 不变。

### 3.2 initiator 因果链

goroutine 无 TLS。适配：agent 子 ctx 本身即因果链（`Parent()` 上溯）；跨协程
归属经 `ctx.Std()` 的 context value 携带 initiator ID；审计需求由 agent 事件
payload 兜底。

### 3.3 作用域事件语义

TS 版作用域事件沿父链上浮；gocordis 事件为树级分发，`EmitScoped` +
`ScopeFilter` 按 scope id 过滤，**不冒泡**。适配：

- agent 作用域事件用 `EmitScoped(agentCtx, e, agentCtx.ScopeFilter("agents"), p)`；
- 需要看到所有 agent 事件的全局观察者（telemetry/UI）用
  `OnWithOptions(ctx, e, ListenerOptions{Global: true}, cb)`。

## 4. 核心服务清单（与 dsh 一致，节选）

| 服务名 | 提供插件 | 消费者 | 状态 |
|---|---|---|---|
| `agents` | core/agent | agent-loop | ✅ |
| `agentLoop` | core/agent-loop | boot/demo | ✅ |
| `sessions` | core/session | agent-loop | ✅ |
| `llm` | llm/llm | agent-loop | ✅ |
| `tools` | core/tools | agent-loop | ✅ |
| `systemPrompt` | core/system-prompt | agent-loop（Inject） | ✅ |
| `home` | boot | 各插件 | ✅ |
| `approval` | interaction/user-approval | — | ✅（Phase 2b） |
| `sandbox`/`fs`/`shell` | sandbox/*, fs/*, shell/* | — | ✅（Phase 2c） |
| `sessionPersistence` | session-persistence | — | ✅（Phase 2a） |
| `storage` | core/storage | todo 工具、workspace 注册表 | ✅ |
| `settings` | core/settings + settings-file | settings-controller | ✅（Phase 2c-3b-2） |
| `subagents` | core/subagent | tool-subagent / 控制工具 / subagent-controller | ✅（Phase 3a） |
| `credentials` | core/credentials-local | llm-deepseek（可选 GetAs） | ✅（P0-1，仅 CredentialRef 半，无 grant 记录） |

## 5. 核心事件清单（与 dsh 逐字一致，节选）

| 事件 | 模式 | 载荷 | 声明位置 | 状态 |
|---|---|---|---|---|
| `agent/created` `agent/disposed` `agent/error` | emit（作用域） | agent 信息 | core/agent | ✅ |
| `agent/pre-step` `agent/request` | waterfall | *PreStepRequest / *AgentRequest | core/agent（dsh 在 agent-loop，为避免环移此） | ✅ |
| `session/created` `session/disposed` `session/event` | emit | session 信封 | core/session | ✅ |
| `llm/stream` | waterfall | *StreamCall（锁外流式） | llm/llm | ✅ |
| `llm/adapters-updated` | emit | — | llm/llm | ✅ |
| `tools/pre-execute` `tools/execute` `tools/post-execute` | waterfall | *PreExecuteRequest / *ExecuteRequest / *PostExecuteRequest | core/tools | ✅ |
| `tools/result` `tools/change` | emit | 执行结果 | core/tools | ✅ |
| `system-prompt/assemble` `system-prompt/change` | waterfall/emit | *AssembleRequest | core/system-prompt | ✅ |
| `session/flush` | parallel | — | core/session | P2 |

## 6. 会话日志事件词汇（durable log，核心子集）

`turn/start`、`turn/end`、`step/start`、`step/end`、`user/message`、
`request/header`、`assistant/chunk`、`assistant/message`、`tool/call`、
`tool/result`、`todo/write`（Phase 2c-3b-3 起，dsh tool-todo 数据模型：
每次写入携带完整列表，折叠取最新）、`compaction/start`、
`compaction/summary`、`compaction/end`（Phase 2c-3b-4 起，log-only 事务
锁；摘要落地为紧随其后的 user/message 替换节点）—— 信封
`{seq, time, type, data}`，
lossless-JSON（json.Number 保精度）；surface 投影由日志折叠得出
（user/message、assistant/message、tool/call+tool/result → tool-result
消息），日志是唯一事实源。

## 7. 移植历程

逐阶段进度（Phase 0 → Phase 4、P0/P1、Web W0–W2）已结束，不再在本文维护：

- 当前对齐状态、每个 dsh 包的移植程度、已知偏差、不移植项 → `docs/plugin-port-manifest.md`
- 阶段细节与验收记录 → git 历史（`git log -- docs/migration.md` 可找回本节旧版）

各子系统移植时沉淀下来、至今仍然成立的 Go 适配规则收在 §11。

## 8. 已发现并处理的 gocordis 交互问题

**loader 写回误判（已规避）**：直接 `root.Dispose()` 会级联处置子 fiber，而
loader 的写回监听器（`internal/plugin` → Disposed）把级联处置误判为"插件
自我禁用"，把 cordis.yml 全部条目写成 `disabled: true`。go-harness 侧规避：
进程退出不显式 Dispose 根 fiber（见 cmd/go-harness/main.go 注释）。框架侧
建议（回馈 gocordis）：loader 在根 fiber 处置时应抑制写回。

## 9. Web 线协议兼容要点（浏览器真机联调实录）

逐字段对照 zod schema 踩过的坑，全部已修复并有对应代码：

| 问题 | 官方要求 | 修复 |
|---|---|---|
| `__DSH_BOOT__` 结构 | `{rev, entries:[{id,url,rev}]}`，entries 恒为数组 | 条目 id 必须是 bundle 注册的 npm 包名（从 `__ModuleLoader__.load` 解析） |
| bundle 注册 | 工厂内同步 require 只能命中已注册 factory | 全部条目 `immediately:true` 预取 |
| 缺失插件 | packages/client 之外还有 6 个客户端插件（typert-registry、api-remotes 等） | 补拷进 web-dist/plugins |
| 监听栈 | 浏览器经 `localhost` 可能走 IPv6 | loopback 双栈监听（127.0.0.1 + ::1） |
| 错误信封 | 错误码 ∈ 封闭联合；`details` 恒为对象 | 码映射（unknown-command/internal）+ MarshalJSON 兜底 |
| `host.describe` | 6 字段齐全，缺一则握手 abort 重试 | 按 host.schema.ts 全字段 |
| WS 帧 | 双层：server-request 信封 + payload 带 type 判别字段；mux/host 两流分离 | BroadcastFrame + 双 Hub |
| `session.models` | `current` 选择 + `routable` **boolean** + groups/failures | 逐字段对齐 |
| `session.prompt` 响应 | `{accepted: true}` | 修正 |
| `tool/call` | `arguments` 是原始 JSON 字符串（工具卡 indexOf） | 字符串化 |
| `tool/result` | data 带 `message` 包装（ToolResultMessage 含 source） | 包装 |
| `request/header` | `{header:{config,system,tools}, reason}` | 嵌套形状 |
| 会话事件信封 | 三类消息事件带 `surfaceOp:"append"`（否则对话视图不渲染） | Session.Append 中心化标记 |
| `session/follow` 事件顺序 | 每个事件恰好一次、按 seq 递增 | `Session.appendChecked` 锁内分配 seq、锁外 emit，并发 append 时广播会乱序（或因慢消费者丢帧）；follow 见到 `seq > nextSeq` 时从 `sess.Events()` 按序补缺口，且先订阅再取快照（2026-10-04：被 steer 的 `agent-message` 曾整条消失） |
| `assistant-stream` 帧归属 | 只属于被 follow 的会话 | 宿主广播是全会话的；桥接帧带内部 `sessionId`，follow 按会话过滤后剥掉，线缆仍是 `{type, frame}`（子会话视图曾混入父会话的流式文字） |

## 10. agent/turn-stopping 扩展点（dsh parity 新增）

dsh README `packages/core/agent-loop/README.md:189` 明确："No built-in turn
budget — tool calls or steering continue the current turn; a policy that bounds
runaway turns must cancel from an existing lifecycle extension point such as
`agent/turn-stopping`." 上游实现见
`deepseek-harness/packages/core/agent-loop/src/agent.ts:303-309`，payload 签名见
`packages/core/agent/src/runtime-types.ts:285`。

go-harness 对齐此契约：

- **声明**：`core/agent/agent.go` 的 `TurnStoppingEvent`（`cordis.NewSerialEvent[*TurnStoppingPayload, any]("agent/turn-stopping")`）—— 与 `PreStepEvent` / `RequestEvent` 同款位置，避开 agent-loop → agent 的包环。
- **payload**：`TurnStoppingPayload{Agent Agent, Turn int, Signal context.Context}` —— dsh AbortSignal 映射到 Go ctx。
- **fire 位置**：`core/agent-loop/loop.go` `runTurn` 主循环内，步骤完成且本步无工具调用、`inbox` 为空时——顺序对齐 dsh `signal.throwIfAborted() → dispatch.serial → signal.throwIfAborted() → break`（loop.go L650+）。
- **监听器语义**：
  - 返非 nil 错误 → 回合以 `{kind:"error", error:{code:"UNKNOWN", message:<err>}}` 收尾（dsh contract-regressions:347-372）。**error code = `UNKNOWN`**，对齐上游 catch-all（agent.ts:311-332 把所有非 `LlmError` 映射到 `UNKNOWN`）—— 前端 `turn-error` fold 按 `kind+message` 渲染，`code` 字段当前无消费者。
  - 调 `agent.Steer(msg)` → 同一回合认领新消息、下一步继续（dsh contract-regressions:319-342）。
  - 什么都不做 → 回合按既有逻辑结束（`completed` / `aborted` / `max-tokens`）。
- **scheduler-lock 死锁缓解**：`a.Steer` 的 `agent/inbox/inserted` emit 改为 `actx.Go` 异步触发（loop.go Steer doc）—— listener 在 `cordis.Serial` 持锁期间调 `Steer` 不会因 `EmitScoped` 抢锁而死锁。observer 仅丢失几毫秒时序，不影响控制流（goal-round-driver 读 `PreStepRequest.Messages` 的 claim 时快照）。
- **回归测试**：`core/agent-loop/loop_test.go` 的 `TestTurnStopping_SteerContinuesTurn` + `TestTurnStopping_ThrowingListenerEndsWithError` 钉死两条 dsh contract-regressions parity。

### 10.1 opt-in legacy 兜底（cordis.yml `agentLoop.legacyMaxSteps`）

移植者自行加的 `DefaultMaxSteps = 10` 硬编码（9b178fe wire shape 的产出）改造为
**dsh parity 默认值 = 0**：`cordis.yml` 的 `agentLoop.legacyMaxSteps` 默认 0（与
dsh README §"No built-in turn budget" 一致），失控 tool-call 循环由
agent/turn-stopping 监听器负责（dsh 上游也如此）。`>0` 时启用 9b178fe 的
STEP_LIMIT fallback，循环顶部的 step-limit 检查才会跑——逃生口，用于部署者还没
装 turn-stopping 监听器时想要兜底的过渡期。`Factory.LegacyMaxSteps()` 是 loop 读
配置的入口（loop.go L500+）。`core/agent-loop/loop_test.go` 的
`TestStepLimitEmitsStepLimitCode` 显式 `SetLegacyMaxSteps(10)`，作为该兜底
wire shape 的回归。`DefaultLegacyMaxSteps = 10` 是常量参考值，便于明确写出
"opt into 9b178fe legacy behavior"。

## 11. 子系统 Go 适配清单

各子系统移植时与 dsh 的有意差异、Go 侧简化和踩过的坑。子系统当前的移植程度以 manifest 为准。

### 11.1 核心子系统（agent-loop / approval / settings / compaction / spill / sandbox）

- **未挂 agent/turn-stopping 监听器时，失控 tool-call 循环不会自动打断**（沿用 dsh 同样限制，README §"No built-in turn budget"）——这是 dsh parity 默认行为。逃生口：设置 `cordis.yml` 的 `agentLoop.legacyMaxSteps: 10`（或任何 N>0）启用 9b178fe 的 STEP_LIMIT 兜底（§10.1）。
- **审批 decider 的 stdin 读取不可取消**：回合被取消时阻塞的读取要等
  用户输入才返回（dsh 同样受限于终端交互）。
- **Phase 2a/2b 适配**：approval 走专用 ApprovalHook（锁外可阻塞）而非
  tools/pre-execute waterfall——见 §3.1。
- **settings-file 的 Go 侧简化**：写入整文档重排（不做 dsh 的注释保留
  叶子 diff）、无跨进程写锁（进程内 atomic temp+rename，两进程并发编辑
  同一文档不受支持）；旧 storages/settings.json（含 workspaces 键）不
  迁移，首次运行从 settings.yaml 全新开始。
- **settings 无 schemastery**：schema 角色缩为 Defaults + Validate func；
  wire 视图 schema 恒为空对象、secrets 恒为空（无 role('secret') 可
  脱敏）。
- **compaction 的 Go 侧适配**：自动压力检查在 agent-loop 步间调用（§3.1
  纪律——摘要打 LLM 流不可在 waterfall 监听器内阻塞；dsh 挂在
  agent/pre-step 异步监听器）；上下文窗口来自 config（无适配器注册表，
  dsh 走 llm.resolveModelInfo）；token 估算器内建（dsh 独立 token-meter
  服务，可后拆）；CompactNow 无 runMaintenance seam（直接查 agent idle +
  durable 锁串行）；context-overflow 触发值支持但无 agent/request-error
  自动恢复钩子；tool-result-pruner 未移植（prune 阶段跳过）。
- **spill-policy 的 Go 侧适配**：dsh 是异步 tools/post-execute 监听器；
  Go 侧挂 tools 运行时的 PostHook（锁外可阻塞落盘，§3.1 纪律）；
  tool/code-dispatch 日志臂无 go-harness 对应物不移植；Windows 下
  0600/0700 权限为 ACL 管辖（独占创建仍防预植目标）。
- **confinement 暂停状态**：受限模式下 bash 命令现在会 fail-closed
  （"confined spawn not implemented"，错误文案走 seam），不会无后端裸跑；
  workspace-write 的 bash 行为因此从"直跑"变为"拒绝"，恢复实现前属
  预期。测试未覆盖 confine 路径（无真实后端）。

### 11.2 subagents

- **per-agent overlay 替代作用域注册**：dsh 的子作用域 tools.restrict /
  register、systemPrompt section/context 在 Go 侧是 ReactLoopAgent 的
  per-agent 覆盖层（`agent.Overlays`：ScopedTools/ToolAllow/ToolDeny/
  ExtraPrompt），创建窗口内一次性 `SetOverlays`。dsh 0.1.7 已删除
  `registerContinuableSetup` 与 report 工具，Go 同步删除（2026-10-04）。
- **childCtx 监听器不是 agent 作用域**：在子 ctx 上 `OnWaterfall` 注册的
  `agent/pre-step` / `tools/*` 监听会收到**所有** agent 的事件，必须按
  `AgentID`/`Agent.ID()` 过滤（structured 运行时一直这样做；one-shot 描述符
  追加曾漏掉——并发兄弟子代理间描述符串写，串行时代被掩盖）。
- **Agent 接口扩展**：`Inject`（仅日志，TS inject 语义）/ `Steer`（运行中
  回合下一步认领 + 完成态尾随消息自动 re-arm）/ `CancelKeepInbox`
  （interrupt 的 keepInbox 语义；开跑前竞态经 parkKeep 放回队列）。
  Send 同步置 running，续传管理器省略 TS 的 accepted 窗口与 inbox 事件。
- **无 sessionProjections**：listing 直接以 `FoldDescriptor(events[seedLength:])`
  为唯一分类权威（fork 前缀里的祖先 descriptor 不归属子）。
- **jobs 未移植**：one-shot 后台路径（run_in_background: true）按 dsh 无
  jobs 挂载时逐字报错（`background jobs unavailable: load ...`）；fork 实例
  保持 one-shot 前台默认。
- **lifecycle 事件批量包含**：gocordis 只对 internal/ 事件逐 listener
  包含；subagent/start|end 的 panic 包含以整批 recover 计（TS 逐 listener）。
- **tool-subagent 提示段顺序**：Go systemPrompt 无 order 字段，注册顺序即
  装配顺序（116.5/117 的相对语义由 cordis.yml 插件顺序保证）。
- **persistence 处置器异步化**：flusher 退出等待经 EffectAsync（join 阶段
  在 fiber cancelStd 之后、调度器锁之外）——同步处置器会先于 stdCtx 取消
  执行，等 flushDone 必死锁。Checkpoint 写入另有 WaitIdle（测试收尾）。
- **真机修正记录**：手写工具 schema 必须有根 `type:"object"`（DeepSeek
  端点拒绝，dsh 由 defineTool 生成）；re-arm 更换 idle 通道必须关闭旧
  通道（等待者不得死在孤儿通道上，finishDisposal 循环重观测）。
- **web 子代理下拉两坑（2026-08-20 浏览器实测）**：
  1. apiproxy（已删）的 subagents 是可选依赖（GetAs），而 cordis.yml 原先把
     subagent 块排在 apiproxy 之后 → 挂载时拿不到服务 → `subagent.*`
     四命令未注册（`unknown-command`）→ 下拉 catalog 恒空。修复：cordis.yml
     里 subagent 块移至 apiproxy 之前；apiproxy 未挂载时留 warn 日志。
     （2026-09-05 之后已无关——apiproxy 删除，subagent-controller 现在是
     直接 cordis 注入。）
  2. 空 assistant 消息（max-tokens 后 usage-only）的 `content` 曾序列化为
     `null`（nil 切片），官方 UI 对其 `.map` → 整个历史页
     "Cannot read properties of null (reading 'map')"。修复：llm.Message
     定制 MarshalJSON 保证 content 恒为数组；loop 的 usage/value 缺省省略；
     session-controller 历史输出对已持久化事件做 normalizeHistoryEvent 归一。

#### 11.2.1 基础层扩展

- `session.Header` 增 `ParentSession/Origin/DelegationDepth/SeedLength`
  （omitempty）；`Store.PrepareWith(id, headerExtra, seed []Event)` —— seed 从
  seq 0 顺序写、经既有 surface 校验。
- `agent.Registry.CreateWith(opts{ID, Provider, Model, Cwd, Meta, Seed, Setup,
  Signal, SubagentDepth})`：PrepareWith → IsolateShared → factory.CreateAgent →
  `Setup(childCtx) (disposer, error)`（**发布前**执行；TS `AgentSetupCommit`
  的 commit 语义 Go 侧弱化为"Setup 成功后即发布"，回滚 = 失败即移除 session +
  处置 scope）→ 注册 + agent/created。`ResumeWith(owner, id, opts)`：Load →
  Restore → 覆盖 provider/model（descriptor 提供；request/header 兜底）。
- ReactLoopAgent 的 per-agent 覆盖层：`scopedTools`、`toolFilter{allow,deny}`、
  `extraPrompt`（序敏感）。runStep：schemas = filter(overlay(global, scoped))；
  执行时 scoped 优先，经 `ToolRuntime.ExecuteDef(def, input)` 走同一
  pre/execute/post/result 管线；filter 命中的工具从 schema 消失且执行时拒绝。
- `sandbox.Policy.OverrideFor(id)`：仅折最新 sandbox/mode 事件；
  `persistence.Store.ReadHeader(id)`：只解压首行。

#### 11.2.2 core/subagent seam（语义 1:1）

- provider 注册表（name 去重 → DUPLICATE_PROVIDER；disposer + provider-removed）；
- `start()`：能力校验（TS 四件套检查顺序）、maxDepth/outputSchema 校验、
  snapshot descriptor、observeRun（先挂 end 观察再同步发 start）；
- descriptor：wire 逐字（version 2），snapshot 经 losslessjson 往返校验，
  fold 跳过 seed 前缀、首个 descriptor 权威、版本不符/畸形 → undefined/corrupt；
- child-agent：depth 解析（header+options 取 max）、options 继承、委派策略捕获
  与追加、`SUBAGENT_DELEGATION_CONTEXT` 文案逐字。

#### 11.2.3 续传管理器（Go 适配版）

- Activation 表 + `closingScopes` + `draining`；per-child `sync.Mutex`
  替代 ChildLock promise 链。
- watcher：goroutine per Activation，`select{idle chan, wake chan}`；settled
  判定在 per-child 锁内；dispose 一次性事务（disposal 字段先置位再执行——
  admission cutoff）。
- coldResume：persistence.Load → 授权（exact live parent + header.parentSession）
  → fold descriptor（events[seedLength:]）→ ResumeWith。
- notifySettlement：announced 门 + 父 live 检查 + settlementSummary 文案逐字；
  父在 teardown → Inject / 闲 → Send / 忙 → Steer；closing message 只附非空
  text 块（dsh createSettlementMessage）。
- **相邻 Agent 消息（dsh 0.1.7 sendMessage）**：`Runtime.SendMessage(sender,
  targetID, content, signal)` 是唯一的模型消息通道，`send_message(agent_id,
  message)` 工具直接调用。子→父：sender 必须是 resident 续传子且 target 为其
  durable 父，`Steer` 进父（空闲则开新回合）并唤醒父自身的 settlement
  watcher；父→子：走 `Followup` 的 `steer` 投递（缺席子冷续）。两向消息来源
  `agent-message/relay`，内容前置 `Agent <id> sent a message: `。旧 `report`
  工具（子回传走 `Send`→下一回合，父答完后被多次唤醒）已删除。
- **返回指引**：续传子能解析到被 `MarkAdjacentAgentSendMessageTool` 标记的
  `send_message`（`ReactLoopAgent.ResolveTool`，即 dsh `tools.get(name, agent)`）
  时，初始任务追加 `withContinuableReturnGuidance` 文案（逐字）。
- **disposalDone 并发访问**：settlement watcher goroutine 与 Drain/dispose 并发
  读写，经 `closing()` / `beginDisposal()` 加锁访问。
- interrupt：`{kind:'user'}` 校验 durable parentSession；`{kind:'ancestor'}` 校验
  registry exact identity + 自指拒绝 + liveLineage 上溯。
- drain/drainDescendants：child-first 递归 dispose，聚合错误
  ACTIVATION_TEARDOWN_FAILED；宿主（session dispose / serve 关闭）调用。

#### 11.2.4 结构化输出（structured.ts 的 Go 适配）

- 驱动在子创建窗口把 `structured_output` 工具装进 `scopedTools` + extraPrompt
  压 `STRUCTURED_OUTPUT_INSTRUCTION`（逐字）；参数 schema = 请求的 outputSchema。
- Execute：轻量 JSON-Schema 子集校验（`assertObjectJsonSchema` 子集）→ 非法抛
  INVALID_ARGS（isError，模型同回合重试）。
- 捕获：全局 `tools/result` 监听器按 `(Name=="structured_output" && AgentID==childID)`
  过滤，非 IsError 且未捕获才提交（TS 双阶段提交的 Go 等价）。
- guard：全局 `tools/pre-execute` 监听器，已捕获后 deny（文案逐字）。监听器随
  run dispose 移除。有 captured → `structured`；completed 无 captured → stopReason error。

#### 11.2.5 listing（无 projection 服务的 Go 简化）

- corpus = live store + persistence.ReadHeader 冷头；`live-preferred` 合并。
- 过滤 `origin=='subagent' && parentSession==parentId`；排序 createdAt,id。
- 身份 = `foldSubagentDescriptor(events[seedLength:])`（单一切分权威，替代 TS 三阶投影）。
- 行形状与 TS 一致（child/diagnostic）；diagnostic：corrupt / unavailable。
- listDescendants：迭代栈前序遍历 + depth/parentId 标注。

### 11.3 会话标题

- **两个 dsh 插件合并为一个**：`session/session-title` + `-first-prompt-llm`
  在 Go 侧是单个 `core/session-title`；不移植 dsh 的 provider 注册 seam
  （`registerSessionTitleLlmProvider`），cadence 改由 config `llm.mode`
  在 `first-prompt`/`all-prompts` 间切。
- **监听器只入队，工作在 ctx.Go worker**（§3.1 纪律的又一处实例）：
  `cordis.Emit` 持树级锁同步跑完整条监听链，把 `llm.Stream` 挂在
  `session/event` 监听器上会冻住整个进程的插件挂载/Provide/释放。锁可重入，
  所以监听器里 `sess.Append` 安全；但监听器内**不得**调 `sess.Events()`
  （O(n) 持锁）或做任何 IO。
- **钉住判定必须按日志重折**：内存 `pinned` 标志只是快路径。`session.FromLog`
  回放**不发事件**，重启后该标志对任何历史会话恒为 false——worker 在每次
  append 前重新 `FoldTitle` 才是权威判定，否则 resume 后用户手改的标题会被
  自动生成覆盖。
- **合成 `user/message` 必须按 `Source.Kind` 过滤**：日志里以 user 角色出现
  的还有 compaction 检查点（`kind=plugin, plugin=compact`，
  `core/compaction-basic/region.go`）、工具结果、子代理 agent-message/settled
  （旧日志里还有 subagent-report、coordinator relay）。只有 `llm.SourceUser`
  才是"人问的那句话"。
- **模型路由等 `request/header`**：首条消息落地时该回合的模型请求尚未发出，
  日志里没有路由。兜底标题立即写入，模型修订停在 `awaitingRoute` 由
  `request/header` 放行——辅助调用因此与主回合走同一条路由（dsh 同语义）。
- **不能 import `core/agent` / `core/compaction`**：`core/agent` →
  `core/session-persistence` → `core/session-title`，反向引用即成环。故
  `llm.go` 内联读日志最后一条 `request/header` 取 provider/model，而不是调
  `compaction.RequestHeader`（后者还返回不需要的 system/tools）。
- **无 sessionProjections 注册表**：dsh 的投影单元注册 + write-behind 缓存
  未移植。`title` 投影在 `host/typert/controllers/session-controller/projections.go` 手工装配，冷会话标题
  随 checkpoint 折进 `persistence.Summary.Title` 侧车（同一遍遍历，零额外 IO），
  保持启动懒恢复的纪律：`session.list` 对冷会话零全量日志读，只碰 header 与
  侧车行（`host/typert/controllers/session-controller/resume.go` 的 header-only 索引）。旧侧车无该
  字段则回退原行为，下次 checkpoint 自动补齐。
- **辅助调用默认关推理（go-harness 特有）**：`reasoningEffort: off`。推理
  token 计入 `MaxTokens`，dsh 的 64 token 预算会被思考耗光，流以 max-tokens
  结束、一个标题字符都拿不到（真机实测每次修订都失败）。`off` 是内部哨兵，
  llm-deepseek 映射为端点的 `none`，其余 OpenAI 兼容路由省略该字段。
- **真机修正记录**：
  1. `truncateTitleUTF8` 循环里推进了 `input` 又对推进后的串切片，返回的是
     字符串**中段**而非开头——`truncate("修复会话标题显示问题", 12)` 得到
     `"标题显示"`。原测试用 `strings.Repeat("中", 100)`（同字符）所以看不出来。
     对中文兜底标题影响很大：每个标题都从句中截。规范化函数一并从 session-controller
     下沉，用户改名与自动标题共用一份预算与消毒器。
  2. `session.list` 把子代理会话当普通会话列出却不带 `origin` → 前端
     `projectList` 的合成祖先注入走 else 分支（只改 displayTitle、保留原
     summary），`deriveAncestry` 一跳即 break，面包屑只剩一段。**混进列表反而
     堵死了前端的兜底路径**；补 `origin`/`parentSessionId` 后两条路径都通。
  3. `session.history` 的 `projections` 块必须一次带齐所有 key：客户端
     `installWindow → projections.seed(block)` 会删掉块里缺席的 key，只发
     permissions 的话，`session.list` 刚播下去的标题会在用户点开会话的瞬间被
     抹掉。新增投影 key 只能加在 `projectionsFor` 一处。
  4. `origin` 在 wire 上是 `literal("subagent").optional()`，而 `session.list`
     是 zod 全有全无校验——发任何其它值整条响应被拒，浏览器表现为侧边栏整片
     空白。故精确相等判断，不透传 header 值。
- **未做**：`session/title-llm-request` 溯源事件（纯 provenance，会给每条日志
  塞一份 messages 数组）；`Refresh()` 显式解钉重算（dsh 的手动"重新生成"）；
  dsh 的可插拔 provider seam。

### 11.4 reasoning effort 阶梯（2026-08-30 更正）

- **端点的 variant 集合是权威**：线上 DeepSeek 只接受
  `none|minimal|low|medium|high|xhigh|max`，对未知值直接 400
  （`unknown variant`）。早期 `llm-deepseek/catalog.go` 声明的 `off|high|max`
  与之不符且原样转发——在模型选择器里选 "Off" 的会话，之后每一次请求都失败
  （`reasoningEffort` 经 `request/header` 耐久落盘，见 P0-2）。
- **`off` 收敛为内部哨兵**（`openaicompat.EffortOff`），不出网。语义分两层：
  端点**没有**关推理档的（多数 OpenAI 兼容路由）省略 `reasoning_effort` 字段；
  **有**的在适配器里映射成显式值（`llm-deepseek.normalizeReasoningEffort`：
  `off` → `none`）。省略等于沿用服务端默认（推理开着），对选了 Off 的用户是反的。
- **openaicompat 两条路径必须一致**：原先只有 `DefaultReasoningEffort` 分支认
  这个哨兵，`Options.ReasoningEffort` 里的 `off` 被原样发出去——这就是上面那个
  400 的直接成因。现已统一。
- **未知 id 透传**：端点新增 variant 不必改适配器（与"路由转发任意 model id"
  同一取向）。
- **连带纪律**：推理 token 计入 `MaxTokens`。任何小预算的辅助调用（标题、
  摘要类）不显式关推理，会在吐出第一个字符前就以 max-tokens 结束。

### 11.5 Web 子系统

dsh `packages/web/**` 在 go-harness 落地为五个独立 cordis 插件：`core/web/`、
`core/web/tool-web/`、`core/web/web-search-deepseek/`、`core/web/web-fetch-http/`
（另有 go-harness 独有的 `core/web/web-download-http/`）。整体结构、选择语义、错误码与 dsh 一一对应。

#### 与 dsh 的有意差异

1. **`web_fetch` tool 层提供 `format` 参数**：`text | markdown | html`，默认
   `markdown`。provider 仍返回 raw HTML（与 dsh 一致），format 转换在 tool 层做——
   `markdown` 走 `JohannesKaufmann/html-to-markdown`（开 GFM tables / strikethrough），
   `text` 走 goquery 去 script/style 后规范化空白，`html` 原样 passthrough。这是
   go-harness 的扩展（dsh 始终转 markdown），让模型在 grep / 精确结构 / token 预算
   之间做选择。schema 与 dsh 的 `format` 不在同一 namespace，frontend 通过未知字段
   兜底忽略。

2. **`web_download` 是 go-harness 独有**：dsh 没有这个工具。落地为
   `core/web/web-download-http/`（streaming 落盘 provider）+ `core/web/tool-web/download.go`
   （model-facing 工具，引用 `*fs.Local.ResolveCallPath` 做 workspace 限定）。
   SSRF / 同源 redirect / 公网 IP 钉死从 fetch-http 共享（`core/web/webhttp/`）；
   差异是任意 MIME 接受、100 MiB 默认 cap、partial 文件在错误时清理。

3. **Bing provider 已移除（2026-10-07）**：曾用 `enetx/surf`（utls Chrome 指纹 +
   http2/3）抓 Bing 公开 HTML，连带 enetx/g、quic-go、utls、brotli 等，实测占
   ~14 MiB 二进制。代码层模拟浏览器总会被反爬识破而失效；未来改为驱动真实浏览器
   执行搜索（尚未实现）。

4. **SSRF 防护 v1 简化**：仅做 URL 字面 IP 检查 + `net.Resolver.LookupIPAddr`
   后过滤 `IsLoopback/IsPrivate/IsLinkLocal/IsMulticast/IsUnspecified`。未做 dsh
   `ipaddr.js` 那样的 NAT64 探测 / 双栈优先级判定。`http.Transport` 的 `DialContext`
   把连接钉死在已校验的 IP 上，避免 DNS rebinding 绕过静态检查（见
   `core/web/web-fetch-http/provider.go` 的 `pinnedDialContext`）。

5. **两个 settings 命名空间 + 顶层 selector**：
   - `web.searchProvider`: `"deepseek-official"`（唯一值，保留 union 形状以便日后加 provider）
   - `web-search-deepseek`: `{ apiKeyEnv, baseURL, model, apiVersion, maxTokens, maxUses }`
   `settings-controller/plugin.go` 的 wire namespace 装配容忍插件已注册过同名命名空间
   （这之前会把 namespace 从 settingsExposed 里跳过，是个 bugfix）。

5. **DeepSeek provider 的 `$DEEPSEEK_SEARCH_BASE_URL`**：与 llm-deepseek 用的
   `$DEEPSEEK_BASE_URL` 不同（前者走 Anthropic 兼容 `/messages`，后者走 OpenAI
   兼容 `/chat/completions`），所以单独命名。如未设该环境变量，provider 用
   `https://api.deepseek.com/anthropic/v1` 作为 fallback。

6. **没有 `web-search-exa` / `web-search-perplexity`**：按 P2 优先级暂未移植。
   dsh 的 seam 支持多 provider 并存，所以以后补上不会破坏现有结构。

7. **前端 `WebProviderCard`**：dsh 原版 `ui-settings-plugins` 里的 WebSearchCard
   硬编码绑在 `web-search-deepseek` namespace，没有"切换 provider"的 UI。go-harness
   在 dsh 源里加了一张新卡片 `WebProviderCard`（`packages/client/ui-settings-plugins/
   src/client/WebProviderCard.tsx` + `web-provider-card-controller.ts`），绑到 `web`
   namespace，通过 `selectField` + 同一套 CardForm/PluginCard 框架承接，沿用插件
   tab 的 save/discard 校验链（settings namespace 已经在 backend 暴露并带 schema，
   settings.update 走统一 revision fence）。tsdown 重建
   `packages/client/ui-settings-plugins/lib/client.js` 后拷到 `go-harness/web-dist/
   plugins/ui-settings-plugins/client.js`。这一改在 dsh 仓库侧落地，将来 dsh
   推出新版 webdist 时可直接合入。

#### 已知风险

- 无（Bing 抓取的脆弱性与 surf 依赖膨胀随 provider 一并移除）。

### 11.6 schedule

dsh `packages/schedule/schedule`（~2,140 LOC / 10 源文件）移植到 `go-harness/core/schedule`。核心要点：

- **S0 — `Agent.RunMaintenance` seam**：新增 `core/agent.Agent.RunMaintenance(fn func(ctx) (bool, error)) (bool, error)` + `ErrMaintenanceBusy`。ReactLoopAgent 把 `status string` 改为 `phase phaseKind`（idle / running / maintenance），`Status()` 仍输出 `"idle"`/`"running"`（维护期折叠为 idle — `core/agent-loop/loop.go:107`）。10 个 stub agent 全补齐。10 个新测试含 race detector 全绿。
- **S1 — domain 纯函数层**（`types.go` / `errors.go` / `domain.go`）：10 个 dsh 错误码常量；`ScheduleID` typed string；`ScheduleRecord` 用单 struct + `Kind` discriminator 闭合 union；`FoldScheduleEvents` 接收 `[]session.Event`；正则 `(?!0000)` 用 `matchUTCInstant` helper post-check 替代（Go regexp 不支持 negative lookahead）。23 单元测试全绿。
- **S2 — persistence facade + transaction**：`Store.Flush(ctx, *session.Session) error` 同步屏障；`ScheduleFlusher` interface；`runScheduleTransaction` per-agent `sync.Map[*Agent]*sync.Mutex` 序列化（替代 dsh WeakMap tail）。10 单元测试全绿。
- **S3 — projection 全路径覆盖**：`ScheduleProjectionDefinition{Key:"schedule", StateVersion:2}`；`projectionValues` snapshot 列表加 `schedule` key；9 个 wire 路径（live list / history / control baseline / follow snapshot / push frame init / broadcaster / api-session/added / cold list / persisted）自动跟随。6 单元测试全绿。
- **S4 — tools + runtime + plugin lifecycle**：3 个 tool `schedule_create` / `schedule_list` / `schedule_delete` 通过 `core/tools.ToolRuntime` 注册（agent-scoped）；`ScheduleRuntime` per-agent 串行 worker goroutine + `time.NewTimer` + `MaxTimerDelayMs=math.MaxInt32` chunk；Cordis `agent/created`（Global:true）+ `agent/status` idle listener。11 单元测试全绿。
- **S5 — boot wire-up**：`boot/register.go` 加 `_ "go-harness/core/schedule"`；`cordis.yml` 加 schedule entry；`contract_dump_test.go` 加 entry；`docs/plugin-port-manifest.md` 加 §2.22。

**已知 trade-off**：

- **invariant 包通用化延后**：runtime 自己 catch `ScheduleLogError` 设 `faulted = true`（memory `boot/register-blank-import` 风格的"先把功能跑起来，包留给后续"）。
- **timer goroutine + 多 goroutine race**：runtime 自己开串行 worker goroutine；timer fire 只 `requestDrive()` push request，不直接调 driveOnce。mirrors dsh 单线程 setTimeout 自然串行（intent doc §6.6）。
- **at-least-once 边界**：followup 入队 → dispatch append 之间崩溃窗口由 resume 重放（`corrupt_schedule_log` 兜底；invariant pre-append 校验可在未来加入）。
- **`servicePersistence` 服务 key**：cordis 用裸字符串 `"sessionPersistence"`（`core/session-persistence/persistence.go:585`），与 jobs 的 `ServiceName` 常量风格不一致。schedule facade 走 `cordis.GetAs[*persistence.Store]`。
- **wire-diff 跟踪盲区**：wire-diff 工具只比 4 类（rpcMethods / events / settings / tools）；projection keys 不在比；session events（如 `schedule/change`）不在比。验证改用 `wirecheck-phase1.mjs` + 真机 fixture 录制（dsh `<->` go jsonl 比对）。

### 11.7 attachment / 图片输入

链路：浏览器 `session.prompt` 的 image part → `core/attachment` seam +
`attachment-local` 存储 → `llm.ContentBlock` image 载荷 → 三个 encoder
（openaicompat / openairesponses / anthropicmessages）的 user 路径。实施坑：

1. **seam 不能 pre-Provide nil sentinel**：loader 的 `Provide` 拒绝同 key 二次
   注册，seam 占了 key 后 `attachment-local` 的 Apply 报错被 loader 吞掉，
   `Provider(ctx)` 永远 nil。seam 的 Apply 是 no-op，由 `attachment-local`
   单独 Provide，且其 `Inject` 不能含 `"attachment"`。file-reference 同坑同修法。
2. **ContentBlock 不能加 `Name`**：与工具调用块 `CallName` 撞 `json:"name"`。
   image name 放 `ImageAttachmentRef.Name`（dsh 也放在 `attachment.name`）。
3. **wire 字段是 `mediaType` 不是 `mime`**：tag 写错时 decode 丢字段，admission
   按 mime 白名单直接拒。
4. **ImageBlock.Type 是字面量 `"image"`**：用联合类型会序列化成
   `{"type":{...}}`，前端 zod 拒掉后整个 image block 静默丢失。附件放
   `Attachment *ImageAttachmentRef` 子对象（nil → `null`，dsh decoder 跳过）。
5. **encoder 的 user 路径必须迭代所有 block**：旧代码只读 `Content[0].Text`，
   多 block 丢内容、image 变空串。assistant 路径只有 text + tool-call。
6. **base64 canonical 校验**：decode 再 encode 比对（dsh 同款），挡住前缀空格等
   非 canonical 写法（`TestAdmitPromptContent_NonCanonicalBase64Rejected`）。
7. **losslessjson 解出来是 map，类型的 MarshalJSON 不会触发**：日志里的
   `llm.Message` 再读回是 `map[string]any`，通用 map 编码会把嵌套形态覆盖回
   flat 形态，前端把 image 渲染成"附加内容块"。`serializeEventForFollow` 对
   `user/message` / `assistant/message` 走 typed 路径（反解为 `llm.Message` 再
   `json.Marshal`）；`UnmarshalJSON` 同时接受嵌套与旧 flat 形态，老日志不失效
   （`TestSerializeEventForFollow_ImageNestedShape`）。

### 11.8 workspace-files / fs-observation-policy

- **version = `<mtime_ns>:<size>`**：dsh `FsVersion` 是 opaque string。两维缺一
  都会漏（zero-byte rewrite / 等长覆盖）；同一秒内两次写可能同 version 被
  `FS_STALE_VERSION` 拒，人工编辑场景可忽略，要严格 parity 再换递增 counter。
- **`fs/write-intent` / `fs/edit-intent` 走 `cordis.Waterfall`**：policy 是 listener，
  其他插件可前插 override；无 listener 时退化为 `createIfAbsent` 默认值。
  `fs/observed` 走 emit（多消费者 cache）。
- **wire 字段是 `workspaceFileScopeId: SessionId`**，不是 dsh 内部的
  `WorkspaceFileScope` 对象。`resolveScope` 三段 fallback：live `header.cwd` →
  `sessionPersistence.stat(sid).header.cwd` → `sandboxPolicy.workspaceRoot`。
- **必须用 per-call `fs.NewLocal(root)`**：插件级 `c.fs` rooted at `.`，与会话
  cwd 通常不同；用 `c.fs.Stat(abs)` 会把 workspace 内的绝对路径判为越界。单测用
  `t.TempDir()` 恰好与 workspaceRoot 同路径掩盖了此 bug，真机才暴露。
- **ownerKey = `agent:<AgentID>`**：替代 dsh `WeakMap<Actor, ...>`。
- **changes 流：1 订阅 = 1 `cordis.On(fs.Observed)`**：root 外事件丢弃；
  channel 容量 64、满则丢（dsh 容忍，下次 page 重读）。listener 异步挂载，测试里
  emit 早于挂载会丢事件；listener 只做非阻塞投递，不会卡住 Emit 的树级锁。
- **`createIfAbsent` 用 `O_EXCL`**，不能只用 `O_CREATE`（会覆盖已有文件）。

### 11.9 plan mode

plan mode 是一个 per-session 的**单一投影 key `plan`**，由 log-only 事件
`plan/mode { active: bool }` 折叠而来：active 时往 system prompt 注入
`plan:policy` 软章节（不改工具 / 沙箱 / 审批策略），并暴露恒定的
`exit_plan_mode` 工具让模型提交方案等用户批准。

- 没有独立 RPC 命名空间：UI 走既有 `commands.execute('/plan …')` +
  `userQuestions.answer`。
- 没有 turn-enclosure：`plan/mode` 是整值替换，不是 per-turn 边界。
- 不阻断 turn：只做 soft guidance，硬阻断归 sandbox + approval policy。
- 唯一 hook 点是 `agent/pre-step` waterfall；触发源是用户 `/plan` 或模型
  `exit_plan_mode`。

### 11.10 其他移植期沉淀（仍然成立的）

- **projection cells 用 `reflect.DeepEqual`** 替代 dsh 的 `Object.is`；不做
  viewSchema 校验，持久化时由 storage-domain 的 FieldSpec 校验。
- **token 计数读 `json.Number`**：losslessjson 把数字保留为 `json.Number`，从
  event.data 取 inputTokens/outputTokens 必须用 `losslessjson.Int`，不能断言 `int`。
- **Go `regexp` 不支持零宽断言**（`(?=…)` / `(?!…)`）：commands 的 parseCommand
  手工检查尾字节是否空白；schedule 的 `(?!0000)` 用 helper 事后校验。
- **Windows 上目录句柄 `Sync()` 报 ACCESS_DENIED**：attachment-local 等落盘代码对
  目录 fsync 走 no-op。
- **ripgrep 内嵌**：`go:embed` + per-platform `rgbin_*.go`（build tag 选平台），
  `rgbin_unsupported.go` 让测试在无内嵌平台优雅跳过；当前只内嵌 Windows-amd64。
- **jobs ↔ subagent 装载顺序**：tool-subagent 的 one-shot 后台分支把工作包成
  `jobs.JobStart.Run`，必须晚于 jobs-local 注册；jobs 缺失时按 dsh 逐字报
  `background jobs unavailable: …`。
- **agent-presets 装载顺序**：必须晚于 `agents` + `sessionProjections`；只挂到
  standard preset 的 `agent.cordis.yml`，不挂 host composition（会重复注册）。
  当前只随附 standard preset，user CRUD 与其余 3 个 shipped preset 未做
  （manifest §2.18）。
- **子代理模型选择的 Go 适配**：直接读 `agent.Options()`（替代 dsh
  `parentAgentOptionsForDelegation`）；无 `providerRouteDefaults` seam；preflight
  用 `ResolveModelInfo`，不校验 reasoningEffort；策略解析三层 fallback：会话
  projection → 父会话 projection → live settings。启用 `modelSelectionSettings`
  但缺 `subagent-model-selection-settings` 时在 Apply 阶段直接失败。
- **工具执行期间不得写 `user/message`**：插件要给模型补上下文，挂到
  `tools.PostExecuteRequest.AdditionalContexts`（dsh `additionalContexts`）；
  agent-loop 在 tool/result 之后把它 splice 进 next-step inbox **并发 steerCh
  信号**（runTurn 只在 steer 信号时认领，漏发 = 回合空转）。夹在 tool_calls
  与其结果之间的消息会被 DeepSeek 以 HTTP 400 拒绝且会话从此中毒。
- **LLM 错误码用 dsh 字面值**：`QUOTA`（前端额度提示只认它）/ `TRANSPORT` /
  `SERVER` / `RATE_LIMIT` / `INVALID_REQUEST` / `CONTEXT_WINDOW_EXCEEDED`（仅当
  错误文本匹配 dsh 的溢出措辞时）；`llm.ErrorForStatus(status, body)`。
  `llm-retry` 默认可重试码已对齐，但**重试本身尚未接线**（provider 失败不触发
  `agent/request-error`，route `retryPolicy` 只解析不执行）。
- **session-query 只有 substring 搜索**：dsh 的 SQLite FTS5 + 双源 reconcile
  未移植（manifest §2.4）。

### 11.11 workflow 运行时（2026-10-04 重写）

语义逐条对照 dsh `packages/workflow/workflow-ptc/src/runtime.ts`（`WorkflowExecution`），
实现换成 Go 形态（`core/workflow-runtime/execution.go` + `bridge.go`）：

- **执行 goroutine 即事件循环**：`Execution.Run` 所在 goroutine 独占 goja VM，
  `select { job := <-jobs; <-ctx.Done() }` 直到脚本 Promise 落定；没有轮询、没有
  时间上限（旧实现 5s 硬上限）。无在途子代理却仍 pending → 报 "never settle"
  而不是挂死。同步段受 `syncTimeoutMs`（`vm.Interrupt`）约束。
- **`agent()` 返回真 Promise**：参数/上限校验失败也是 reject（dsh 中 agent 是
  async）；每个子代理在自己的 goroutine 里 `slot（chan 信号量，FIFO）→
  StartAgent → agent-start → Await(ctx) → agent-end → Dispose → 释放 slot`，
  结果经 channel 回投循环再 resolve。structured 值走 `JSON.parse` 进 VM
  （lossless `json.Number` 不能直接 `ToValue`）。
- **`parallel` / `pipeline` 是 dsh 源码的 JS 版**（`Promise.all` + 逐项
  try/catch），闭包捕获 Go 侧 `isFatal` / `fail` / item cap，脚本无法替换；
  并发由 goroutine 自然获得。旧实现同步调 stage 且不 await 返回的 Promise →
  每项序列化成 `{}`，且逐项串行。
- **致命错误不可伪造**：宿主铸造的 JS Error 记录在 `map[*goja.Object]*WorkflowError`，
  按身份判定（dsh 的跨 realm `instanceof`）；脚本自造同形对象只会被置 null。
- **取消优先**：ctx 取消时子 goroutine 可能先以 AGENT_RESULT reject；循环每次
  出队后先判 ctx，结局恒为 CANCELLED。
- 子代理失败（非 completed / 要 schema 却未捕获）→ `null` + `agent-end failed`；
  Await 出错 → AGENT_RESULT（致命）；脚本 reject → stopReason error（旧实现误报
  completed）。
- `workflow-worker` 读插件 config（provider / maxConcurrentAgents（0 = dsh 自动
  `min(16, max(1, 核数-2))`）/ maxTotalAgents / maxItemsPerCall / syncTimeoutMs /
  disposeGraceMs）。`core/workflow-subagent-bridge` 仍是未接入的占位包。
- **Go 方法不可见（构建期补丁）**：`task build-binary` 经 `scripts/modpatch` 应用
  `patches/goja-noreflectmethods.patch`，goja 不再通过反射把 Go 结构体方法暴露给
  JS（字段仍可见）。原因：goja 的 `reflect.Type.Method` 从其自身 init 起就可达，
  会让链接器对整个二进制关闭死方法消除（lark SDK 数万生成方法因此全进二进制，
  ~16 MiB）。bridge 只交给 VM map / 字符串 / `func(goja.FunctionCall)` / Promise，
  不受影响；新增 VM 绑定时不要依赖 Go 方法（用 `func(goja.FunctionCall)` 包一层）。

## 12. 风险与对策

| 风险 | 对策 |
|---|---|
| 调度器锁纪律被违反（监听器/fallback 阻塞） | 核心插件 Apply/监听器零阻塞；阻塞操作一律锁外（§3.1 模式） |
| lossless JSON 破坏会话日志不变式 | Phase 0 定型 `util/losslessjson` + 大整数/高精度浮点测试 |
| TS async waterfall ↔ Go 同步 waterfall 语义差异 | 注册器+回调模式替代 await 中间件；需要时扩展 gocordis |
| 事件作用域语义（不冒泡）差异 | §3.3；agent 事件全链路测试校准 |
| 行为漂移 | 事件词汇/服务名一致 → 同 prompt 双跑 diff 作为验收手段 |
