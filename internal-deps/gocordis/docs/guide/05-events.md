# 05 · 事件

## 声明：事件值携带类型与模式

```go
var StatsReport  = cordis.NewEmitEvent[StatsPayload]("stats/report")
var ToolResult   = cordis.NewSerialEvent[ToolExec, *Result]("tools/result")
var Approval     = cordis.NewWaterfallEvent[*Request, *Decision]("approval/request")
var Fanout       = cordis.NewParallelEvent[Job]("jobs/fanout")
var SyncCheck    = cordis.NewBailEvent[Req, *Answer]("req/check")
```

- **模式是事件类型的一部分**——监听器签名在编译期锁定（上游靠 docgen 校验 `@mode` 标签，这里类型系统直接保证）。
- **事件名冲突检测**：同名不同模式或不同载荷类型 → `NewXxxEvent` 直接 panic（比上游多一层运行时保护）。
- Go 方法不能带类型参数，注册/分发是**包级函数、ctx 作第一参数**（`context` 包惯例）。

## 五种分发模式

| 模式 | 监听器签名 | 语义 |
|---|---|---|
| emit | `func(T)` | 同步按注册序广播，无返回值；**panic 传播**并中断后续监听器（`internal/` 前缀事件改为逐监听器隔离 panic） |
| parallel | `func(T) error` | 全部监听器并发（goroutine）+ join；错误经 `errors.Join` 聚合；**监听器不得调用 ctx API**（调度锁被持有） |
| serial | `func(T) (R, error)` | 顺序执行；**首个非零返回值或非 nil error 短路**（error 优先于返回值）；无监听器返回 (零值, nil) |
| bail | 同 serial | 与 serial 实现相同（Go 无 await/sync 之分），保留命名对齐上游 |
| waterfall | `func(T, next func() (R, error)) (R, error)` | 环绕中间件：调 `next()` 深入下游或兜底；**不调 next 直接返回 = 否决（短路）** |

```go
// 注册（返回 disposer；监听器随 fiber 卸载自动注销）
dispose, err := cordis.On(ctx, StatsReport, func(p StatsPayload) { fmt.Println(p.Count) })
cordis.Once(ctx, StatsReport, cb)                      // 触发一次后自移除
cordis.OnWithOptions(ctx, StatsReport,
	cordis.ListenerOptions{Prepend: true, Global: true}, cb) // 插队 / 绕过作用域过滤

// 分发
cordis.Emit(ctx, StatsReport, payload)
cordis.EmitScoped(ctx, StatsReport, ctx.ScopeFilter("shell"), payload)
err := cordis.Parallel(ctx, Fanout, job)
r, err := cordis.Serial(ctx, ToolResult, exec)
r, err := cordis.Bail(ctx, SyncCheck, req)
r, err := cordis.Waterfall(ctx, Approval, req, fallback)
```

## waterfall 纪律（重要）

**只做观察/标注的监听器必须调用 `next()`**；不调就是有意否决——一个忘了 `next()` 的日志监听器会静默吞掉全部下游行为：

```go
cordis.OnWaterfall(ctx, Approval, func(req *Request, next func() (*Decision, error)) (*Decision, error) {
	// 策略监听器：拥有决策权时可以不调 next 直接返回
	if blocked(req) {
		return &Decision{Deny: true}, nil
	}
	return next() // 观察者：必须委托
})
```

需要协作改写共享对象的场景用**指针载荷**（`*Request`）——下游看到的是同一个对象（上游惯例）。

## 无类型事件（框架内部）

```go
ctx.OnRaw(name string, cb func(args ...any)) (func(), error) // 注册
ctx.EmitRaw(name string, args ...any)                        // 分发
```

- 框架内部事件（`internal/plugin`、`internal/update`）使用这条路径；
- `internal/` 前缀的监听器 panic 逐监听器隔离（一个观察者崩了不拖累挂载/卸载流程）；
- 公开名的 panic 传播。**插件作者优先用类型化事件**。

## 典型用法对照（dsh 惯例）

| 场景 | 模式 |
|---|---|
| 工具调用结果广播 | emit |
| 审批/策略决策（可被包装或回答） | waterfall |
| 模型请求配置改写 | waterfall（指针载荷） |
| 多适配器并行扇出 | parallel |
| 鉴权/能力级联 | serial |
