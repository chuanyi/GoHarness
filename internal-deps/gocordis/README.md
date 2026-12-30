# gocordis

Cordis 插件框架（https://github.com/cordiverse/cordis）的 Go 移植——"时空可组合性"（spatiotemporal composability）编程范式：应用是配置驱动的插件树，插件通过具名服务 + 依赖注入 + 类型化事件连接，一切注册可逆。

移植的是**语义契约**而非代码：JS 事件循环 → 每树可重入调度锁；Proxy 属性拦截 → 显式 Provide/Get；Promise → goroutine + stdlib context 取消；TS 声明合并 → 泛型事件值。设计与决策见 [docs/](docs/)（00-core-design.md 是唯一权威）。

**插件底座**：核心与插件都编译进二进制，插件经 registry 注册、由 `cordis.yml` 按名挂载。改插件就重编译（`gocordis-dev` supervisor 秒级重启）；曾经的 Yaegi 脚本插件已于 2026-10-07 移除（运行时解释 Go 的"动态性"换来 ~8 MiB 二进制与常驻内存，不值得）。

📖 **完整文档**：[docs/README.md](docs/README.md) —— 八章用户指南（快速上手 → 核心概念 → 插件/服务/事件/生命周期/配置/supervisor，覆盖全部公开 API）+ 三份设计文档（决策与验收标准）。

## 快速上手

```go
package main

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"
)

type Greeter interface{ Greet(who string) string }
type greeter struct{}

func (greeter) Greet(who string) string { return "Hello, " + who + "!" }

func init() {
	loader.Register("greeter", &cordis.Plugin{
		Name: "greeter",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("greeter", greeter{})
			return err
		},
	})
	loader.Register("consumer", &cordis.Plugin{
		Name:   "consumer",
		Inject: []string{"greeter"},
		Apply: func(ctx *cordis.Context, _ any) error {
			g, _ := cordis.GetAs[Greeter](ctx, "greeter")
			fmt.Println(g.Greet("world"))
			return nil
		},
	})
}
```

```yaml
# cordis.yml —— 应用 = 插件树；条目按 id 热更新
- id: greeter
  name: greeter
- id: consumer
  name: consumer
```

```go
func main() {
	ctx := cordis.New()
	l := loader.New(ctx)
	if err := l.LoadFile("cordis.yml"); err != nil {
		panic(err)
	}
	// 配置热重载（开发期）
	if _, err := l.Watch(loader.WatchOptions{}); err != nil {
		panic(err)
	}
	select {}
}
```

**启动命令兼容上游**：`gocordis [cordis.yml]`（默认 `./cordis.yml`，含 watch 与 Ctrl+C 优雅退出）对应原版 `node .../cordis/bin.js`。代码级热重载（编译插件改动）用 supervisor：`gocordis-dev -dir . -- your-app-args`（监听 `*.go` → 重编译 → 优雅重启；构建失败保留旧进程）。

## 核心概念

| 概念 | Go API | 对应上游 |
|---|---|---|
| 插件 | `cordis.Plugin{Name, Inject, Validate, Apply}` | 函数/对象/类三形态 |
| 上下文 | `*cordis.Context`（`New()` 为根） | `ctx` |
| 服务 | `ctx.Provide(name, impl, check)` / `cordis.GetAs[T](ctx, name)` | provide/get/inject |
| 生命周期 | `ctx.Effect` / `ctx.EffectAsync` / `ctx.Go`；`fiber.State()` 六状态 | ctx.effect、fiber 状态机 |
| 事件 | `cordis.NewEmitEvent[T]` 等五类型 + `cordis.On/Emit/Parallel/Serial/Bail/Waterfall` | 声明合并 + 五分发模式 |
| 配置 | `cordis.yml` 条目树（id diff、group、include、patch、写回闭环） | loader |
| 日志 | `ctx.Logger(name)`（slog，fiber 命名 + intercept 覆盖） | LoggerService |
| 定时器 | `ctx.Timeout/Interval/Throttle/Debounce`（可注入 Clock） | cordis-plugin-timer |

## 测试

```sh
go test -race ./...   # 78 个测试：F1-F10 / S1-S13 / E1-E13 / L1-L10 / W1-W3 / S1-S3
```

验收用例逐条对应上游 spec（对照关系见 docs/00-core-design.md），全部在 `-race` 下运行。

## 已知差异（有意为之）

- **无运行时代码加载**：上游可在运行期加载 `.ts` 插件；Go 版插件一律编译进二进制，代码改动走重编译（supervisor 兜底）。
- **apply 同步化**：apply 内不得阻塞，异步工作显式 `ctx.Go`（调度锁模型）。
- serial/bail 在 Go 中实现相同；error 短路是语义超集。
- timer 内联 core（上游经 mixin 混入 ctx，用法一致）。
- `!!js` 配置表达式 → `${ENV:VAR}` 模板（规划中，见 docs/01-loader-design.md §8）。

## 布局

```
cordis/    核心（Context/Fiber/服务/事件/effect/日志/timer/Update）
loader/    配置树（registry/yaml/reconcile/事务化替换/include/watch/写回）
dev/       supervisor 开发循环
cmd/       gocordis 启动器 + gocordis-dev supervisor CLI
docs/      设计决策与验收标准
```
