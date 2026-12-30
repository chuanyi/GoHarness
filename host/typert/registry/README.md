# typertregistry

对齐 dsh `@deepseek-ai/dsh-typert-registry`。

进程级单例 `*Registry` 由 `Plugin()` 通过 cordis 提供为服务 `typertRegistry`；
业务 controllers 在 Apply 阶段调 `reg.Register(&RemoteDescriptor{...})` 登记自己的 endpoint；
`typert-gateway` 在 boot 时读 `Snapshot()` 拿到目录，read `PrivilegedMethods()` 拿到信任围栏白名单。

P0-1 范围：

- `Register` / `Snapshot` / `PrivilegedMethods`。
- `Schema` 字段为空字符串占位；P0-3 引入 jsonschema-go 时填入真实 schema。

超出 P0-1（P0-2+）：

- payload / return 的 schema 校验。
- typed Remote 代码生成（对应 dsh typert-generator）。