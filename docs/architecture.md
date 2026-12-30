# GoHarness architecture

GoHarness is a Go port of DeepSeek Harness with a native desktop client. The import path remains `go-harness`. See [origins and licenses](../THIRD_PARTY_NOTICES.md).

## Follow a turn

1. [CLI](../cmd/go-harness/main.go) selects a host and configuration. [Desktop](../desktop) is a separate Go module. [Boot](../boot) resolves the data directory and configuration and assembles the plugin tree.
2. [cordis.yml](../cordis.yml) composes the core services. Mode files include it and apply patches. [gocordis](../internal-deps/gocordis) supplies dependency injection, events and lifecycle. Plugins are compiled in. Adding a Go implementation requires registration and a rebuild.
3. Desktop renders with [MyGo](../internal-deps/mygo). [TUI](../tui) renders with [Go TUI](../internal-deps/go-tui). Both use Typert and shared session state handling. The local clients can talk to their host in process. A remote TUI attaches to an existing server.
4. Follow requests through [Typert](../host/typert), [session controller](../host/typert/controllers/session-controller) and [agent loop](../core/agent-loop). [Model adapters](../llm) stream results. The loop dispatches tools and waits for decisions when required. Session history supports replay and continuation.
5. [ACP](acp.md) exposes sessions and permission requests over stdio JSON-RPC. Protocol messages own stdout. Diagnostics belong on stderr.

## Service boundary

`go-harness serve` uses `cordis.yml` for the Go API. The optional `frontend-static` plugin can serve a separately supplied compatible `web-dist` with the expected boot integration. A missing browser client leaves API use and TUI attachment as entry points. Keep the listener local and review access controls before exposing it. Desktop and local TUI disable static serving in their default profiles.

For a provider change, compare [DeepSeek](../llm/llm-deepseek) and [OpenAI compatibility](../llm/openaicompat). Check streaming, errors, tool schemas, credentials and model selection with a loopback test server before exercising either UI.

## Source map / 模块索引

| 目录 | 说明 |
|---|---|
| `cmd/go-harness/` | 启动器（serve/demo/chat/prompt/resume 模式） |
| `boot/` | 插件注册表、home 目录、loader 挂载 |
| `core/agent` | AgentRegistry + Agent 接口（服务 `agents`） |
| `core/agent-loop` | ReactLoopAgent turn/step 状态机（服务 `agentLoop`） |
| `core/session` | append-only 事件日志 + surface 投影 + surfaceOp 标记（服务 `sessions`） |
| `core/session-persistence` | zstd JSONL 落盘 + checkpoint + resume（服务 `sessionPersistence`） |
| `core/system-prompt` | 有序 prompt 段落组装（服务 `systemPrompt`） |
| `core/tools` | 工具注册 + 执行流水线事件 + todo 工具 + 审批门控点（服务 `tools`） |
| `core/fs` | 文件系统 + workspace 路径约束 + read/write/edit/list 工具（服务 `fs`） |
| `core/shell` | 命令执行器 + bash 工具（服务 `shell`，审批门控） |
| `core/sandbox` | 沙箱模式策略 read-only/workspace-write/danger-full-access（服务 `sandboxPolicy`） |
| `core/storage` | 域作用域 KV 存储（服务 `storage`） |
| `core/settings` | 用户设置服务：分层解析、revision 冲突、观察者（服务 `settings`） |
| `core/settings-file` | 设置文件提供方：YAML/JSON 文档 + 外部编辑热发布（服务 `settings` 提供方） |
| `core/credentials` | 凭据引用 seam：Ref 语法 + Provider 接口 + `credentials/reference-updated` |
| `core/credentials-local` | 文件凭据库：`.credentials.yaml` refs 段，继承环境>托管文件>项目/用户 `.env` 分层，热发布（服务 `credentials`） |
| `core/web/` | ctx.web seam + 顶层 selector（web.searchProvider） |
| `core/web/tool-web/` | `web_search` + `web_fetch` 工具（接 tools runtime） |
| `core/web/web-search-deepseek/` | DeepSeek 官方 /anthropic/v1/messages provider |
| `core/web/web-fetch-http/` | 匿名 HTTP fetch provider（pin DNS 防 rebinding + SSRF 简化策略） |
| `llm/openaicompat` | 共享 OpenAI 兼容 chat/completions 流式核心（消息/工具映射 + SSE 翻译 + HTTP 错误分类），llm-deepseek 与 llm-pi-ai 共用 |
| `llm/llm-pi-ai` | 多 provider 适配器（仅 OpenAI 兼容）：`providers` 字典来自 config 或 `llm-pi-ai` settings 段，热注册；每 route 密钥经 `credentials` 解析 |
| `core/compaction` | 历史压缩 Service Definition：replace 折叠词汇、工具配对配平、引擎接口 |
| `core/compaction-basic` | 压缩后端：token 压力 + 保留尾部 + LLM 摘要 + durable 事务（服务 `compaction`） |
| `core/spill` | 工具输出落盘 Service Definition（服务 `spillStore` 接口） |
| `core/spill-local` | 本地落盘后端：会话作用域私有文件 + 安全命名 + 独占写 |
| `core/spill-policy` | 超限纯文本结果裁剪：head/tail 预览 + 定位 notice（PostHook） |
| `interaction/user-approval` | 审批服务：策略 + 审计 + 工具门控（服务 `approval`） |
| `interaction/permission-presets` | 权限预设：沙箱+审批联动切换（服务 `permission`） |
| `infra/httpserver` | HTTP 服务：路由/升级/fallback/index tap（服务 `webServer`） |
| `host/frontend-static` | 官方前端 SPA 服务 + `__DSH_BOOT__` 清单注入 |
| `tui/` | 全屏终端界面（插件 `tui`；`tui/client` 为纯 Go 的 typert 传输层 + 归并器） |
| `acp/` | ACP agent（插件 `acp-server`，配置 `cordis.acp.yml`，子命令 `go-harness acp`）：ACP 会话 = harness 会话，follow 流 → `session/update`，审批 → `session/request_permission`（服务 `acpServer`） |
| `host/typert` | API 控制器、会话事件和传输层 |
| `llm/llm` | LlmRuntime + StreamChunk 协议 + BlockAssembler（服务 `llm`） |
| `llm/llm-deepseek` | DeepSeek 官方端点适配器（route `deepseek-official`） |
| `llm/llm-mock` | 确定性 mock 适配器（route `mock`） |
| `util/losslessjson` | 无损 JSON 值（json.Number 保精度） |
| `util/sse` | OpenAI 兼容 SSE 流解析 |
| scripts/ | [构建、测试与代码生成](../scripts/README.md) |
