# 推演 1：Loader 包结构细化设计

> 背景文档：[00-core-design.md](00-core-design.md)（运行时决策）、chat 推演第五部分。
> 原版对照：`cordis/packages/loader`（v1.0.0-rc.5）及 dsh vendor 补丁 #8（事务化 reconcile）。

## 1. 与原版的根本差异：注册表取代动态 import

JS loader 的核心动作是 `EntryTree.import(name)` —— 通过 Node 内部 ModuleLoader 在**运行时**解析并加载任意模块。这是 Go 版唯一无法对等的部分（见 00-core-design.md 决策五）。Go 版的替代：

- **编译期注册表**：插件包在 `init()` 中注册，`cordis.yml` 的 `name` 是注册表键。
- 收益：无模块解析/加载失败路径（注册表查询是 map 命中）；无 baseUrl 相对路径语义；loader 本身简单一个数量级。
- 代价：新增插件需要重新编译（supervisor 兜底，见 §7）。

## 2. Registry API

```go
// loader/registry.go
type Registry struct {
    mu      sync.RWMutex
    plugins map[string]*cordis.Plugin
}

var Default = NewRegistry()

// Register 幂等地登记一个插件。插件包标准用法：
//
//	func init() { loader.Register("my-plugin", &cordis.Plugin{...}) }
func Register(name string, p *cordis.Plugin)
func Resolve(name string) (*cordis.Plugin, bool)
```

约定：

- 注册时若 `p.Name == ""`，用注册键补齐（诊断名与键一致）。
- 重复注册同名 → 后注册者覆盖 + WARN 日志（等价 JS 中同名模块的重新 import）。
- 未知名条目 → **记日志 + 跳过该条目，进程继续**（对照教程第 1 章例外规则：解析失败不崩进程）。
- 注册表键是**扁平命名空间**，与服务的扁平命名空间规则一致，鼓励带前缀（如 `dsh-`）。

## 3. Entry 树数据模型

```go
type Entry struct {
    ID       string         `yaml:"id"`        // 稳定身份，reconcile 的依据
    Name     string         `yaml:"name"`      // 注册表键
    Group    bool           `yaml:"group"`     // 组条目：不挂插件，挂子树
    Disabled bool           `yaml:"disabled"`  // 保留条目但跳过挂载
    Inject   []string       `yaml:"inject"`    // 条目级追加注入（M1 生效）
    Config   map[string]any `yaml:"config"`    // 插件配置（组条目时忽略）
    Entries  []Entry        `yaml:"entries"`   // 组条目的子条目列表
}
```

**与原版形状的差异（记录在案）**：JS 组条目把子列表放在 `config:` 里（`group: true` + `config: [...]`）；Go 版用显式 `entries:` 字段。后续 M4 可用自定义 `UnmarshalYAML` 兼容原版形状（检测 `config` 是列表即视为子条目），保证 cordis.yml 可以直接搬用。

组条目在 Go 版是**纯数据**：loader 递归挂载子树，不产生中间 fiber（JS 里 Group 必须是一个插件是因为"组"必须作为 Entry 被插件树承载；Go 的 loader 直接处理递归，不需要这个包装层）。隔离（isolate）语义恢复时（M1），组才需要引入作用域上下文。

## 4. 挂载与 reconcile 算法

所有变更在调度锁内执行（见 00-core-design.md），天然串行；"事务化"只需要关注**失败回滚**，不需要关注并发。

### 4.1 挂载（mount）

```
mountEntry(parentCtx, entry):
    if entry.Disabled: return nil                    // 保留，跳过
    if entry.Group: return mountChildren            // 递归挂载 entries
    p, ok := Resolve(entry.Name)
    if !ok: log unknown; return nil                 // L10：不崩进程
    p = 深拷贝 Plugin 并合并 entry.Inject（条目级依赖声明，M1 生效）
    fiber := parentCtx.Plugin(p, entry.Config)
    return fiber
```

### 4.2 Reconcile（id 级 diff，L2/L3/L4）

```
Reconcile(next []Entry):
    nextIndex := {id → entry}（无 id 的条目不参与索引）
    oldIndex  := {id → mounted}

    // 1. 删除：旧有、新的没有 → 卸载（含子树）
    for id not in nextIndex: unmount(oldIndex[id])

    // 2. 无 id 条目：永远视为"删+加"（对照教程第 6 章：每次读文件都重新挂载）
    //    实现上：把它们放在 lastNoID 位置逐个重挂

    // 3. 有 id 条目，按新配置的条目顺序遍历：
    for entry in next:
        old, ok := oldIndex[entry.ID]
        if !ok: mount(entry)                         // 新增
        else if entry.Name != old.Name:
            // 名称变更 = 事务化替换（dsh 补丁 #8）：
            newFiber := mount(entry)                 // 先挂新的
            if newFiber 稳定后 FAILED: unmount(newFiber); remount(old)  // 回滚
            else: unmount(old)
        else if entry.Group != old.Group: unmount(old); mount(entry)
        else if configChanged(entry, old):
            // M0 骨架：unmount + mount（身份不保）
            // M4：fiber.Update(config) —— 身份保持 + 校验失败自动回滚旧配置
        else if entry.Disabled != old.Disabled:
            // L4：disabled 切换 = 卸载/挂载，条目保留
            entry.Disabled ? unmount(old) : mount(entry)
```

### 4.3 排序与位置

组内条目顺序只影响 reconcile 的遍历顺序；**激活顺序由服务依赖决定，与位置无关**（教程第 1 章语义）。因此位置变更不触发重挂——位置只在"无 id 条目"和新增条目时决定挂载顺序。

## 5. 写回闭环（L7/L8）

JS loader 监听两个内部事件实现"运行时状态 → 配置文件"的回写：

| 内部事件 | 触发 | Go 版 |
|---|---|---|
| `internal/plugin` | fiber 挂载/销毁 | loader 维护 `fiber ↔ entry.id` 关联表 |
| `internal/update` | `fiber.update(config)` | M4 实现 `Fiber.Update` 后接上 |

- **自停用写回**（L7）：插件内 `fiber.Dispose()` → loader 检测到 fiber 销毁但条目未被 reconcile 删除 → 把该条目 `disabled: true` 写入内存树 → 持久化。需要区分"loader 主动卸载"与"插件自停用"（用卸载来源标记）。
- **配置写回**（L8）：`Fiber.Update(cfg)` → internal/update waterfall 链跑完 → 写回条目 config → 持久化。
- 持久化 = yaml marshal + **原子写**（写 `.tmp` 再 rename，对照 include 的 `write()`）。

## 6. Include（外部文件 + patch）

```go
type Include struct {
    path    string          // 相对解析基准：同目录下的其他 include
    entries []Entry         // 从文件读入的条目树
    patches []Patch         // 运行时叠加，重新读文件时再次应用（对照 JS）
}

type Patch struct {
    ID       *string         `yaml:"id"`
    Insert   []Entry         `yaml:"insert"`
    Name     *string         `yaml:"name"`
    Config   map[string]any  `yaml:"config"`
    Disabled *bool           `yaml:"disabled"`
    // intercept/isolate 后续
}
```

语义（对照原版）：读文件 → 应用 patches（克隆后再 patch）→ 合并进父树；文件刷新（watch 触发）→ 重新读 → 重新应用 patches → reconcile。patch 的目标 id 不存在时：`insert` 直接插入；修改类 patch 记 WARN（原版：patch 对缺失 id 是插入语义，需要 M4 用测试钉死）。

## 7. Watch 与 HMR 降级方案（supervisor）

两层替换原版 `@cordisjs/plugin-hmr`：

1. **配置热重载（等价移植）**：fsnotify 监听 cordis.yml 与 include 文件 → debounce（复用 core 的 timer 语义）→ 重读 → Reconcile。这是 L1-L9 全部生效的路径。
2. **代码热重载（降级为 supervisor）**：开发期外部进程（`gocordis-dev` 子命令）监听 `**/*.go` → `go build` → 向运行进程发 SIGTERM（触发根 Context 完整 dispose 链，保住外部状态）→ exec 新二进制。目标：保存到重启 < 3 秒。真正的进程内代码热更不在 v1 范围（wasm 插件作为远期方案）。

## 8. `!!js` 表达式替代

原版 `disabled: !!js process.env.X`、`config: !!js expr` 的 Go 替代（按能力分层）：

1. **v1：受限模板替换**：字符串值内 `${ENV:VAR}` / `${ENV:VAR:-default}`，在每次挂载决策时求值（对应原版 `disabled` 的"每次挂载决策时插值"语义）。
2. **v2（可选）：表达式引擎**：`github.com/expr-lang/expr` 处理更复杂条件；表达式只能读环境与条目元数据（无 IO、无副作用），用 expr 的沙箱能力（禁用函数调用白名单之外的一切）。
3. 不提供任意代码执行——这是有意收紧，写进迁移文档。

## 9. M0 骨架范围 vs 后续（明确边界）

| 能力 | M0 | M1 | M4 | 后续 |
|---|---|---|---|---|
| Registry / Resolve / Register | ✅ | — | — | — |
| Entry 模型 + Load（全量挂载） | ✅ | — | + LoadFile | — |
| Reconcile 基础 diff（增/删/disabled/名称） | ✅ | + Inject 参与身份比较 | ✅ | 位置语义钉死 |
| 条目级 Inject 合并进插件 | — | ✅ | — | — |
| yaml 解析 | ❌（代码内构造 Entry） | — | ✅ 双组形状（`entries:` + 上游 `config:` 列表） | — |
| fiber.Update / 写回闭环（自停用+配置） | ❌ | — | ✅ 原子持久化 | — |
| 事务化名称替换（补丁 #8） | ❌ | — | ✅ | — |
| 配置变更身份保持重启（Fiber.Update） | ❌ | — | ✅ | — |
| include / patch | ❌ | — | ✅（读取+patch；文件刷新待 watch） | include 写回外部文件 |
| watch（主配置 + include，debounce reconcile/remount） | ❌ | — | — | ✅ |
| supervisor（编译-重启开发循环，构建失败保旧进程） | ❌ | — | — | ✅（dev 包 + cmd/gocordis-dev） |
| core 侧 intercept / isolate | — | ✅（core 包） | — | loader 侧 realm 接线（isolate 条目字段） |
