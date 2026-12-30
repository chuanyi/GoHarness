# 02 · 核心概念与工作原理

## 五个核心概念

| 概念 | 一句话 | Go 载体 |
|---|---|---|
| **插件** | 贡献单元：一切能力（服务、监听器、子插件、定时器）都由插件贡献 | `cordis.Plugin` |
| **上下文** | 服务的容器与作用域节点；插件通过它注册一切 | `*cordis.Context`（`cordis.New()` 为根） |
| **服务与注入** | `Provide` 注册具名能力；插件声明 `Inject` **等到就绪才启动**，且加载后持续跟踪依赖 | `ctx.Provide` / `Plugin.Inject` |
| **类型化事件** | 插件间通信：五种分发模式，模式是事件类型的一部分 | `cordis.NewXxxEvent[T]` + `On`/`Emit` 等 |
| **Effect** | 可逆副作用注册：返回清理函数，卸载时 LIFO 自动回收 | `ctx.Effect` / `ctx.EffectAsync` |

心智模型一句话：**插件描述自己的贡献，依赖关系决定加载顺序，配置文件组合应用，一切注册都能被安全撤销**。

## 工作原理（大致）

### 调度锁 = 单线程事件循环

每棵 Context 树一把**可重入调度锁**，语义等价于 JS 的单线程事件循环：插件 Apply、事件分发、disposer 执行全部在锁内同步进行。插件在 Apply 里看到的世界是静止的——没有并发交错，数据竞争在构造上不存在（测试仍全量跑 `-race` 兜底）。

两条纪律：
1. **Apply 内不得阻塞**（会停住整棵树）；
2. 异步工作走 `ctx.Go`（框架托管的 goroutine，卸载时取消并 join）。

### Fiber：插件实例的生命周期状态机

每次挂载产生一个 **Fiber**，驱动一个状态机：

```
PENDING → LOADING → ACTIVE → UNLOADING → DISPOSED
                       ↘ FAILED
```

- **PENDING**：依赖未齐，等待中（"插件为什么没反应"的常见答案——查 `fiber.State()`）；
- **LOADING / ACTIVE**：Apply 执行中 / 已完成；
- **FAILED**：Apply 或配置校验出错（记日志，不影响其他插件）；
- **UNLOADING / DISPOSED**：disposer 执行中 / 全部拆除。

### epoch：响应式依赖图

fiber 维护一个**依赖指纹**（epoch）＝所有注入服务的提供者 uid 串连。服务出现/消失时，框架重算指纹：

- 指纹变化且依赖齐 → **卸载重载**（旧 effect 全部回收，Apply 用新配置重跑，fiber 身份不变）；
- 依赖消失 → 级联卸载到 PENDING；依赖恢复 → 自动重载。

这就是"热替换服务"的全部机制——换一个 shell 提供方，所有 `Inject: ["shell"]` 的插件自动重启并拿到新实现。

### 可逆注册（Effect）

`ctx.Effect(setup)` 立即运行 setup，它返回的清理函数注册进 fiber 的 disposer 列表。卸载时：

1. 同步 disposer **LIFO** 倒序执行；
2. 异步 disposer（`EffectAsync`、`ctx.Go` 的 join）**并发执行并全部 join 完成**，其中 cancel 阶段在锁内、join 阶段在锁外——所以卸载期间其他插件照常运行，且从取消中醒来的 goroutine 仍可调用 ctx API。

`ctx.On`、`ctx.Plugin`、`ctx.Provide`、`ctx.Timeout` 等**本身就是 Effect**——插件作者极少需要手写 `ctx.Effect`。

### 作用域（隔离与拦截）

- **Isolate**：子树可以为同名服务开独立作用域——两个子组各自挂不同实现，互不可见（空间可组合性）。
- **Intercept**：子树可以叠加配置层——`ResolveConfig` 把根到叶的配置按序合并（时间/层级可组合性）。
- 热重载 + 事务化替换（改坏了自动回滚旧版本）就是**时间维可组合性**。

## 与传统框架的对应关系

| gocordis | 对应物 |
|---|---|
| `ctx.Provide` / `GetAs[T]` | Spring `@Bean` / `@Autowired`（但**响应式**：提供者消失消费者级联卸载） |
| 五模式事件 | EventBus + 中间件链 + 拦截器（`waterfall` 即 echo/chi 中间件） |
| Effect / disposer | `defer` 的框架化：注册即声明卸载行为 |
| Fiber 状态机 | 服务生命周期管理的显式化（可查询、可等待） |
| Loader + cordis.yml | 依赖注入容器的**配置驱动装配** |
