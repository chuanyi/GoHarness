# typertgateway

对齐 dsh `@deepseek-ai/dsh-typert-gateway`。

wire 协议载体：HTTP RPC 四象限 envelope + WS 流 mux（events.{mux,host} + remote.mux）+ /api/respond。

持有 `Gateway` struct，提供服务 `typertGateway`；controllers 通过 `cordis.GetAs[*Gateway](ctx, "typertGateway")` 拿引用，调用 `g.Register(method, handler)` / `g.RegisterStream(endpoint, fn)` 声明自己的 endpoint。

P0-1 范围：

- 把 `host/apiproxy/` 里的 envelope / trust / events / stream / forwarder 代码搬过来，包名改 `typertgateway`，无功能变更。
- 增 `StreamHandlerFn` + `RegisterStream` API。
- 删 controllers 持有的 services（workspace records / session index / settings svc …）——这些搬到各 controller 自己。

超出 P0-1（P0-2+）：

- `privilegedMethods` 改为从 typertregistry.PrivilegedMethods() 动态取（现在是 hardcoded 白名单）。
- 每 handler 用 schema-driven 校验替代手写 json.Unmarshal。
- 旧前端完全淘汰后删 /api/events.{mux,host}。