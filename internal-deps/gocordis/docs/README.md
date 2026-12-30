# gocordis 文档

## 用户指南（从零开始读这里）

| 章节 | 内容 |
|---|---|
| [01 · 快速上手](guide/01-getting-started.md) | 安装、五分钟示例、三种运行形态（gocordis / supervisor / 嵌入） |
| [02 · 核心概念与工作原理](guide/02-concepts.md) | 五概念、调度锁、Fiber 状态机、epoch、可逆注册、隔离 |
| [03 · 插件](guide/03-plugins.md) | Plugin 结构、Fiber API、配置校验与 Update、注册表、自停用 |
| [04 · 服务、隔离与拦截](guide/04-services.md) | Provide/Get/Set/check、Isolate/IsolateShared、Intercept/ResolveConfig |
| [05 · 事件](guide/05-events.md) | 五模式类型化事件、waterfall 纪律、OnRaw/EmitRaw |
| [06 · 生命周期](guide/06-lifecycle.md) | Effect/EffectAsync、ctx.Go、定时器、slog 日志、优雅关闭 |
| [07 · 配置与 Loader](guide/07-config.md) | cordis.yml 全字段、Reconcile 规则、写回闭环、Watch 热重载 |
| [09 · 开发循环](guide/09-supervisor.md) | gocordis-dev supervisor、两档热更新总览 |

## 设计文档（决策、推演与验收标准）

| 文档 | 内容 |
|---|---|
| [00-core-design.md](00-core-design.md) | 运行时决策、十条移植契约、F/S/E/L/W 验收测试对照表（唯一权威） |
| [01-loader-design.md](01-loader-design.md) | Loader 包结构推演：注册表、条目树、reconcile、写回、watch |
| [02-tutorial-migration.md](02-tutorial-migration.md) | 上游 cordis 教程七章 → Go 版逐章对照 |

## 上游对照

- 原版框架：https://github.com/cordiverse/cordis
- 设计范式论文：[_A Programming Paradigm for Spatiotemporal Composability_](https://github.com/cordiverse/paper)
- 旗舰应用（deepseek-harness，全部能力皆插件）：https://github.com/deepseek-ai/deepseek-harness
