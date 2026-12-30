# settings-controller

对齐 dsh `@deepseek-ai/dsh-api-settings-controller`。

settings.\* 一元方法（describe/list/get/update/mutate/exposedNamespaces），全部委托 `core/settings` 服务；本 controller 只做 wire 边界。

P0-1 范围：

- 从 `host/apiproxy/settings.go` 迁出。
- 错误码映射：missing/internal、not-exposed、conflict、rejected。

Inject：`typertGateway, typertRegistry, settings`。

提供：`settingsController` 服务。