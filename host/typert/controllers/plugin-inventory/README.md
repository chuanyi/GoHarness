# plugin-inventory

对齐 dsh `@deepseek-ai/dsh-host-plugin-inventory`。

dynamicCordisRunner.\* 一元方法（inventory/stopFromPanel/undefineFromPanel/syncInspectManifest/resolveInspectQuery）。

P0-1 范围：

- 从 `host/apiproxy/dynamic-cordis.go` 迁出。
- inventory 改为从 `typertloader.Build` 读（而非直接从 cordis loader entries）。

Inject：`typertGateway, typertRegistry, typertCatalog`。

提供：`pluginInventory` 服务。