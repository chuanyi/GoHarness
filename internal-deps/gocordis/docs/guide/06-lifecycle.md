# 06 · 生命周期：Effect、Go、定时器、日志

## Effect：可逆注册

```go
err := ctx.Effect(func() (func() error, error) {
	conn := dial(...)                 // setup：注册时立即执行
	return func() error {
		return conn.Close()            // cleanup：卸载时执行
	}, nil
})
```

| 规则 | 行为 |
|---|---|
| setup 返回错误 | 该 effect **回滚**（cleanup 执行一次，不再注册）并返回错误 |
| cleanup 执行顺序 | 同步 disposer **LIFO** 倒序 |
| 异步 cleanup | `ctx.EffectAsync`——并发执行、join 完成才进入下一状态（**不得调用 ctx API**） |
| 不可注册期 | fiber 处于 UNLOADING/DISPOSED 时 `Effect/On/Plugin/Provide/Go` 返回 `cordis.ErrInactive`（disposer 里再注册会拿到这个错误） |

`ctx.On` / `ctx.Plugin` / `ctx.Provide` / `ctx.Timeout` 本身都是 Effect——**你很少需要手写它**；teardown 顺序有要求时，把相关步骤放进同一个 cleanup 里依次执行。

## Go：框架托管的 goroutine

```go
err := ctx.Go(func(gctx context.Context) error {
	select {
	case <-gctx.Done():            // 卸载时自动取消
		return nil
	case job := <-jobs:
		return handle(job)
	}
})
```

- **取消传播**：fiber 卸载 → cancel → join（带超时）——`Dispose` 返回时 goroutine 已退出；
- **失败语义**：返回 error / panic → 回滚该 effect + 记日志，**fiber 状态不受影响**；
- **醒来后仍可调用 ctx API**（join 在调度锁外进行）；
- `ctx.Std()` 返回 fiber 绑定的 stdlib context，喂给网络调用等。

## 定时器（内置，对应 cordis-plugin-timer）

```go
cancel, err := ctx.Timeout(10*time.Second, fn)  // 一次性
cancel, err := ctx.Interval(time.Second, fn)    // 周期
th, err := ctx.Throttle(fn, time.Second)        // 节流：前缘触发 + 窗口内折叠 + 窗口末 trailing
db, err := ctx.Debounce(fn, time.Second)        // 防抖：静默期后触发一次
th.Call(); th.Dispose()
```

- 全部**生命周期绑定**：卸载 fiber 即取消一切挂起定时器（disposed 的插件绝不触发）；
- 回调在调度锁内执行（不得阻塞）；
- 测试可注入假时钟：实现 `cordis.Clock{ Now() time.Time; AfterFunc(d, fn) Timer }` 与 `Timer{ Stop(); Reset() }`，`ctx.SetClock(c)`（需在定时器使用前调用）。

## 日志（slog 适配，对应 LoggerService）

```go
log := ctx.Logger()             // 以 fiber 名命名，携带 fiber 属性
log.Info("hello", "k", v)       // 标准 slog API
ctx.Logger("custom").Warn(...)  // 显式命名
```

- **exporter = slog.Handler**，随 fiber 存活：

```go
dispose, err := ctx.LoggerExporter(myHandler)   // effect 绑定：卸载自动移除
records := ctx.LoggerBuffer()                   // 树级环形缓冲快照（最后 1024 条）
```

- 框架内部日志（插件失败、disposer 错误、goroutine 失败……）全部走树级扇出——exporter 无需劫持 `slog.Default()` 即可捕获；`slog.SetDefault` 随时可换默认输出。
- **拦截覆盖**：`ctx.Intercept("logger", map[string]any{"name": "renamed", "level": 3})` —— 子树内日志改名 + 级别门控；级别沿用上游 0-3 刻度（error/warn/info/debug），默认 2（info，debug 丢弃）。

## 优雅关闭

```go
ctx.Dispose()       // 整棵树：disposer 递归、goroutine 全部 join
fiber.Dispose()     // 单插件（幂等）
```

`gocordis` 启动器在 Ctrl+C 时自动执行 `ctx.Dispose()`；嵌入程序请自行接线 `signal.Notify`。
