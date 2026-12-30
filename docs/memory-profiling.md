# 内存诊断

使用独立 GOHARNESS_HOME 和合成会话。仅在回环地址开启诊断，采集内容可能包含私有路径和会话信息。

## 2. 三件套：新增的诊断基础设施

### 2.1 BootProfiler —— 启动期按 plugin 切片

**机制**：`gocordis/loader/profiler.go`（新文件）提供 `Recorder` 接口 + `DefaultRecorder` 实现。`gocordis/loader/loader.go` 的 `mountPlugin` 在 `parent.Plugin(...)` 前后各 `runtime.ReadMemStats(&ms)`，diff = 该 plugin Apply 的字节代价。

**Always-on**：不需要环境变量，Recorder 在 `cmd/go-harness/main.go` 里 `loaderapi.SetRecorder(bootProf)` 装载，**必须在 `boot.Boot(*config)` 之前**——boot 同步 Apply 所有 plugin，错过就采不到数据。

**两类消费**：

| 消费方式 | 文件:行 | 说明 |
|---|---|---|
| 启动 stderr 表格 | `cmd/go-harness/main.go`（`boot.Boot` 之后的 defer） | 装载结束后 `defer` 打印 top-10 by heap delta；defer **不**在 `select{}` 阻塞的 serve 模式下触发，所以这里用 `defer` 是为 demo/chat/prompt 模式（serve 模式走 `host.bootProfile` RPC） |
| RPC `host.bootProfile` | `host/typert/gateway/gateway.go` | 返回 `BootProfile{Total, ByOrder, ByCost, Finished}` 完整数据 |

**关键约束**（看代码要遵守的）：

1. `SetRecorder(nil)` 关闭——`mountPlugin` 检测到 nil 直接 no-op，开销降为 0。
2. `runtime.ReadMemStats` 本身会 STW ~tens of µs——在 boot 阶段一次性 ~50 个 plugin = sub-millisecond 总开销，**不进 hot path**。
3. `Total.DeltaHeapAlloc` ≠ `runtimeStats-cold.heapAlloc`，因为 boot 不是连续测量（中间有 GC 释放），需要看 `HeapInuse` 累计或参考 pprof。

### 2.2 ComponentFootprint —— 运行时按组件切片

**机制**：扩展 `host.runtimeStats`（`host/typert/gateway/gateway.go`），新增 `breakdown` 子对象 + `topSessions` Top-10 数组。**估算式**（非精确），每个组件用 const × count 公式——保守上界，便于 pprof 反推。

**新增方法**（接口内聚、最小代价）：

| 类型 | 新增方法 | 公式 | 文件 |
|---|---|---|---|
| `Session` | `Bytes() int64` | `len(events)*estEventBytes + len(seenMessageIDs)*60` | `core/session/session.go` |
| `Session.Store` | `Bytes() int64` + `TopSessions(n)` | Σ Session.Bytes() + 按 bytes 降序 Top-N | 同上 |
| `AgentRegistry` | `Bytes() int64` | `len(agents) * estAgentBytes` + Σ per-agent inbox | `core/agent/agent.go` |
| `persistence.Store` | `Bytes() int64` | cold LRU 内 Σ session.Bytes() | `core/session-persistence/persistence.go` |
| `projcache.Service` | `Bytes() int64` | `Σ sess.Bytes() for sess in known` | `core/session-projection-cache/service.go` |
| `storage-domain.Domain` | `Bytes(table) int64` | `len(data[table]) * estRecordBytes` | `core/storage-domain/plugin.go` |
| `Hub` | `Bytes() int64` | `clients × channel cap × sizeof(frame)` | `host/typert/gateway/events.go` |

**估算常量**（统一在各自文件 `const` 声明，便于 pprof 校验后调整）：

- `estEventBytes = 1500`（实测 1018 B/event，余量 50%）
- `estSeenMessageIDBytes = 60`
- `estAgentBytes = 50 KB`
- `estProjectionRowBytes = 300`
- `estRecordBytes = 200`
- `estHubClientBytes = 8 KB`

**Wire 兼容**：保持 `host.runtimeStats` 顶层字段不变，新字段全部进 `value.breakdown` / `value.topSessions` 子对象，老客户端忽略。

### 2.3 Top-N Sessions —— "哪些会话最胖"

`Store.TopSessions(n)` 在 `Bytes()` 遍历时同步算 `(id, eventsLen, bytes, cwd)`，按 bytes 降序返回。`host.runtimeStats.value.topSessions` 默认 Top 10。

---

## 3. 调试端点（loopback only）

### 3.1 pprof 标准 endpoint

`net/http/pprof` 已挂载，`GOHARNESS_DEBUG_ADDR=127.0.0.1:16060` 环境变量启用。`cmd/go-harness/main.go` 里 `isLoopbackHost(addr)` 强制 loopback only——**绝不**绑 0.0.0.0，否则 heap profile 是公开导出。

可用端点：
- `/debug/pprof/heap?gc=1` — inuse_space 堆 profile（`?gc=1` 强制 GC 一次稳定读数）
- `/debug/pprof/allocs` — 累计分配字节（与 inuse 区别：这是"曾经分配过多少"）
- `/debug/pprof/goroutine` — goroutine 堆栈
- `/debug/pprof/profile?seconds=30` — CPU profile
- `/health` — JSON 形式 `MemStats`

### 3.2 `GOHARNESS_DEBUG_ADDR` 启用条件

```go
// cmd/go-harness/main.go
if addr := os.Getenv("GOHARNESS_DEBUG_ADDR"); addr != "" {
    if isLoopbackHost(addr) {
        startDebugServer(addr)
    } else {
        fmt.Fprintf(os.Stderr, "GOHARNESS_DEBUG_ADDR %q 必须 loopback，忽略\n", addr)
    }
}
```

---

### 8.3 内存机制五原则（从 dsh 移植沉淀）

1. **启动只建 header 索引**——list 调用零全量读（`session-persistence-jsonl/src/index.ts:506` 注释为"Read only headers so listing scales with session count, not log size"）。
2. **打开会话走 materialize**——冷读点：`session.history` / `session/page` / `session.prompt` / `session.rename` / `session.cancel` / `subagent listing` / `continuation`。single-flight map 并发去重（dsh `resumes` Map）。
3. **cold LRU 吸收"反复开关同一会话"**——容量 5、live pin、revision 校验（size+mtime）。Go 不移植 dsh 借阅 pin（GC 管对象生命周期，pin 无意义）。
4. **projection cache 是"可陈旧不可错"的折叠捷径**——写回时机：session/created、turn/end、session/disposed、每 200 事件、每 5s（dsh `session-projection-cache/src/index.ts:220-271`）。go-harness 走 checkpoint 原子重写覆盖 dsh 三个强制点中的两个，省去独立 write-behind 节流协调器。
5. **events 反向不归约**——dsh 设计 ~1 KB/event，compaction 只缩 surface，**不**释放 `Session.events` 内存。go-harness 同。

---
