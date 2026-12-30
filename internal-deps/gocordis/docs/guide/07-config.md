# 07 · 配置与 Loader

## cordis.yml：应用 = 插件树

```yaml
- id: logger
  name: my-logger                # 注册表键
- id: greeter
  name: greeter
  config:                        # 插件配置（校验由插件 Validate 负责）
    msg: hi
  inject: [tools]                # 条目级追加依赖声明
- id: extra
  include: extra.yml             # 引入外部配置文件
  patches:                       # 运行时叠加的补丁
    - id: inner
      disabled: true
- id: group
  group: true                    # 组：递归挂载子条目（成组卸载）
  config:                        # 上游形状：子列表放在 config 里
    - id: c1
      name: consumer
  # 等价 Go 形状：entries: [...]
- id: optional
  name: something
  disabled: true                 # 保留条目但跳过挂载
```

条目字段全集：`id`（稳定身份，reconcile 依据）、`name`、`group`、`disabled`、`inject`、`config`、`entries`（组子条目）、`include`、`patches`。

**id 是热更新的关键**：带 id 的条目按差异更新；**无 id 条目每次读取都被视为"删+加"**（重新挂载）。

## Loader API

```go
l := loader.New(ctx)                  // 或 NewWithRegistry(ctx, myRegistry)
l.LoadFile("cordis.yml")              // 初始全量加载（也记录持久化路径）
l.Load(entries)                       // 代码内全量加载
l.Reconcile(entries)                  // id 级差异更新（watch 的路径）
l.Remount("greeter")                  // 单条目重挂（include 变更的路径）
w, _ := l.Watch(loader.WatchOptions{Debounce: 100 * time.Millisecond})
defer w.Close()
```

### Reconcile 的差异规则

| 变化 | 行为 |
|---|---|
| 新增/删除条目 | 挂载/卸载（组则整棵子树） |
| **config 变更** | `fiber.Update` 身份保持重启；被拒则保留旧配置 |
| **name 变更** | **事务化替换**：先解析候选（注册表查找）→ 失败保留旧插件 → 成功才替换，候选 Apply 失败自动回滚旧版本（原版补丁 #8 语义） |
| disabled 切换 | 卸载/挂载（条目保留，消费者级联 PENDING/ACTIVE） |
| inject 变更 | 卸载重挂（合并进插件） |
| 无 id 条目 | 总是删+加 |

### 写回闭环（运行时状态 → 配置文件）

| 运行时动作 | 写回 |
|---|---|
| 插件自停用（`fiber.Dispose()`） | 条目 `disabled: true` |
| `fiber.Update(cfg)` | 条目 `config` 更新（经 `internal/update` 链，`NoSave` 可跳过） |

持久化是**原子写**（temp + rename）。写回触发的文件变更会被 watch 捕获并 reconcile 成 no-op（自洽）。

### Watch：配置热重载（等价移植上游 hmr 的配置分支）

`l.Watch` 监听**目录**（原子 rename 会替换文件，目录监听才可靠）：

- 主配置文件变更 → debounce → 重读 + `Reconcile`；
- include 文件变更 → 该条目 `Remount`；
- 解析失败**保留当前树**并告警。

### 解析

`loader.ParseEntries([]byte) ([]Entry, error)`：YAML 列表，两种组形状均可（`entries:` 或上游的 `config:` 列表）。

## 编译插件注册表

```go
loader.Register(name string, p *cordis.Plugin)   // init() 中调用；重复注册告警并覆盖
loader.Resolve(name) (*cordis.Plugin, bool)
registry := loader.NewRegistry()                 // 独立实例（测试/嵌套 loader）
```

未知名条目：**记日志 + 跳过，进程继续**（上游约定）。

## 诊断

- "插件没反应" → 查 fiber 状态：`ctx.Registry()` 遍历 runtime 的 `Fibers`，`PENDING` 说明依赖缺服务；
- 加载/重载错误全部经树日志输出（`ctx.LoggerBuffer()` 或 exporter 可查）；
- `gocordis` 启动器开箱即带 watch 与控制台日志。
