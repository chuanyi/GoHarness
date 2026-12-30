# 04 · 服务、隔离与拦截

## 提供与消费

```go
// 提供（注册即挂载；返回 disposer 可提前撤销）
dispose, err := ctx.Provide("greeter", myGreeter, check)

// 消费：类型化取回
g, ok := cordis.GetAs[Greeter](ctx, "greeter")   // (T, bool)
v, ok := ctx.Get("greeter")                      // (any, bool)
```

语义要点：

| 规则 | 行为 |
|---|---|
| **重复提供**（同作用域） | 报错并指明首个提供者 |
| **占位 + 后置赋值** | `Provide(name, nil)` 声明槽位（已满足 inject 门控），稍后同 fiber `ctx.Set(name, value)` 填充；跨 fiber `Set` 报错 |
| **`check` 谓词** | 可选 `func() bool`：返回 false 时消费者视为未提供 → 保持 PENDING（实现"服务占位但暂不可用"，如 loader 有待处理任务时） |
| **硬依赖** | `Plugin.Inject`——依赖消失级联卸载，恢复自动重载 |
| **可选依赖** | `GetAs` 探测——未提供返回 `false`，插件照常运行 |

服务名是**扁平命名空间**，自定义服务建议带前缀（如 `myapp-`）。

## 隔离（Isolate）

子树为同名服务开独立作用域：

```go
iso := ctx.Isolate("shell")             // 新作用域：遮蔽外层实现
iso.Plugin(bashProvider, nil)           // 子树内提供自己的 shell
iso.Plugin(bashConsumer, nil)           // 子树内注入到本地实现

iso2 := ctx.IsolateShared("shell", "L") // 显式 label：同 label 的子树共享一个作用域
```

- 作用域也约束**事件过滤**与**注入追踪**：外层消费者不受子树内提供者影响（反之亦然）。
- 对应原版 `ctx.isolate(name, label)`。

## 拦截（Intercept）

子树叠加配置层，`ResolveConfig` 沿根→叶合并：

```go
sub := ctx.Intercept("greeter", map[string]any{"lang": "zh"})
leaf := sub.Intercept("greeter", map[string]any{"lang": "en", "extra": true})

// 叶层：
cfg := leaf.ResolveConfig("greeter", base, head) // base < 链上配置 < head
// → 浅合并，后层覆盖前层；非 map 配置取最后一个非 nil
```

合并规则见 `cordis.MergeConfig(configs ...any)`：map 层浅合并（后者赢），非 map 层最后非 nil 胜。日志服务自身就吃这份配置（见 [06 · 生命周期](06-lifecycle.md) 的日志节）。

## 作用域事件过滤

```go
// 只让"与当前作用域共享 shell 的监听者"收到事件
cordis.EmitScoped(ctx, shellChanged, ctx.ScopeFilter("shell"), payload)
```

`ScopeFilter(name)` 返回一个过滤器：监听者的注册上下文与调用者同作用域才通过。监听者可用 `ListenerOptions{Global: true}` 声明不受过滤（见 [05 · 事件](05-events.md)）。

## 服务值的安全期

拿到服务值后**不要存全局**——依赖消失时消费者自身的注册会被级联撤销，存起来的引用随之失效。需要跨生命周期持有的数据应放进服务提供者自己管理的外部资源（数据库、文件等）。
