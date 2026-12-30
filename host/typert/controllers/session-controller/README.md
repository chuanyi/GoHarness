# session-controller

对齐 dsh `@deepseek-ai/dsh-api-session-controller`。

session.\* 一元方法 + session/{control,follow} stream Remote + 投影（title/todos/permissions）。

P0-1 范围：

- 从 `host/apiproxy/{sessions.go, session-resume.go, session-title.go, session-export.go, projections.go(子集)}` 迁出。
- 注册 endpoints（unary 走 `typertgateway.Register`，stream 走 `typertgateway.RegisterStream`）。
- 注册 `RemoteDescriptor` 到 `typertregistry`。

Inject：

```
typertGateway, typertRegistry, sessions, sessionPersistence, agents,
permission, settings, llm
```

提供：`sessionController` 服务（供 subagent-controller 等读派生状态）。