# subagent-controller

对齐 dsh `@deepseek-ai/dsh-api-subagent-controller`。

subagent.\* 一元方法（list/history/prompt/interrupt），状态从 `core/subagent` 派生。

P0-1 范围：

- 从 `host/apiproxy/subagents.go` 迁出。

Inject：`typertGateway, typertRegistry, subagents, sessions, sessionPersistence, agents`。

提供：`subagentController` 服务。