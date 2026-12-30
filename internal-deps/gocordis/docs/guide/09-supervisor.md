# 09 · 开发循环（supervisor）

编译插件改动的"热重载"是**秒级重启**：`gocordis-dev` 监听 `*.go` → 重编译 → 优雅停止旧进程 → 启动新二进制；**构建失败保留旧进程**继续跑。

```sh
gocordis-dev -dir . -out ./tmp/myapp -- myapp 参数...
```

- `-dir`：源码根（默认 `.`，递归监听，跳过 `.git`/`vendor`/`node_modules`）；
- `-out`：构建产物（默认系统临时目录）；
- 剩余参数透传给应用二进制。

## 进程生命周期

1. 变更 debounce（默认 300ms）折叠连续保存；
2. `go build -o <out> .`（构建失败：记日志、保留旧进程、继续监听）；
3. 成功 → 向旧进程发停止信号（POSIX SIGTERM）→ 等待优雅退出（默认 3s，应用应在此窗口内跑完 `ctx.Dispose()`）→ 超时 Kill；
4. 启动新二进制（stdout/stderr 透传）。

应用侧接线（`gocordis` 启动器已内置）：

```go
sig := make(chan os.Signal, 1)
signal.Notify(sig, os.Interrupt)
<-sig
ctx.Dispose()
```

## 库形态

```go
s := &dev.Supervisor{
	Dir:           ".",          // 源码根
	Out:           "./tmp/app",  // 构建产物
	Args:          []string{"cordis.yml"},
	Debounce:      300 * time.Millisecond,
	ShutdownGrace: 3 * time.Second,
	Build:  func(out string) error { ... },        // 可注入（测试）
	Run:   func(out string, args []string) (dev.Process, error) { ... },
}
s.Start()  // 阻塞；s.Close() 停止监听并关停应用
```

`dev.Process` 接口：`Stop() error`（优雅信号）、`Wait() error`（等待退出）、`Kill() error`（强制终止）。默认 Build/Run 走 `go build` 与 `exec.Command`，stdout/stderr 透传。

## 两档热更新总览

| 改动 | 机制 | 延迟 |
|---|---|---|
| cordis.yml / include | loader.Watch → Reconcile/Remount | debounce（默认 100ms） |
| 编译插件 / 核心 | supervisor 重编译重启 | 秒级（构建失败保旧进程） |
