# 推演 2：教程七章 → Go 版迁移对照表

> 原版：[dsh 仓库 cordis-tutorial](https://github.com/deepseek-ai/deepseek-harness/blob/main/docs/cordis-tutorial/index.md)（七章，均无需 API key）。
> 用途：作为"**体验对等**"的验收标准——语义对等由 00-core-design.md 的不变量清单保证，本表保证的是**用户写起 Go 插件来走的是同一条心智路径**。

## 逐章对照

### 第 1 章：你的第一个插件

| TS | Go |
|---|---|
| `export function apply(ctx)` + `cordis.yml: [{ name: './hello.ts' }]` | `init()` 里 `loader.Register("hello", &cordis.Plugin{Apply: ...})` + `cordis.yml: [{ id: hello, name: hello }]` |
| loader 运行时 import 模块 | loader 查注册表（编译期注册） |
| `name` 导出项是可选元数据 | `Plugin.Name` 字段 |

```go
// hello.go —— 一个 Go 插件模块
func init() {
    loader.Register("hello", &cordis.Plugin{
        Name: "hello",
        Apply: func(ctx *cordis.Context, cfg any) error {
            slog.Info("hello from my first plugin")
            return nil
        },
    })
}
```

**差异**：改插件后需要重编译 + supervisor 自动重启（原版热更）；启动报错从"加载失败抛异常"变为"编译期错误"，**更早暴露**。

### 第 2 章：生命周期与 effect

| TS | Go |
|---|---|
| `ctx.effect(() => { ...; return dispose })` | `ctx.Effect(func() (func() error, error) { ...; return cleanup, nil })` |
| `ctx.plugin(heartbeat)` 挂子插件、`fiber.dispose()` | 同名：`ctx.Plugin(...)`、`fiber.Dispose()` |
| fiber 状态机 | 同名六状态；`fiber.State()` 可查 |
| 异步 disposer 隐式（返回 Promise） | **显式** `ctx.EffectAsync`（选择加入，见 00-core-design.md §5.3） |

```go
func init() {
    loader.Register("lifecycle-demo", &cordis.Plugin{
        Name: "lifecycle-demo",
        Apply: func(ctx *cordis.Context, cfg any) error {
            _, err := ctx.Plugin(heartbeat, nil) // 子插件
            if err != nil {
                return err
            }
            return ctx.Effect(func() (func() error, error) {
                timer := time.AfterFunc(700*time.Millisecond, func() {
                    fiber.Dispose() // 拿住子 fiber 的引用
                })
                return func() error { timer.Stop(); return nil }, nil
            })
        },
    })
}
```

### 第 3 章：服务

| TS | Go |
|---|---|
| `class Greeter extends Service { super(ctx, 'greeter') }` | `ctx.Provide("greeter", greeterImpl)`（注册即挂载，实现是普通结构体/接口） |
| `declare module` 声明合并给 `ctx.greeter` 类型 | **不需要**——Go 静态类型直接承载；用泛型取回 |
| `export const inject = ['greeter']` | `Plugin.Inject: []string{"greeter"}`（M1 生效） |
| `ctx.greeter.greet('world')` | `g, _ := cordis.GetAs[Greeter](ctx, "greeter"); g.Greet("world")` |
| 可选依赖 `ctx.get('greeter')` 返回 undefined | `cordis.GetAs[Greeter]` 返回 `(T, bool)`（未提供时 `false`） |

```go
type Greeter interface{ Greet(who string) string }

func init() {
    loader.Register("greeter", &cordis.Plugin{
        Name: "greeter",
        Apply: func(ctx *cordis.Context, cfg any) error {
            ctx.Provide("greeter", greeter{})
            return nil
        },
    })
    loader.Register("consumer", &cordis.Plugin{
        Name:    "consumer",
        Inject:  []string{"greeter"},
        Apply: func(ctx *cordis.Context, cfg any) error {
            g, _ := cordis.GetAs[Greeter](ctx, "greeter")
            fmt.Println(g.Greet("world"))
            return nil
        },
    })
}
```

**差异**：`ctx.greeter` 点语法降级为泛型 Get（已知的唯一 DX 降级，见 00-core-design.md 决策三）；declare module 的"运行时能跑但失去类型"这种半安全状态在 Go 中不存在——类型要么全有要么编译不过。

### 第 4 章：事件

| TS | Go |
|---|---|
| `interface Events { 'stats/report'(name, count): void }` 声明合并 | `var StatsReport = cordis.NewEmitEvent[StatsPayload]("stats/report")`（事件值携带类型与模式） |
| `ctx.emit('stats/report', name, next)` | `cordis.Emit(ctx, StatsReport, StatsPayload{...})` |
| `ctx.on('stats/report', cb)` | `cordis.On(ctx, StatsReport, func(p StatsPayload) {...})` |
| 五种分发模式 | 五种事件类型 + 对应分发函数，语义照搬（serial/bail 增加 error 短路通道） |

模式是事件类型的一部分，监听器签名在编译期锁定（上游靠 docgen 校验 `@mode` 标签，Go 版类型系统直接保证）：

```go
var StatsReport = cordis.NewEmitEvent[StatsPayload]("stats/report")
var Approval   = cordis.NewWaterfallEvent[*Request, *Decision]("approval/request")
var ToolResult = cordis.NewSerialEvent[ToolExec, *Result]("tools/result")

// 监听：回调签名是强类型的（不需要 import type {} 空导入）
cordis.On(ctx, StatsReport, func(p StatsPayload) { fmt.Printf("[stats] %s -> %d\n", p.Name, p.Count) })

// 分发
cordis.Emit(ctx, StatsReport, StatsPayload{Name: "tool_call", Count: 2})
```

注：Go 方法不能带类型参数，注册/分发是包级函数、ctx 作第一参数（`context` 包惯例）。waterfall 在 Go 里就是标准中间件链：

```go
cordis.OnWaterfall(ctx, Approval, func(req *Request, next func() (*Decision, error)) (*Decision, error) {
    if blocked(req) {
        return &Decision{Deny: true}, nil // 不调 next() = 否决（短路）
    }
    return next() // 只观察的监听器必须委托
})
```

事件名冲突（同名不同模式/载荷类型）在 `New*Event` 时 panic——比 TS 的声明合并多一层运行时保护。

### 第 5 章：配置

| TS | Go |
|---|---|
| schemastery `Config` schema（apply 前校验 + 补默认值） | `Plugin.Validate func(config any) error` 钩子（M4 已实现；JSON Schema 适配器是薄层叠加） |
| `config: { targets: [...] }` 在 cordis.yml | 同形状（yaml 解析为 `map[string]any`） |
| 校验失败 → `ValidationError` + fiber FAILED | 同语义：挂载 FAILED；Update 被拒时旧配置原样运行 |
| `!!js` 表达式 | `${ENV:VAR}` 模板（v1）/ expr-lang（v2），见 01-loader-design.md §8 |

```go
type Config struct {
    Greeting string   `json:"greeting"`
    Targets  []string `json:"targets"`
}

loader.Register("config-demo", &cordis.Plugin{
    Name: "config-demo",
    Validate: func(cfg any) error {
        // 校验不通过 → 挂载 FAILED / Update 被拒（错误信息即 ValidationError 的对应物）
        return nil
    },
    Apply: func(ctx *cordis.Context, cfg any) error {
        m := cfg.(map[string]any)
        for _, target := range m["targets"].([]any) { ... }
        return nil
    },
})
```

结构体 + 强类型配置（`yaml.Unmarshal` 到 `Config` 结构体）是插件作者自己的选择；框架契约只要求"Validate 拒绝的配置绝不运行"。

### 第 6 章：组合与 HMR

| TS | Go |
|---|---|
| cordis.yml 条目元数据（id/name/config/disabled/group） | 同形状（组子条目用 `entries:` 字段，见 01-loader-design.md §3） |
| loader 按 id diff | 同算法（01-loader-design.md §4.2） |
| `@cordisjs/plugin-hmr` 插件级代码热更 | **降级**：配置热重载等价；代码热更 = supervisor 重编译重启（01-loader-design.md §7） |
| 诊断 PENDING：遍历 `ctx.registry.values()` 查 fiber 状态 | `ctx.Root().Fibers()` 迭代器 + `fiber.State()` |

### 第 7 章：进入 harness

| TS | Go |
|---|---|
| `ctx.tools.register(defineTool({...}))` | 同模式（若移植 dsh 本身，tools 服务、defineTool 的 schema→JSON Schema 推导、output renderer 照搬） |
| `inject: ['tools']` | `Plugin.Inject: []string{"tools"}` |
| `tools/result` 事件观察 | `var ToolsResult = cordis.NewSerialEvent[ToolExec, *Result]("tools/result")` |

这一章证明的是模式的一致性，不是代码的逐行对应——它将来是 dsh-Go 的验收用例。

## 体验对等总结

| 维度 | 结论 |
|---|---|
| 心智模型（插件/服务/事件/effect/配置树） | **完全一致** |
| 写插件的代码量 | 相近（declare module 省掉了） |
| 类型安全 | **更强**（事件泛型、服务接口都是编译期） |
| 诊断能力 | 更强（`-race`、静态错误提前到编译期） |
| 热更新 | 配置级等价；插件代码改动走秒级重启（supervisor） |
| 运行时加载任意代码 | **有意放弃**：插件一律编译进二进制（Yaegi 脚本插件曾实现过，因体积/内存代价于 2026-10-07 移除） |
