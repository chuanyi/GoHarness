# 01 · 快速上手

gocordis 是 [cordis](https://github.com/cordiverse/cordis) 插件框架的 Go 移植：应用是**配置驱动的插件树**，插件通过**具名服务 + 依赖注入 + 类型化事件**互相连接，一切注册**可逆**（热重载时自动回收）。

## 安装

```sh
go get gocordis
```

依赖仅两个：`gopkg.in/yaml.v3`、`github.com/fsnotify/fsnotify`。

## 五分钟上手

**第一步：写插件**（编译插件，在 `init()` 里注册）：

```go
// plugins.go
package main

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"
)

type Greeter interface{ Greet(who string) string }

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
		Inject: []string{"greeter"}, // 依赖声明：greeter 就绪前保持 PENDING
		Apply: func(ctx *cordis.Context, _ any) error {
			g, _ := cordis.GetAs[Greeter](ctx, "greeter")
			fmt.Println(g.Greet("world"))
			return nil
		},
	})
}

type greeter struct{}

func (greeter) Greet(who string) string { return "Hello, " + who + "!" }
```

**第二步：写配置文件**（应用 = 插件树，条目按 `id` 热更新）：

```yaml
# cordis.yml
- id: greeter
  name: greeter
- id: consumer
  name: consumer
```

**第三步：启动**：

```sh
go build -o myapp .
./myapp cordis.yml        # 或直接 gocordis cordis.yml
# Hello, world!
```

加载顺序与文件顺序无关——**由依赖关系决定**：consumer 声明 `Inject: ["greeter"]`，会等 greeter 就绪后才启动。

## 运行形态（三种）

| 形态 | 命令 | 用途 |
|---|---|---|
| 启动器 | `gocordis [cordis.yml]`（默认 `./cordis.yml`，`-watch` 开关） | 等价原版 `node .../cordis/bin.js`；含配置热重载与 Ctrl+C 优雅退出 |
| 开发循环 | `gocordis-dev [-dir .] [-out ...] -- app参数` | 监听 `*.go` → 重编译 → 优雅重启；**构建失败保留旧进程** |
| 嵌入 | `cordis.New()` + `loader.New(ctx)` + `LoadFile` + `Watch` | 把插件树嵌入你自己的程序 |

## 插件形态

插件是 Go 代码，`loader.Register` 注册、编译进二进制；改动需重编译（supervisor 秒级重启）。不支持运行时加载脚本插件。

## 下一步

- [02 · 核心概念与工作原理](02-concepts.md) —— 五个概念 + 框架如何运转
- [03 · 插件](03-plugins.md) —— 插件作者手册
- 设计决策与验收标准见 [../00-core-design.md](../00-core-design.md) 等
