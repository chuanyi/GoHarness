# 网页搜索（web_search tool）

go-harness 的 `web_search` 工具后端通过 ctx.web seam 接入，当前只有一种 provider：

| Provider id | 来源 | 是否需要凭据 |
|---|---|---|
| `deepseek-official` | DeepSeek 官方 `/anthropic/v1/messages`，内嵌 `web_search_20250305` 工具 | 需要 `apiKeyEnv`（默认 `DEEPSEEK_API_KEY`） |

曾有 go-harness 自带的 `bing` provider（enetx/surf 伪装 Chrome 抓 Bing 公开 HTML），已于 2026-10-07
移除：代码层模拟浏览器总会被反爬识破，且依赖链占 ~14 MiB 二进制。未来改为驱动真实浏览器执行搜索。
`settings.yaml` 里残留的 `web.searchProvider: bing` 会被 Validate 拒绝，需改回 `deepseek-official`。
web 子系统与 dsh 的其余差异（`web_fetch` 的 `format` 参数、`web_download` 工具、SSRF 防护简化）见
`docs/migration.md` §11.5。

## provider 选择

- **settings**：`$GOHARNESS_HOME/settings.yaml` 的 `web.searchProvider`（目前只能是 `deepseek-official`），运行时修改立即生效。
- **冷启动 fallback**：`$DSH_WEB_SEARCH_PROVIDER` 仅在 settings 段缺失时生效（与 `cordis.yml` 的 `web.config.searchProvider` 同优先级）。写过 settings 后环境变量不再覆盖。
- **静态默认**：`cordis.yml` 的 `web.config.searchProvider` 是注册期默认值。

Web UI 的"网页搜索"设置卡（dsh 0.1.7 `ui-settings-web-search`）只绑定 `web-search-deepseek`
namespace，没有切换 provider 的下拉框。

## env 变量与 UI 写入的冲突

`web-search-deepseek` 默认 `apiKeyEnv = DEEPSEEK_API_KEY`，所以 UI 上的 secret 字段默认读 `DEEPSEEK_API_KEY`，与 LLM（`llm-deepseek`）用的 key 引用同名。

`credentials-local` 的优先级：

```
inherited process env (read-only, wins)
> $GOHARNESS_HOME/.credentials.yaml (provider-managed, writable)
> .env (read-only fallback)
```

**如果 shell 里 `export DEEPSEEK_API_KEY=sk-xxx` 后启动 go-harness**，在 UI 上保存 `apiKey` 会被拒绝：

```
credentials-local: "DEEPSEEK_API_KEY" is supplied read-only by the launching
environment, so set would be shadowed; unset it in the shell you start
go-harness from instead
```

这是设计如此：`inherited env` 是启动时的意图，不可从内部编辑，dsh 也如此。三种解决办法：

1. **取消 shell 里的 `DEEPSEEK_API_KEY`**，启动后从 settings UI 写入。
2. **保留 shell 的 `DEEPSEEK_API_KEY`**（给 LLM 用），把 UI 卡里的"凭据引用名（apiKeyEnv）"改为 `WEB_SEARCH_DEEPSEEK_API_KEY` 再保存。
3. **完全用 env**：LLM 和搜索共用同一个 key。隐患是 key 不能独立撤销；搜索用量大时建议方案 2。

## 关键 settings 字段

```yaml
# $GOHARNESS_HOME/settings.yaml
web:                          # dsh web.searchProvider / web.fetchProvider
  searchProvider: deepseek-official
  fetchProvider: http

web-search-deepseek:          # dsh @deepseek-ai/dsh-web-search-deepseek
  apiKeyEnv: DEEPSEEK_API_KEY      # credentials reference
  baseURL: https://api.deepseek.com/anthropic/v1
  model: deepseek-v4-flash
  apiVersion: 2023-06-01
  maxTokens: 4096
  maxUses: 5
```

两个 namespace 都是 plugin-owned（不在 settings-controller 的 `wireNamespaces` 白名单里）。

## 验证清单（修改 settings 相关代码后）

按  README 的工作流跑：

```bash
# 1. 冷启动
GOHARNESS_HOME=$HOME/.go-harness go run ./cmd/go-harness -config cordis.yml serve &

# 2. 两个 namespace 都在 describe 里
curl -s -X POST http://127.0.0.1:3080/api/settings.describe | \
  jq '.views[] | select(.ns | IN("web","web-search-deepseek")) | {ns, schema_type: .schema.type, value}'

# 3. 改一个字段（如 maxUses），重启后还在
curl -s -X POST http://127.0.0.1:3080/api/settings.mutate \
  -d '{"ns":"web-search-deepseek","ops":[["set","maxUses",3]],"revision":0}'
cat ~/.go-harness/settings.yaml
kill %1; sleep 1
GOHARNESS_HOME=$HOME/.go-harness go run ./cmd/go-harness -config cordis.yml serve &
curl -s -X POST http://127.0.0.1:3080/api/settings.describe | jq

```

通过 settings.describe 对比写入前和重启后的字段及类型。
