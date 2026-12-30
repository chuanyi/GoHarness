# typertloader

对齐 dsh `@deepseek-ai/dsh-typert-loader`。

读 typertregistry.Snapshot() + cordis loader entries，组装浏览器可见的 `Catalog{Methods, Plugins}`。

P0-1 范围：

- `Build(snapshot, plugins) Catalog` 纯函数。
- 通过 `Plugin()` 提供服务 `typertCatalog`。

超出 P0-1（P0-2+）：

- typed Remote stubs 代码生成（对应 dsh typert-generator）。
- JSON Schema → zod schema 转译供前端 type-check。