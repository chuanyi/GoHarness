# llm-controller

对齐 dsh `@deepseek-ai/dsh-llm-models` + `@deepseek-ai/dsh-llm-selectModel`。

llm.\* 一元方法（models/providers/discoverModels/selectModel）+ session.models / session.selectModel。

P0-1 范围：

- 从 `host/apiproxy/llm.go` 迁出。

Inject：`typertGateway, typertRegistry, llm, agents`。

提供：`llmController` 服务。