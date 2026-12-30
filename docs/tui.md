# GoHarness CLI / TUI

[首次使用](getting-started.md) · [Windows 构建](building.md) · [测试](testing.md)

go-harness 的终端界面（TUI）版本：交互与体验尽量贴近 Claude Code，渲染用
[go-tui](../internal-deps/go-tui)（本地 fork，GSX 模板 + flexbox + 响应式 State），
会话复用 typert 接口。快捷接入仅在本地进程内使用凭证服务和模型适配器。

下文保留终端实现与设计背景。日常操作见「使用」。

## 0. 使用

完整解压统一包并退出使用同一数据目录的桌面版后，双击 `go-harness.exe` 或在项目目录执行 `go-harness` 即进入 TUI，等同于 `go-harness tui`。续聊使用 `go-harness tui -continue` 或 `go-harness tui -resume <id>`，演示使用 `go-harness demo`。默认读取 EXE 旁的 `cordis.tui.yml` 及其同目录的 `cordis.yml`。默认关闭 Web 静态前端和 MiniMax MCP。在自定义 TUI 配置中把 `mcp-minimax` 补丁改为 `disabled: false` 可按需启用。源码运行示例如下。

```bash
go run ./cmd/go-harness -config cordis.tui.yml tui              # 新会话（当前目录）
go run ./cmd/go-harness -config cordis.tui.yml tui -continue    # 继续当前目录最近的会话
go run ./cmd/go-harness -config cordis.tui.yml tui -resume <id> # 恢复指定会话
go run ./cmd/go-harness tui -attach 127.0.0.1:3080              # 连接已运行的 serve
```

| 按键 / 命令 | 作用 |
|---|---|
| Enter / Ctrl+J / 行尾 `\` | 发送 / 换行 / 换行（忙碌时发送 = 排队） |
| Esc / Esc Esc | 中断当前回合 / 回退到更早的提示（`session.fork`） |
| Shift+Tab | 模式循环：default → auto-accept（`danger-full-access`）→ plan |
| Ctrl+O / Ctrl+T | 展开工具输出与思考 / 显示隐藏 todo |
| ↑ ↓ / PgUp PgDn / 滚轮 | 提示历史 / 滚动 |
| `/` `@` | 命令菜单 / 文件引用补全 |
| /connect 或 Ctrl+G | 本地连接模型。Ctrl+G 保留当前输入 |
| `/resume` `/rewind` `/agents` `/rename` `/copy [N]` `/model` `/schedule` `/jobs` `/help` `/clear` `/exit` | 本地命令；其余 `/plan` `/permission` `/goal` `/compact` 等走 `commands.execute` |
| Shift+拖拽（macOS: Option+拖拽） | 终端原生选择文本（TUI 开着鼠标上报，普通拖拽只会在页脚提示这一点）；`/copy [N]` 把倒数第 N 条回复的 markdown 原文写剪贴板（OSC 52 + Windows 原生剪贴板） |
| Ctrl+C ×2 / Ctrl+D | 退出 |

### 连接模型

单独输入 /connect，请勿附加密钥。↑↓ 选择服务并按 Enter。DeepSeek 官方仅输入 Key。兼容服务依次填写 API 基址（例如 https://example.com/v1，无需 /chat/completions）、Key、模型 ID。密钥页可直接粘贴单行密钥，免认证按 Ctrl+N。Ctrl+U 清空，Ctrl+B 返回，Esc 取消。远程 attach 请在宿主机本地配置。

核对目标后可选「测试连接」，可能收费。测试中 Esc 停止。选「保存并设为默认」与同一用户目录下的 Desktop 共享，已有独立选择不变。若提示已有密钥，再次保存才会替换。托管文件 .credentials.yaml 在确认页显示实际路径，本地明文存储。优先级从高到低为启动环境、托管文件、工作目录 .env、用户目录 .env。环境变量需修改或移除后重启。

/model 可搜索模型。选择模型会固定当前会话并尝试更新共享默认。其他独立会话不变。「恢复使用共享默认」仅解除当前覆盖。缺密钥等本地拒发会尽量保留输入，按 Ctrl+G 修复后主动重发。请求已发出时请先核对历史和工具执行结果，可按 ↑ 找回提示。分享旧日志前检查并遮盖敏感内容。

日志：`$GOHARNESS_HOME/logs/tui.log`（`GOHARNESS_TUI_LOG=debug` 开启诊断，不记录输入字符）。修改 `.gsx` 后跑 `scripts/tui-generate.sh`。

---

## 1. 已定结论

| 决策 | 结论 |
|---|---|
| 接入路线 | **方案 A + 可替换传输层**：TUI 与后端同进程，通过 typert-gateway 的进程内通道调用 RPC / 流 / 事件；`Transport` 接口留出 WS 实现（以后 `--attach` 连 `serve`） |
| 渲染模式 | **只做全屏**（alt screen + 自管滚动区，即 go-tui 26 号 demo 的方式），不做 inline |
| 代码位置 | go-harness 仓库内 `tui/`；go-tui 通过 `go.mod` `replace` 指向本地 fork |
| 插件化程度 | **紧耦合**：只有 1 个 cordis 插件 `tui`；内部是普通 Go 包，界面集中在一组 `.gsx` 文件 |
| 启动配置 | 专用 `cordis.tui.yml`；子命令 `go-harness tui` |

功能裁剪不靠前端插件开关：后端 yml 没装某个 controller，网关里就没有它的方法，TUI 启动时
按 `gateway.Methods()` / `StreamMethods()` 探测能力，对应面板与斜杠命令自动隐藏。

---

## 2. 架构

```
┌──────────────────────── go-harness tui 进程 ─────────────────────────┐
│ cordis 插件树（cordis.tui.yml）                                        │
│   session / agent-loop / tools / ... / typert-gateway / *-controller   │
│        ▲ RPC (LookupHandler)   ▲ 流 (LookupStream)   ▲ $events / host 帧│
│        │                       │                     │                 │
│ ┌──────┴───────────────────────┴─────────────────────┴──────────────┐ │
│ │ tui/client  （纯 Go，不依赖 go-tui，可单测）                       │ │
│ │   Transport{Call, Open, Events} ── inproc 实现 / ws 实现（以后）   │ │
│ │   Store：会话列表、当前会话 SessionState、审批/提问队列、能力探测  │ │
│ │   SessionState：follow 快照 + event 归并 + assistant-stream 归并   │ │
│ └──────────────────────────────┬────────────────────────────────────┘ │
│                                │ 变更通知（chan，非阻塞）              │
│ ┌──────────────────────────────┴────────────────────────────────────┐ │
│ │ tui/view  （go-tui，GSX 集中描述界面，只读 client 的状态快照）     │ │
│ └───────────────────────────────────────────────────────────────────┘ │
│ tui 插件：Inject typertGateway，提供服务 "tui"；cmd 在主 goroutine Run │
└────────────────────────────────────────────────────────────────────────┘
```

### 2.1 进程内通道（inproc Transport）

| 能力 | 实现 | 说明 |
|---|---|---|
| RPC | `Gateway.Invoke(method, payload)`（新增的薄封装，内部即 `LookupHandler` + `h(g.ctx, payload)`） | payload 用顶层 flat 形态（`DecodeEnvelope` 两种都接） |
| 流 | `Gateway.LookupStream(endpoint)` → `h(payload, abort, write)` 在独立 goroutine 跑 | `session/follow`、`session/control` 等 |
| 事件 / waterfall | `GlobalEventForwarder().Subscribe(writeFrame)` 收 `emit` / `waterfall` 帧；`AnswerEvent(eventId, "result", value, "")` 回答 | 审批 `approval/request`、提问 `user-questions/request`、`api-session/*`、`schedule/changed` |

**背压纪律**：`PublishHostFrame` 对订阅者是阻塞写（防丢帧），因此 client 层的流 goroutine
必须只做"解码 + 入无界队列"，绝不能同步等 UI；UI 通过 `tui.Watch(chan)` 在主循环里取。

### 2.2 关键 wire 形态（来自 session-controller / agent）

- `session.create {sessionId?, cwd}` → `{sessionId}`
- `session.prompt {sessionId, requestId, content:[{type:"text",text}]}` → `{accepted:true}`
- `session.cancel {sessionId}`、`session.list {}` → `{items:[{sessionId, updatedAt, running, title…}]}`
- `session/follow {address:{kind:"session", sessionId}, maxMessages}` 帧：
  - `snapshot {header, cursor, records:[{type:"event", event}], hasMore, projections:{asOfSeq, values}, assistantStream}`
  - `event {sessionId, seq, event:{seq,time,type,data}}`
  - `assistant-stream {frame:{type:start|chunk|end, attemptId:"<sessionId>:<n>", revision, index, chunk, outcome}}`
- 事件类型：`user/message`、`turn/start|end`、`step/start|end`、`assistant/message`（content 块：`text` / `reasoning` / `tool-call`）、
  `tool/call {callId,name,arguments}`、`tool/result {callId,name,message,value}`、`todo/write {todos}`、`session/title`、`system/message`…
- chunk：`block-start{index,blockType}`、`text-delta` / `reasoning-delta {index,text}`、`tool-call-delta`、`block-end`、`usage`、`finish`
- 审批 waterfall：`{type:"waterfall", event:"approval/request", eventId, agentId, request:{toolName, callId?, reason?}}`，
  回答为裸字符串 `allowed-once | rejected | cancelled`
- 提问 waterfall：`event:"user-questions/request"`，request `{requestId, agentId, questions:[{id, question, header, options[{label,description}], multiSelect}]}`，
  回答 `{answers:[{id, selected:[label…], custom?}]}`

### 2.3 目录结构

```
go-harness/
├── cmd/go-harness/        # 新增 `tui` 模式（-resume <id> / -continue）
├── cordis.tui.yml         # TUI 专用配置：webserver 端口 0、去 frontend-static、加 tui
├── tui/
│   ├── plugin.go          # 唯一 cordis 插件 "tui"
│   ├── run.go             # Host.Run：日志改写到文件、建 App、阻塞直到退出
│   ├── client/            # 纯 Go：transport / inproc / wire / session / store
│   └── view/              # go-tui：*.gsx + 生成的 *_gsx.go + 辅助 .go
```

GSX 生成：`go run github.com/grindlemire/go-tui/cmd/tui generate ./tui/view/...`（与 fork 版本一致），
生成的 `*_gsx.go` 入 git。

### 2.4 全屏模式要点

- 消息区是 `overflow-y-scroll` 容器 + sticky-bottom（demo 26 做法）。
- 长会话：只渲染最近 N 轮，向上滚到顶时用 `session.history` / `turnWindow` 分页加载更早内容。
- 鼠标捕获会挡住终端原生选中复制：提供快捷键切换鼠标捕获。
- 日志一律写 `$GOHARNESS_HOME/logs/tui.log`，不能碰 stdout/stderr。

---

## 3. 分阶段计划与验收

每阶段：实现 → `go test ./tui/...` + `go vet` 全绿 → 无头渲染断言（`tui.Sprint` 渲染到字符串）→
真实进程冒烟（mock 适配器）→ 更新本文「进度」→ 进入下一阶段。

### S0 骨架与通道
- go.mod 引入 go-tui（replace 本地 fork）；`tui` 插件 + `cordis.tui.yml` + `go-harness tui` 子命令；日志改写文件
- gateway 新增 `Invoke`；`client.Transport` + inproc 实现
- `client.SessionState`：follow 快照 / event / assistant-stream 归并为消息列表（用户、助手文本、思考、工具调用）
- 最小界面：标题栏、消息区（流式文本）、输入框、状态栏
- **验收**：client 单测（假 Transport）+ 真插件树集成测试（mock LLM：create → prompt → 收到"（mock）我收到了：…"）；真进程启动不崩、退出恢复终端

### S1 单会话 MVP（Claude Code 观感）
- 助手消息 Markdown 渲染；`✻ Thinking` 可折叠；`● Tool(args) ⎿ 结果` 工具块（bash / 编辑 diff / 读文件 / todo_write 专门渲染，其它通用）；Ctrl+O 展开/折叠
- 审批对话框（1 允许 / 2 拒绝，Esc 取消）；ask-user 问答框（单选 / 多选 / 自定义）
- 忙碌 spinner（动词 + 计时 + token），Esc 中断（`session.cancel`），错误显示
- 状态栏：模型、上下文 token、工作目录
- **验收**：归并测试覆盖 tool/call→result、审批 waterfall 往返（mock "执行" 触发 bash 审批）、ask-user 往返；无头渲染快照

### S2 会话内交互
- 斜杠命令：`commands.list` 补全菜单 + `commands.execute`；本地命令 `/help /clear /exit`
- 权限模式 Shift+Tab 循环（permission presets / plan 模式），状态栏显示；ExitPlanMode 计划审批
- todo 面板（Ctrl+T）；忙碌时消息排队（`session.updateQueue` / steer）；`/compact`
- `@文件` 补全（`fileReferences.list`）
- **验收**：对应 RPC 往返测试 + 渲染快照

### S3 多会话与子智能体
- `/resume` 会话选择器（`session.list`）、`-resume <id>` / `-continue` 启动参数、新建会话、重命名、fork 回退
- subagent：`● Task(...)` 嵌套块实时进度；进入子会话记录（follow 子会话地址），Esc 返回
- **验收**：切换会话重放历史正确；subagent 进度帧归并测试

### S4 goal / schedule / jobs / 模型
- goal 进度（状态栏 + `/goal`）；schedule 列表 overlay + 到点提醒；后台 jobs 指示与管理；`/model` 选择器
- **验收**：各 controller RPC 往返 + 渲染快照

### S5 收尾
- WS Transport（`-attach`）；主题、快捷键表；文档与 README 更新

---

## 4. 实现约定（踩坑沉淀）

| 约定 | 原因 |
|---|---|
| 会话归并只用 durable `event` 帧（`assistant/chunk` 也是 durable 事件），不消费 `assistant-stream` 帧 | chunk 事件按 seq 有序且必达；`assistant/message` 落地时丢弃本 step 的 live 行，替换为终稿 |
| `tool/result` 两种形态都要认：`role:"tool"` 消息直接带 text + 消息级 `isError`；或 `tool-result` 块嵌套 content + 块级 `isError` | 审批拒绝走前者 |
| Root 只实现一个 `KeyMap`：`OnStop(AnyKey, route)` 统一路由 | 有根组件时 go-tui 不走 `WithGlobalKeyHandler`；已挂载且聚焦的 `<textarea>` 的 Esc/Enter 绑定优先级最高，会抢走 Esc（失焦）。所以 Composer 持有**未挂载**的 `TextArea`，按键由 Root 转发 |
| 硬件光标：`WithTextAreaVirtualCursor(false)` + `WithPostRenderHook` 里 `SetCursor` | 原生闪烁，IME 候选框跟随光标（demo 25 做法） |
| 键盘事件后必须 `MarkDirty` | hint / expanded 等是普通字段，不是 `State` |
| 根组件不会被调 `Init()`（只有挂载的子组件会） | 初始会话在 `Host.Run` 里 `root.Start()` |
| `<markdown>` 是挂载组件，只能出现在 struct 方法模板里 | 纯模板里用 `mdCache` 自管 `*tui.Markdown`，通过"绑定空 `<div>` 再往里 AddChild"嵌入（GSX 只认元素型 `:=` 绑定可 `{x}` 嵌入；`if` 分支内不能 `:=`） |
| 文本 span 的前导空格会被吃掉 | 缩进一律用 `pl-N` |
| flex 行里会换行的子元素必须加 `min-w-0` | go-tui 把 auto `min-width` 解析成文本完整固有宽度，不会收缩；结果是预留了多行高度但只画出第一行 |
| 粘贴：go-tui 无 bracketed paste | Enter 若在上一个字符 8ms 内到达，视为粘贴换行 |
| `go test` 下沙箱 runner 会 re-exec 测试二进制（`confine`） | 测试包 `TestMain` 分派 `confine`；本机 confine 跑 shell 会挂起（与 TUI 无关，生产二进制同样），审批测试走拒绝分支 |
| ConPTY 会吞掉 `?1049h`（备用屏切换） | 真终端冒烟以退出码为准 |
| `Gateway.Invoke` 遇 `OmitValue` 返回空值（不是 `{}`） | 与 HTTP 面 `okValue` 一致；`commands.execute` 未知命令即依赖它 |
| 控制台标题（`view/title.go`）：主会话回合进行中 `◐/◑ Go Harness` 每秒翻转，闲置 `✳ Go Harness`；跟随 `store.Conv` 而非正在查看的子代理 | 由 120ms `tick` 驱动、变了才写（OSC 0 走 `WriteDirect`，与帧刷新同在 UI 循环）；退出时恢复原标题（Windows `Get/SetConsoleTitleW`，其它平台 xterm 标题栈 `CSI 22/23;0t`）；e2e `title` 场景从 ConPTY 输出解析 OSC 断言 |

验证工具：`go test ./tui/...`（含真插件树集成测试，mock 模型）；`go run ./cmd/tui-e2e [-v] [-keep] [-scenario x]`
（ConPTY 里跑真二进制 + 自带最小 VT 屏幕仿真，按屏幕文字断言；`GOHARNESS_TUI_LOG=debug` 开启诊断，不记录输入字符）。

### 4.1 长会话性能：transcript 虚拟化（2026-10-15）

go-tui 每帧（按键、120ms spinner、流式 chunk 都会触发）重建整棵元素树并全量布局，没有增量：
单帧耗时随会话长度线性增长，1000 轮合成会话 ≈ 2.4 s/帧。两层修复：

| 层 | 做法 | 位置 |
|---|---|---|
| L0 常数项 | `IntrinsicSize` / `HeightForWidth` 按布局 pass 记忆化（原先每层多次递归整棵子树并重新折行）；顶层滚动容器的子元素不再在 flex pass 里白排一遍（渲染时 `layoutScrollContent` 会按无限高重排）；`RuneWidth` ASCII / CJK 快路径 | go-tui `920e0a0` |
| L1 虚拟列表 | 只给视口 ±1 屏内的行建元素，其余由上下两个定高占位块代替；行高按 (内容身份, 宽度, expanded) 缓存（字符串按底层指针+长度识别，O(1)），subagent 行依赖子会话状态每帧重测；滚动框内容总高度不变，所以 go-tui 的滚动 / 滚动条 / 跟随到底逻辑不动 | `tui/view/virtual.go`（`@VirtualTranscript(r)`） |

1000 轮：2434 ms → 141 ms（L0）→ ~1.5 ms/帧（L0+L1）。首帧与改宽度时所有行重测一次（1000 轮 ≈ 190 ms，一次性）。

守护：`TestVirtualTranscriptMatchesFull`（虚拟版与 `Transcript` 全量版在多个宽度 / expanded / 滚动位置逐格相同）、
`TestVirtualTranscriptRemeasuresChangedRows`（屏外行内容变了必须重测）、`TestVirtualTranscriptFrameBudget`（1000 轮中位帧 < 15ms）、
`BenchmarkTranscriptFrame`；真机 `go run ./cmd/tui-e2e -scenario long [-turns 150] [-bin 旧二进制]`（opt-in：建长会话后测按键回显与 PgUp/PgDn 重绘延迟，
150 轮：旧 177 / 182 ms → 新 16 / 17 ms，约等于 30fps 帧间隔的一半）。

注意：`Transcript` 模板仍是"全量参照实现"（测试与等价比对用），改行渲染时两边同一份 `ItemView`，无需双改；
单条超长消息（一行内几千行）不受虚拟化帮助，仍按该行全量布局。

子会话监控（`client.Store` 的 Children）要点：

| 现象 | 处理 |
|---|---|
| one-shot（workflow）子先进父 catalog、首步才写 descriptor；此前 follow 被服务端以带内 `{type:"error", code:"subagent/catalog-diagnostic"}` 帧拒绝（dsh 同行为），随后流以无 err 的 End 结束 | store 视 `error` 帧 / 带 err 的 End 为失败：丢弃监控，200ms 后重开，最多 25 次；`childWaiting` 让等待中的子不被每次 update 触发的 `syncChildren` 立刻重开（否则几十毫秒内耗尽额度） |
| inbox 里有子代理回报 / 结算通知（多行） | "queued" 只显示 `source.kind=="user"` 的提示（dsh ChatView 同过滤），且每条截成一行；页脚左侧状态也截成一行 |
| 运行中的子代理 | 页脚右侧 `N agents running`（`Store.Children` 中 Running 的个数） |
| 相邻 Agent 消息 | `agent-message` 渲染为 `[agent-message] Agent <id> sent a message: <正文首行>` |

---

## 5. 风险

| 风险 | 应对 |
|---|---|
| go-tui pre-1.0（本地 fork 已修宽字符 diff / IME 光标） | 发现问题直接在 fork 修 |
| Windows 终端差异（conhost / WT、IME、CJK 宽度、Shift+Enter） | 换行键同时支持 Ctrl+J；冒烟在 WT 下做 |
| 接口是为 React 前端设计的无类型 JSON | client/wire.go 收敛为 Go 结构；归并逻辑集中在 client 层并单测 |
| 宿主帧阻塞广播 | client 流 goroutine 只入无界队列 |

---

## 6. 进度

| 阶段 | 状态 | 备注 |
|---|---|---|
| S0 | ✅ 完成 | inproc Transport + Store/Conversation 归并 + 最小全屏界面；集成测试 2 个（真插件树 mock 回合、审批 waterfall 往返）+ ConPTY 冒烟 `chat` 通过 |
| S1 | ✅ 完成 | Markdown / Thinking 折叠 / 工具专用渲染（Bash、Update diff、Write、Read、Todos）/ 审批对话框 / ask_user 问答框（单选、多选、自定义）/ Esc 中断 / 状态栏（模型 + 上下文）；`session/control` 投影实时更新；e2e `chat`/`approval`/`ask` + 集成测试取消回合 |
| S2 | ✅ 完成 | `/` 命令菜单（本地 + `commands.list`）、`@` 文件补全（`fileReferences.list`）、Shift+Tab 模式循环（default → auto-accept → plan，映射 `/permission` 预设与 `/plan`）、`command/run`+`command/done` 渲染、Ctrl+T todo 面板、inbox 排队显示、计划审批（plan-review intent）；e2e `modes`/`help`。**顺带修复后端 bug**：`exit-plan-mode` 在 Apply 时取 `planMode` 服务，但 cordis.yml 里它挂在 plan-mode 之前 → 审批通过后永不退出计划模式（Web 同样受影响）；改为调用时解析，`TestStorePlanReviewRoundTrip` 锁定 |
| S3 | ✅ 完成 | `/resume` 会话选择器（可过滤）、`-continue` / `-resume`、`/rename`、回退（Esc Esc 或 `/rewind`：`session.fork` 切在上一个 `turn/end`，原提示回填输入框）、子智能体：按 `subagentCatalog` 为每个子会话开 follow 流，父会话 `Task(...)` 行显示实时进度 / `Done (N tool uses · 时长)`，`/agents` 打开子会话记录（Esc 返回）；e2e `resume`/`subagent`/`rewind`/`continue` |
| S4 | ✅ 完成 | `/model`（`session.models` / `session.selectModel`；新会话无显式选择时取 `session.modelCatalog.default`）、`/schedule` 列表 + 确认删除（`schedule/list`/`delete`，`schedule/changed` 刷新）、`/jobs` 列表 + 停止（`job/list` 流 / `job/kill`）、目标条（`goal` 投影）、页脚 ⏰/后台任务计数；e2e `model`/`schedule`/`goal` |
| S5 | ✅ 完成 | WS 传输（`client.DialWS`：HTTP RPC 信封 + `/api/remote.mux` 流 + `$events`/`$events/result`）与 `tui -attach`；e2e `attach`（独立 serve 进程）+ `shipped`（真 cordis.tui.yml 组合启动）；README / testing / scripts 文档、`task tui-e2e` |
| S6 | ✅ 完成（2026-10-04） | 子代理体验：queued 过滤与单行化、`N agents running` 页脚、workflow 子代理监控（重试 + 后端 descriptor/assistant-stream/follow 顺序三处修复）、`agent-message` 渲染；e2e `workflow`（4 个并发结构化子代理、页脚计数）/ `send-message`（子代理 send_message 唤醒父代理） |

### 未做 / 后续

- 主题与快捷键自定义（当前快捷键表固定，见 §0）
- 图片粘贴 / 附件（`fileUploads.upload`）、`terminal-controller` 终端面板
- 长会话向上翻页加载更早历史（当前 follow 首屏 200 条消息）
- 子会话视图里向子智能体发消息（`subagents/prompt`），当前只读
