# 00：Core 运行时设计决策（已定案）

> 来源：对 `cordiverse/cordis` 核心源码与 dsh 教程/补丁的分析（chat 推演第四、五部分）。本文档是仓库内实现的唯一权威。

## 决策摘要

1. **执行模型**：每棵 Context 树一把**可重入调度锁**（语义等价于单 goroutine 事件循环）。插件 apply / disposer / 事件分发全部在锁内同步执行；外部 goroutine 通过锁进入。禁止 apply 内阻塞（文档纪律）。**两阶段卸载**（M6 修正）：异步 disposer 的 cancel 在锁内、join 在锁外——恢复 JS 事件循环"卸载期间其他子树可运行"的交织语义，且从取消中醒来的 goroutine 仍可调用 ctx API（`TestFacadeGoCancellation` 钉死）。
2. **命名**：框架上下文为 `cordis.Context`；stdlib 取消通过 `ctx.Std()` 暴露（`context.Context`）。
3. **插件形态**：`Plugin{Name, Inject, Apply func(*Context, any) error}`。apply 返回 error = FAILED（JS throw 的对应物）。
4. **服务**：`ctx.Provide(name, impl)` / `cordis.Get[T](ctx, name)`；inject 门控与响应式重载算法照搬原版 epoch 指纹（M1 实现）。
5. **事件**：`NewEvent[T](name)` 泛型事件值；五模式语义照搬，serial/bail 增加 error 短路通道；`internal/` 前缀事件按监听者隔离 panic，公开事件 panic 传播。
6. **Effect**：`ctx.Effect`（同步 disposer，LIFO）与 `ctx.EffectAsync`（并发 + 超时 join）；wrapper 先于 setup 注册；setup 失败回滚；UNLOADING/DISPOSED 期间拒绝注册。
7. **ctx.Go**：追踪 goroutine，卸载时取消（stdlib context）+ join；失败回滚该 effect 并记日志，不影响 fiber 状态。
8. **Loader**：编译期注册表 + id diff reconcile；代码热更降级为 supervisor（详见 01-loader-design.md）。

## 移植契约（语义不变量）

1. ✅ dispose 幂等；disposer LIFO；异步 disposer 并发且全部 settle 后才 DISPOSED
2. ✅ 监听器随 fiber 卸载自动注销
3. ✅ inject 门控：依赖不全 → PENDING；依赖消失 → 级联卸载；恢复 → 重载
4. ✅ 重复 provide 报错；provide 变更触发 reload
5. ✅ isolate 可见性规则
6. ✅ waterfall 包装/短路；serial/bail 首个非平凡值胜出
7. ✅ 插件失败 → FAILED + 日志，不影响其他插件
8. ✅ 配置校验后重启；非法配置明确拒绝
9. ✅ 同插件多次挂载 → 多 fiber 共享 runtime
10. ✅ loader id diff、group 嵌套、自停用写回、include patch

## 验收测试（本仓库 cordis 包，全部 `-race` 下通过）

### M0（16 个）

| ID | 场景 | 对照原版 |
|---|---|---|
| F1 | dispose 幂等，disposer 只跑一次 | dispose.spec |
| F2 | disposer LIFO 顺序 | dispose.spec:70 |
| F3 | 异步 disposer 并发 + 全部 settle | dispose.spec |
| F4 | effect setup 失败 → 回滚该 effect 的 cleanup（不重复执行） | fiber.ts + 补丁 #6-2 |
| F4b | apply 失败 → FAILED + 日志；disposer 延迟到 Dispose 才执行 | fiber.spec:65 |
| F5 | UNLOADING 期间注册（On/Effect）→ ErrInactive | 补丁 #6-3 |
| F6 | apply 内自 dispose → 卸载立即生效、后续注册被拒、不进入 ACTIVE | 补丁 #6-5 |
| F7 | DISPOSED 后 Plugin/Effect/On → ErrInactive | plugin.spec:36 |
| F8 | 嵌套插件递归卸载；子 dispose 不影响父 | plugin.spec:86 |
| F9 | ctx.Go 失败 → 回滚该 effect（取消）+ 日志；fiber 仍 ACTIVE | fiber.ts:320 |
| F10 | ctx.Go 取消传播：Dispose 返回前 goroutine 已退出 | —（Go 增强） |
| — | internal/plugin 先于依赖解析与 apply 发布（状态 PENDING）；监听器 panic 隔离 | 补丁 #6-4 |
| — | 异步 disposer 错误汇入 Dispose 返回值 | — |

### M1（15 个）

| ID | 场景 | 对照原版 |
|---|---|---|
| S1-S4 | 注入生命周期：PENDING 门控 → 提供后激活一次 → 消失级联卸载 → 恢复重载 | service.spec:23 |
| S5 | 同作用域重复 provide 报错并指明首个提供者 | reflect.spec:25 |
| S6 | 占位 provide + 同 fiber Set；跨 fiber Set 拒绝 | reflect.spec |
| S7 | 可选依赖：无 inject 的 Get 返回 (nil, false) | 教程第 3 章 |
| S8 | provide check 谓词门控消费者 | service.ts + loader await 语义 |
| S9 | isolate 可见性：子树遮蔽外层 | isolate.spec |
| S10 | 共享 label 的 isolate 互相可见 | isolate.spec:58 |
| S11 | 事件按作用域过滤（EmitScoped + ScopeFilter） | isolate.spec:104 |
| S12 | intercept 配置链根→叶合并（base < 链 < head） | invoke.spec |
| S13 | 依赖消失时消费者注册被撤销（引用不悬挂） | 教程第 3 章 |
| — | 多依赖恢复：仅一个依赖消失/恢复时其余依赖缓存保留 | —（回归） |
| — | Registry 去重：同插件两次挂载共享 runtime；Delete 全量 dispose | plugin.spec:123 |

### M1 实现要点

- **settle 状态机**：epoch（依赖指纹，`":"+uid` 串连）驱动；`transitioning` 标志实现上游 inertia 延迟——apply 期间依赖漂移只记录 epoch，settle 循环末尾检测漂移并回滚重跑（`fiber.go`）。
- **store 语义对齐上游**：fiber.store 是已解析依赖缓存（JS `_store`），跨 PENDING 保留、按名刷新——这是调试中发现的第一个真实 bug（nil-map panic + 多依赖丢失），已由 TestMultiDependencyRecovery 钉死。
- 作用域：`(name, scopeID)` 键替代 JS isolate symbol；scopeID 由树分配、Isolate/IsolateShared 覆盖。
- Registry：`map[*Plugin]*Runtime`，runtime 随最后一个 fiber 消失（上游语义）。

### M2（13 个）

| ID | 场景 | 对照原版 |
|---|---|---|
| E1 | emit 同步注册序执行、无返回值 | events.spec:74 |
| E2 | emit 监听器 panic 传播并中断后续 | events.spec |
| E3 | parallel 并发 + 全 join + 错误聚合（errors.Join 含全部原因） | events.spec:44 |
| E4 | serial 首个非零值短路 | events.spec:93 |
| E5 | serial error 短路且优先于返回值（Go 扩展） | — |
| E6 | bail = serial 的同步版（Go 实现相同，见实现要点） | events.spec |
| E7 | waterfall 内→外包装返回值 | events.spec:133 |
| E8 | waterfall 不调 next = 否决，下游与兜底不执行 | events.spec:131 |
| E9 | 监听器随 fiber 卸载自动注销 | plugin.spec:123 |
| E10 | once 触发一次后自动移除 | events.spec:18 |
| E11 | prepend 调整顺序；global 绕过作用域过滤 | events.ts 选项 |
| E12 | 泛型 payload 编译期强类型（监听器签名即证明） | —（替代声明合并） |
| E13 | 事件名冲突检测：同名不同 mode/载荷类型 → New*Event panic | —（Go 增强，比上游 docgen 校验更严） |

### M3（10 个）

| ID | 场景 | 对照原版 |
|---|---|---|
| L1 | fiber 自身 logger 以插件名命名；显式名字优先 | logger.ts invoke |
| L2 | exporter 是 effect：随 fiber 卸载移除；disposer 提前移除 | logger.spec |
| L3 | 环形缓冲保留最后 N 条（logger.buffer） | logger.ts buffer |
| L4 | intercept("logger") 覆盖：改名 + 级别门控（0-3 级映射 slog） | LoggerService.Intercept |
| L5 | 框架内部日志（插件失败等）经树处理器到达 exporter | logger.spec |
| T1 | Timeout 只触发一次 | timer 测试 |
| T2 | Timeout/Interval 被早期 disposer 与 fiber 卸载取消（已挂起的定时器绝不触发） | timer 测试 |
| T3 | Interval 每周期触发直到 dispose | timer 测试 |
| T4 | Throttle：前缘立即触发 + 窗口内折叠 + 窗口末 trailing 一次；窗口随 trailing 重启 | timer throttle |
| T5 | Throttle dispose 取消 pending trailing | timer 测试 |
| T6 | Debounce：静默期后触发一次；二次突发再触发 | timer debounce |

### M4（16 个：core 4 + loader L1-L10 + 2 个回归）

| ID | 场景 | 对照原版 |
|---|---|---|
| U1 | Update 身份保持重启（同 fiber、新配置重跑 apply） | fiber.spec:106 |
| U2 | Validate 拒绝：挂载 FAILED / 更新保持旧配置不重启 | 教程第 5 章 ValidationError |
| U3 | internal/update waterfall：变换与否决（补丁 #6-5 返回值语义） | fiber.ts:476 |
| U4 | dispose 重发布 internal/plugin（DISPOSED 态，供自停用检测） | fiber.ts dispose 回调 |
| L1 | yaml 条目树全量挂载 | loader 测试 |
| L2 | id diff 身份保持：配置变更同 fiber 重启；未变更条目不动 | 教程第 6 章 |
| L3 | 无 id 条目每次读取删+加 | 教程第 6 章 |
| L4 | disabled 切换级联消费者 | 教程第 6 章 |
| L5 | 组嵌套（含上游 `config:` 列表形状）成组挂载/卸载 | group 测试 |
| L6 | include + patch（禁用/插入/替换） | include 测试 |
| L7 | 自停用写回：fiber.Dispose() → 条目 disabled: true + 原子持久化 | loader internal/plugin 监听 |
| L8 | 配置写回：internal/update 链跑完 + yaml 原子更新 | loader internal/update 监听 |
| L9 | 事务化名称替换：候选失败回滚旧插件；成功则完成替换（补丁 #8） | 补丁 #8 |
| L10 | 未知名条目记日志跳过、进程继续 | 教程第 1 章 |

### M5（5 个）

| ID | 场景 | 对照原版 |
|---|---|---|
| W1 | 主配置编辑 → debounce → 按 id Reconcile（增删改各自生效） | 教程第 6 章 + hmr 插件配置分支 |
| W2 | 相同内容重写（写回路径）→ 无扰 no-op | hmr |
| W3 | include 文件编辑 → 该条目 Remount（include 内容挂载期读取） | hmr + include.refresh |
| S1 | 构建失败保留旧进程继续跑；修复后重启 | 补丁 #8 精神（失败不破坏运行态） |
| S2 | 快速连续变更 debounce 折叠为一次重建 | hmr debounce（timer 服务） |
| S3 | 不响应停止信号的进程在宽限期后被 Kill 并回收 | —（Go 增强） |

### 脚本插件层（已移除，2026-10-07）

曾用 Yaegi 解释 `.go` 脚本插件（`script/` + `scriptapi/`，验收 P1–P6），以恢复上游"运行时加载任意代码 + 保存即热重载"。实测代价：`stdlib.Symbols` 把整个标准库反射表链进二进制（go-harness +8.5 MiB）并常驻内存，而 Go 插件改动的正路是重编译。已整体删除：loader 不再识别 `.go` 条目名（按普通注册表键解析，找不到即 `unknown plugin`），"运行时加载任意代码"回到有意放弃的差异项。

### M5 实现要点

- **配置热重载（等价移植）**：loader.Watch——fsnotify **目录级**监听（原子 rename 会替换文件，目录监听才可靠）+ 路径过滤（主文件 + include 文件集，reload 后刷新）+ debounce。主文件变更走 Reconcile；include 变更走新增的 `Loader.Remount`。
- **代码热重载（降级为 supervisor）**：dev.Supervisor——递归监听 `*.go` → debounce → `go build` → 成功才优雅停止旧进程（Stop 信号 → 宽限期 → Kill → 回收）→ 启动新二进制；**构建失败保留旧进程**。Build/Run 可注入，三个测试全部无真实编译。
- **实施中抓到的死锁**：Wait goroutine 先持锁再 close(exited) 会与 stopProcLocked 持锁等待 `<-exited` 互锁——修正为"先 close、后拿锁、用 `s.proc == proc` 守卫防覆盖新进程"。
- cmd/gocordis-dev：CLI 入口（-dir/-out + 透传参数）。

### M4 实现要点

- **Fiber.Update**：internal/update 泛型 waterfall 事件（`UpdateRequest`），监听器可变换 `req.Config` 或否决（不调 next 返回 error）；fallback = Validate → 应用 → 强制卸载 → 重载。更新被拒时旧配置原样运行。
- **Plugin.Validate 钩子**：挂载与更新前校验，拒绝 = FAILED / 保持旧配置（契约 #8 语义；JSON Schema 适配器可作为薄层叠加，schemastery 等价物不在核心依赖里）。
- **自停用检测**：dispose 时以 DISPOSED 态重发布 `internal/plugin`（挂载发布为 PENDING 态，可区分）；loader 用 `mounting` 标记归因"挂载中途自 dispose"的边界。
- **事务化替换（补丁 #8）**：名称变更 = 解析候选（未知名保留旧插件）→ 卸载旧 → 挂载候选 → 候选 FAILED 则卸载候选、恢复旧插件与旧配置并回写条目树。
- **原子持久化**：写回经 `.tmp` + rename（L7/L8 测试验证无残留）。
- configEqual 改用 reflect.DeepEqual（嵌套 yaml 配置的比较正确性）。

### M3 实现要点

- **slog 替代 250 行自定义 logger**：exporter = `slog.Handler`；树级 `multiHandler` 扇出到环形缓冲 + 动态默认 handler + effect 注册的 exporter。attrs 在扇出前烘焙进 record（而非委托给下游 WithAttrs），保证忽略 WithAttrs 的 exporter 也能看到 `fiber` 属性——这是测试抓到的第一个实现 bug。
- **动态默认 handler**：每次调用时解析 `slog.Default()`，`withLogs` 式测试钩子随时可换。
- **intercept 覆盖**：`ctx.Intercept("logger", {name, level})` → `ResolveConfig` 合并 + `minLevelHandler` 门控；上游 0-3 级别映射 slog 级别；默认 2（info，debug 丢弃，忠实上游默认）。
- **timer 内联 core**：上游以插件形式发布但通过 mixin 混入 ctx，Go 直接提供 `ctx.Timeout/Interval/Throttle/Debounce`（文档化差异）。回调在调度锁内执行（不得阻塞）。
- **假时钟替换 fake-timers**：`Clock`/`Timer` 接口 + `SetClock`；测试用手动时钟推进，全部确定性、无 sleep。

### M2 实现要点

- **模式是事件类型的一部分**：`EmitEvent[T]` / `ParallelEvent[T]` / `SerialEvent[T,R]` / `BailEvent[T,R]` / `WaterfallEvent[T,R]` 五种值类型，各自 `New*Event` + `On*` 注册 + 分发函数。监听器签名与分发模式在编译期锁定——上游靠 docgen 交叉校验模式与调用点，Go 版类型系统直接保证（dsh 的 `@mode` 标签问题消失）。
- **Go 方法不能带类型参数**，注册/分发是包级函数（`cordis.On(ctx, e, cb)` / `cordis.Emit(ctx, e, p)`，context 包惯例）。
- serial 与 bail 在 Go 实现相同（调度锁内同步顺序执行，JS 的 await/sync 之分不存在）；error 短路是 Go 扩展（语义超集）。
- parallel 监听器在 goroutine 中并发执行、调度锁保持持有——监听器不得调用 ctx API（与异步 disposer 同纪律）；panic 转为 error 参与聚合（对应 JS allSettled）。
- 原字符串 API 降级为 `OnRaw`/`EmitRaw`（框架内部事件专用）；`internal/` 前缀事件的监听器 panic 隔离逻辑保留在两条路径上。
