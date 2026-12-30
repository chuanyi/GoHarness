# workspace-controller

对齐 dsh `@deepseek-ai/dsh-api-workspace-controller`。

workspace.\* 一元方法 + workspace/follow stream Remote。

P0-1 范围：

- 从 `host/apiproxy/workspaces.go` 迁出 RPC 部分。
- 从 `gateway_hub.go serveWorkspaceFollow` 迁出 stream端。
- workspace records + state 作为本 controller 的字段，不再借用 gateway 字段。

Inject：`typertGateway, typertRegistry, storage`。

提供：`workspaceController` 服务。