# 03 · 插件（编译形态）

## Plugin 结构

```go
type Plugin struct {
	Name     string                 // 可选：诊断用的显示名
	Inject   []string               // 依赖的服务名；全部就绪才执行 Apply
	Validate func(config any) error // 可选：配置校验钩子（拒绝的配置绝不运行）
	Apply    func(ctx *Context, config any) error
}
```

- `Apply` 返回 error = 插件失败（fiber 进入 FAILED，记日志，不影响其他插件）。
- `Inject` 是**持续跟踪**的依赖声明，不是一次性启动检查：依赖消失 → 级联卸载；恢复 → 自动重载。
- 可选依赖**不要**写进 `Inject`，在 Apply 里用 `cordis.GetAs[T](ctx, name)` 探测（返回 `(T, bool)`）。

## 注册与挂载

```go
func init() {
	loader.Register("my-plugin", &cordis.Plugin{Name: "my-plugin", Apply: myApply})
}
```

同一个插件对象可以挂载多次——每次挂载产生独立 Fiber，共享一个 Runtime（`ctx.Registry()` 可查：`Size()`、`Get(p)`、`Delete(p)` 全量 dispose）。

```go
ctx := cordis.New()
f, err := ctx.Plugin(p, map[string]any{"v": 1}) // 程序内挂载（loader 内部也是这样做的）
```

## Fiber：运行中插件的句柄

```go
f.State()   State   // Pending/Loading/Active/Failed/Unloading/Disposed
f.Wait()    error   // 阻塞直到脱离过渡态；FAILED 时返回 Apply 错误
f.Err()     error   // Apply 的失败原因
f.Config()  any     // 当前配置
f.Name()    string  // 显示名
f.Dispose() error   // 幂等拆卸：disposer LIFO、子插件递归卸载、错误汇入返回值
f.Update(config) error // 身份保持重启（见下）
```

## 配置与校验

```go
loader.Register("config-demo", &cordis.Plugin{
	Name: "config-demo",
	Validate: func(cfg any) error {
		if cfg == nil || cfg.(map[string]any)["targets"] == nil {
			return errors.New("targets is required")
		}
		return nil
	},
	Apply: func(ctx *cordis.Context, cfg any) error {
		for _, t := range cfg.(map[string]any)["targets"].([]any) { ... }
		return nil
	},
})
```

- **挂载时**校验失败 → fiber FAILED（绝不带着不完整配置启动）。
- **`fiber.Update(cfg)`**：校验 → 旧 effect 全部回收 → 用新配置重跑 Apply，**fiber 身份不变**（loader 的配置热更新走的就是它）。被拒的更新返回错误、旧配置原样运行。
- 更新会经 `internal/update` waterfall 事件（`cordis.InternalUpdate`，载荷 `*cordis.UpdateRequest{Fiber, Config, NoSave}`）：监听器可**改写配置或否决更新**；loader 借此把配置写回 cordis.yml（`NoSave: true` 可跳过持久化）。
- 结构体配置是插件作者自己的选择（`yaml.Unmarshal` 到结构体）；框架契约只有一条：Validate 拒绝的配置绝不运行。

## 插件的三种贡献方式

| 方式 | API |
|---|---|
| 提供服务 | `ctx.Provide(name, impl, check)`（见 [04 · 服务](04-services.md)） |
| 监听/分发事件 | `cordis.On/Emit/...`（见 [05 · 事件](05-events.md)） |
| 挂载子插件 | `ctx.Plugin(child, cfg)`——子插件随父插件递归卸载 |

## 自停用

插件在 Apply 里 `ctx.Fiber().Dispose()`（或 facade 的 `ctx.Dispose()`）即自停用：loader 检测后把该条目写成 `disabled: true` 并持久化（见 [07 · 配置](07-config.md) 的写回闭环）。
