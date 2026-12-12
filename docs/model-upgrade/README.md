# Sub2API 模型升级项目地图

> 这是一份给第一次进仓库的开发者用的代码导航，不是新的需求或规范。所有者决策以 [FORK_CONTRACT.md](../../FORK_CONTRACT.md) 为准；当前行为以代码、测试和本页记录的提交为准。术语见 [GLOSSARY.md](../../GLOSSARY.md)。

**核实基线：** 2026-12-13，任务分支 `BAIMOoo/s2a-model-map`，起点为 tag `v0.2.32` 指向的提交 `16c7cf2f070ead8c800dedc24c8062b7a83658b5`。Fork 合约中的“实现状态”是阶段性记录，不应替代对当前 checkout 的代码核对。

## 验收手册

使用顺序：[acceptance.md](acceptance.md) 先定验收项和完整、未验、失败边界；[preflight.md](preflight.md) 再做只读增量预检，缺工具或超时记 `INCOMPLETE`；[toolkit.md](toolkit.md) 最后复核清单对比与脱敏证据，离线样例不能当作线上通过。

历史实测只说明当时运行，不代表当前候选；缺工具或缺证据必须报告未验。

## 三问速答

| 问题 | 最短答案 |
| --- | --- |
| 模型在哪里登记？ | 静态兜底看 [`DefaultModels`](../../backend/internal/pkg/openai/constants.go)；Codex 模型的最小客户端版本看 [`codex_*.json`](../../backend/internal/pkg/openai/codex_gpt63_astra.json) 及 [`BundledCodexMinimalClientVersions`](../../backend/internal/pkg/openai/codex_bundled_models.go)；在线目录由 [`CodexModels`](../../backend/internal/handler/openai_codex_models_handler.go)、[`FetchCodexModelsManifest`](../../backend/internal/service/openai_codex_models_service.go) 和 [`FetchOpenAIModelsList`](../../backend/internal/service/openai_models_list.go) 取得；OpenCode 还要看 [`DefaultOpenCodeGoModelIDs`](../../backend/internal/service/opencode_go.go)。 |
| 版本错误为什么不应切号？ | 固定 HTTP 出站版本是网关级身份，切换账号并不会改变它。版本不匹配的 `400` 由 [`shouldSkipCodexClientVersion400Protection`](../../backend/internal/service/openai_codex_version_cooldown_guard.go) 拦在冷却、切号和 compact 换模之前；相关回归在 [`openai_codex_version_cooldown_guard_test.go`](../../backend/internal/service/openai_codex_version_cooldown_guard_test.go)。 |
| 如何跑相关回归？ | 进入 `backend/`，按文末“定向回归”一次只跑一个包；模型下限和“版本错误不切号”两条命令是最小入口。全量测试、集成测试和 lint 交给候选分支 CI。 |

## 真实请求流

```text
客户端 model
  -> 分组模型白名单（客户端原始模型名）
  -> Responses / Chat Completions / Messages / WS 入口
  -> 渠道 model_mapping
  -> 调度器按公开模型、端点能力、账号/分组/额度/冷却筛选账号
  -> 账号 model_mapping（compact 时先尝试 compact_model_mapping）
  -> 上游模型规范化
  -> HTTP 普通/流式、WS 或 compact 转发
  -> 解析 usage，按渠道计费来源选择计费模型并记账
```

“请求模型”“渠道映射模型”“账号映射模型”“实际上游模型”是不同层。排查时先确定模型停在哪一层，不要只看最终日志里的一个 model 字段。

## 入口与目录

| 入口 | 主要函数 | 先看哪里 |
| --- | --- | --- |
| `POST /v1/responses`、`POST /backend-api/codex/responses` | `OpenAIGatewayHandler.Responses` | [路由](../../backend/internal/server/routes/gateway.go)、[handler](../../backend/internal/handler/openai_gateway_handler.go)、[Forward](../../backend/internal/service/openai_gateway_forward.go) |
| `POST /v1/chat/completions` | `OpenAIGatewayHandler.ChatCompletions` | [handler](../../backend/internal/handler/openai_chat_completions.go)、[Chat 转发](../../backend/internal/service/openai_gateway_chat_completions.go) |
| `POST /v1/messages` | `OpenAIGatewayHandler.Messages` | [handler 主体](../../backend/internal/handler/openai_gateway_handler.go)、[Anthropic 转发](../../backend/internal/service/openai_gateway_messages.go) |
| `GET /v1/responses` 且带 WebSocket upgrade | `OpenAIGatewayHandler.ResponsesWebSocket` | [handler](../../backend/internal/handler/openai_gateway_handler.go)、[WS ingress](../../backend/internal/service/openai_ws_forwarder_ingress.go)、[WS→HTTP bridge](../../backend/internal/service/openai_ws_http_bridge.go) |
| `GET /v1/models?client_version=...`、`GET /backend-api/codex/models` | `OpenAIGatewayHandler.CodexModels` | [handler](../../backend/internal/handler/openai_codex_models_handler.go) |

`/v1/responses/compact` 仍通过 Responses 的 wildcard 路由进入同一个 handler；裸 `/v1/responses` 中带 `compaction_trigger` 的流式请求也会被识别为 native remote compaction v2。

## 1. 模型目录与最小客户端版本

### 模型从哪里来

| 层 | 位置 | 作用 |
| --- | --- | --- |
| 静态兜底/展示目录 | [`openai.DefaultModels`](../../backend/internal/pkg/openai/constants.go)、`DefaultModelIDs()` | `/v1/models` 的本地兜底、管理端模型选项和 prompt/effort 规则。当前包含 `gpt-6.3-astra`。 |
| 内置 Codex 描述符 | [`codex_bundled_models.go`](../../backend/internal/pkg/openai/codex_bundled_models.go)、[`codex_*.json`](../../backend/internal/pkg/openai/codex_gpt63_astra.json) | 读取 `slug` 和 `minimal_client_version`，提供本地版本下限和模型文案。 |
| 在线 Codex manifest | [`FetchCodexModelsManifest`](../../backend/internal/service/openai_codex_models_service.go) | OAuth/PAT/SetupToken 账号从 Codex 上游取模型目录，带 ETag 和短时缓存。 |
| 在线 OpenAI `/models` | [`FetchOpenAIModelsList`](../../backend/internal/service/openai_models_list.go) | API Key 账号或第三方 OpenAI 兼容上游取目录，再投影账号别名和分组白名单。 |
| multiprotocol 第三方目录/规则 | [`DefaultOpenCodeGoModelIDs`](../../backend/internal/service/opencode_go.go)、[`platformCatalog.builtin.json`](../../frontend/src/constants/platformCatalog.builtin.json) | OpenCode Go 的模型 ID 兜底；平台清单定义 Go/Zen 的 base URL 与 `protocol_rules`。这些目录不由 Codex 内置描述符管理。 |
| 账号能力同步 | [`SyncUpstreamModelCatalog`](../../backend/internal/service/upstream_models.go)、[`SyncUpstreamModels`](../../backend/internal/handler/admin/account_handler.go) | 拉取模型 ID，补充推理档位、上下文、工具能力和 `minimal_client_version`，完整元数据写入账号快照。 |
| 分组固定 manifest | [`FetchPinnedCodexModelsManifest`](../../backend/internal/service/openai_codex_models_pinned.go)、[`GroupCodexModelsManifestConfig`](../../backend/internal/domain/codex_models_manifest_config.go) | 可指定最多 10 个分组内 OpenAI 账号，让 Codex 模型目录不经过普通调度。 |

别名只会为“上游目录里真实存在的目标模型”生成公开条目；它不会凭空补出一个上游没有的模型。相关逻辑在 `projectAccountModelAliases`。

### 版本下限怎么算

- 描述符中的 `minimal_client_version` 是关键字段。当前 `gpt-6.3-astra` 描述符声明 `0.177.0`，固定 HTTP 出站常量是 `0.177.3`。
- [`BundledCodexModelMinimalClientVersions`](../../backend/internal/pkg/openai/codex_bundled_models.go) 汇总全部内置描述符；`BundledCodexMinimalClientVersion(model)` 还会解析 effort、日期和 compact 后缀。
- 账号同步快照里的 `MinimalClientVersion` 与内置描述符取较高值，`codexModelMinimalClientVersion` 负责这一步。
- 固定 HTTP 版本必须由人工升级，不能在请求时按上游目录自动抬高。门禁测试是 [`TestCodexPinnedEgressVersionMeetsBundledMinimalClientVersions`](../../backend/internal/service/openai_codex_minimal_client_version_test.go)。

新增或升级模型时，通常要一起检查：静态模型表、内置描述符、别名/effort 识别、能力同步、定价文件、固定 HTTP 版本门禁和对应测试。否则常见结果是“模型能出现在前端，但调度或出站布局不认识它”。

### 模型配置入口

- 分组白名单和 Codex manifest：`frontend/src/views/admin/GroupsView.vue`，后端准入在 [`GroupModelAllowlist`](../../backend/internal/server/middleware/group_model_allowlist.go)。
- 渠道映射与计费来源：`frontend/src/views/admin/ChannelsView.vue`，解析在 [`ResolveChannelMappingAndRestrict`](../../backend/internal/service/channel_service.go)。
- 账号 `model_mapping`、`compact_model_mapping`、passthrough：`frontend/src/components/account/EditAccountModal.vue`。

## 2. 账号/模型选择与别名映射

### 分层顺序

1. **分组白名单**先校验客户端书写的模型名，在 composite 改写和调度之前完成。
2. **渠道映射**由 `ResolveChannelMappingAndRestrict` 解析，得到 `ChannelMappingResult`，并携带计费模型来源 `requested`、`upstream`、`channel_mapped` 或 `response_model`。
3. **调度器**由 [`SelectAccountWithSchedulerForCapability`](../../backend/internal/service/openai_account_scheduler.go) 进入；候选账号要满足平台、状态、额度、模型支持、端点能力、compact 能力、粘性会话和并发等条件。
4. **账号映射**由 [`Account.IsModelSupported`](../../backend/internal/service/account.go) 判断是否可服务，由 `ResolveMappedModel` 做精确或末尾 `*` 通配符映射；多个通配符匹配时取最长模式。
5. **compact 专用映射**由 `ResolveCompactMappedModel`/`GetCompactModelMapping` 处理，只影响兼容 compact 路径。
6. **上游规范化**由 [`normalizeOpenAIModelForUpstream`](../../backend/internal/service/openai_codex_transform.go) 完成。官方 Codex 协议会归一化已知模型拼写；第三方 relay 默认保留供应商前缀，例如 `openai/gpt-6.3-astra` 或 `openrouter/openai/...`。

普通转发的核心解析函数是 [`resolveOpenAIForwardModel`](../../backend/internal/service/openai_model_mapping.go) 和 [`resolveOpenAIForwardMappedModels`](../../backend/internal/service/openai_gateway_scheduling.go)。排障时重点区分：

- `billingModel`：用于计费和日志的模型；
- `upstreamModel`：最终写入上游请求体、也是调度器必须能支撑的模型；
- `result.UpstreamResponseModel`：上游成功响应自报的模型，仅在渠道显式选择 `response_model` 计费时参与定价。

passthrough 开放时认证仍由账号提供，但普通 `model_mapping` 不重写请求模型；若开启 passthrough 模型过滤，则映射键只用于筛选，目标值不参与改写。兼容 compact 是例外，它会应用 `compact_model_mapping`。

## 3. 普通 HTTP、流式、WS 与 compact

### 普通 HTTP 与流式

- `Responses` 解析 `stream` 后进入 per-account 循环；每次 `Forward` 只负责一个账号。账号切换、失败账号集合和最大切换数在 handler 中维护。
- `/chat/completions`、`/messages` 最终也汇入同一套模型映射、调度和计费语义，分别由 `ForwardAsChatCompletions`、`ForwardAsAnthropic` 实现。
- 一次尝试失败后，错误会被分类成 `UpstreamFailoverError`。只有未向客户端写出语义输出，或错误明确标记 `SafeToFailoverAfterWrite` 时，才允许重放；已经输出内容后不能把另一账号的输出拼接进同一响应。
- `RetryableOnSameAccount` 是同账号重试；否则把当前账号加入 `failedAccountIDs` 后重新选号。换号后会重新计算该账号的映射，不能复用上一账号的 `upstreamModel`。
- 账号池模式、OAuth `429` 的停止条件、代理隔离和最大切换次数都在 handler loop 与 [`openai_gateway_upstream_errors.go`](../../backend/internal/service/openai_gateway_upstream_errors.go) 中。

### WebSocket

- [`ResponsesWebSocket`](../../backend/internal/handler/openai_gateway_handler.go) 读取首帧模型，先做分组白名单和 composite 路由，再绑定一个可用的上游 WS attempt。
- 每一轮 `response.create` 都经过 `MapRequestModel`：先解析渠道映射，再由 `account.GetMappedModel` 和 `normalizeOpenAIModelForUpstream` 得到实际模型。不能因为首轮是 `gpt-6.3-astra` 就把后续轮次的模型映射缓存死。
- 同一上游 WS attempt 绑定一个账号；后续轮次可以换模型，但该账号必须支持新模型。连接内不支持的模型切换会返回 `newOpenAIWSUnsupportedModelSwitchError`，让客户端重连，而不是悄悄改成别的模型。
- composite 分组的账号和协议解析是连接级的；同一连接内切换公开模型需要新连接。
- handler 可在“当前轮尚未产生客户端可见输出且能安全重建重放载荷”时换号重启当前轮；已经发给客户端的 token 不重放。
- WS→HTTP bridge 是 **WS 入站、上游 HTTP SSE** 的实现，不等于客户端自动降级到普通 HTTP 入口。WS 路径继续使用上游行为，固定 HTTP `0.177.3` 的身份、Cookie、TLS profile 和正文策略不得泄漏进去。

### Compact

- 兼容入口：`POST /v1/responses/compact`。它会进入 `Responses`，`requireCompact` 只用于这条 legacy 路径的账号能力筛选。
- 官方固定 HTTP 出站不再假设旧上游 `/responses/compact` 仍存在，而是使用 `remote_compaction_v2` + `compaction_trigger`；实现见 [`openai_codex_http_compact.go`](../../backend/internal/service/openai_codex_http_compact.go)。
- native v2：裸 `/v1/responses` 的流式请求如果带 `compaction_trigger`，会被标记为 native compaction，向客户端保留原入口，向上游使用 v2 正文。
- 换模顺序：先看账号 `compact_model_mapping`，再走普通账号映射；legacy compact 的初始请求可使用进程级 `Gateway.OpenAICompactModel` 兜底。
- 一次性模型兜底由 [`prepareOpenAICompactFallbackRetry`](../../backend/internal/service/openai_compact_fallback.go) 完成。只在显式 compact、错误明确是模型不可用或上下文窗口问题、fallback 与当前有效模型不同，且尚未重试时执行一次；路径、trigger 和 native-v2 上下文保持不变。
- 版本不匹配的 `400` 在 compact 换模之前就被版本守卫截住，不能拿“换个 compact 模型”掩盖固定的出站版本落后。
- API Key 账号的 legacy compact 仍走其旧 wire；不要用官方 OAuth 的 v2 断言覆盖所有账号类型。

### 版本错误、冷却与换号

固定 HTTP 的最终身份只看“最终账号是否为 OpenAI OAuth/PAT/SetupToken-like + 入站是否为 HTTP”，见 [`codexHTTPPolicyForRequest`](../../backend/internal/service/openai_codex_native_http.go)。账号元数据、调用方 UA、请求里的版本或模型目录都不能改写该身份。

[`shouldSkipCodexClientVersion400Protection`](../../backend/internal/service/openai_codex_version_cooldown_guard.go) 有两条保护：

1. 上游 `400` 明确说客户端版本过旧/不支持：跳过 30 分钟模型冷却、临时不可调度和换号。
2. 固定直接 HTTP 下，上游返回套餐受限 `400`，但账号同步元数据或内置描述符已证明 `minimal_client_version > pinned egress version`：跳过冷却和换号，并记录结构化告警。

原因很直接：所有账号共享同一个出站版本；换号不会修复版本，只会继续撞同一个门，甚至把整个账号池冷却成 `429`。真实套餐限制、业务 `400` 仍走原错误处理。

## 4. 推理档位

- 分组策略字段是 `MaxReasoningEffort`、`MaxReasoningEffortOverLimit` 和 `ReasoningEffortMappings`。HTTP 在转发前应用，WS 每轮在模型解析后再应用，避免映射后的新模型绕过上限。
- 顺序是“先做模型限定的 effort mapping，再应用上限”。超过上限可 `downgrade` 到上限，或 `deny` 返回本地错误。实现见 [`openai_reasoning_effort_policy.go`](../../backend/internal/service/openai_reasoning_effort_policy.go)。
- GPT-6.3 Astra 当前只接受 `low`、`medium`、`high`、`xhigh`、`max` 五个固定档位，见 [`ValidateGPT63ReasoningEffort`](../../backend/internal/pkg/openai/constants.go)。Codex CLI 的 Persistent 在 Responses wire 上表示为 `disabled`，受分组上限约束；兼容 Chat 路径不能把它当成无界推理透传。
- 请求里的 `reasoning.effort`、`reasoning_effort`、Anthropic 兼容的 `output_config.effort` 都会被统一识别；`input[]` 里历史的 `configuration_update` 只看最后一条有效记录，避免旧的限制误伤当前轮。
- usage 记录同时保留 `RequestedReasoningEffort` 和实际转发的 `ReasoningEffort`。计费倍率使用最终转发值，见 `reasoningEffortBillingMultiplier`。

## 5. 计费与验证

### 计费链路

1. handler 在调度前后做 `CheckBillingEligibility`，余额模式再调用 `reserveInflightBalance`。
2. 成功后 `submitResponsesUsage` 把不可变结果提交给有界 worker 池，调用 [`OpenAIGatewayService.RecordUsage`](../../backend/internal/service/openai_gateway_usage.go)。
3. `RecordUsage` 根据 `BillingModelSource` 和候选模型链选 billing model，再进入 `calculateOpenAIRecordUsageCost` / [`BillingService.CalculateCostUnified`](../../backend/internal/service/billing_service.go)。
4. 默认价格来自 [`model_prices_and_context_window.json`](../../backend/resources/model-pricing/model_prices_and_context_window.json)，渠道/分组可覆盖 token 价、长上下文、service tier、推理档位倍率和峰谷价。
5. 模型映射链、请求模型、上游模型、响应模型可能同时出现在 usage log 中。验证账单时要确认渠道的 `BillingModelSource` 和 compact fallback 是否改变了实际计费模型。

`External / OpenAI` 的 `response_model` 计费是显式 opt-in；即使响应自报了一个更贵或更便宜的模型，也不会无条件按它计费。详细主张在 `openai_gateway_usage.go` 的 `responseModelBillingDeclaration` 和 `hasIdentifiedOpenAIResponsePricing`。

## 6. Fork 保留项、官方/第三方差异与易错点

### 上游合并不应改掉的 fork 行为

- 固定直接 HTTP 身份：`codex_exec 0.177.3 / Linux x86_64`、实采头序、`zstd,gzip`、`DisableCompression`、TLS profile 和固定正文布局。
- 版本下限门禁，以及版本错误 `400` 不冷却、不切号、不做 compact 换模。
- HTTP 与 WS 的传输隔离：WS 继续遵循上游行为，不得继承 HTTP Cookie、TLS profile 或固定身份。
- compact 客户端兼容入口与上游 `remote_compaction_v2` 出站语义。
- 模型目录能力同步、账号/分组隔离、模型映射和计费来源语义。
- 以上均为合约级保留项，详情以 [FORK_CONTRACT.md](../../FORK_CONTRACT.md) 为准。

### 官方与第三方

| 场景 | 关键差异 |
| --- | --- |
| OpenAI OAuth/PAT/SetupToken 直接 HTTP | 使用固定 `0.177.3` Codex HTTP 身份、Standard/Lite 布局、固定头和 compact v2；模型描述符的 `minimal_client_version` 是硬门禁。 |
| 直连 OpenAI API Key | 使用账号自己的 `base_url`、认证和上游协议；不走固定 OAuth 身份，模型目录通常是 `/models`。 |
| WebSocket | 使用上游 WS 实现和 `0.146.0` 编译期兜底语义；每个上游 attempt 绑定账号，模型按轮映射。 |
| OpenCode Go / Grok / 其他 multiprotocol 第三方 | 由平台清单或 `protocol_rules` 按模型选择 Responses、Chat Completions 或 Anthropic Messages；不要把 Codex OAuth 的出站形态套进去。 |
| OpenRouter / Vertex / 通用 OpenAI 兼容 relay | 默认保留供应商命名空间和目标模型名；只有明确识别为 Muse Ember 等兼容对象时才做局部请求/响应补丁。 |

### Muse Ember 易错点

- 不要混淆 Muse 家族：`muse-spark-*` 是 OpenCode Go/Zen 目录里的模型，由 [`DefaultOpenCodeGoProtocolRules`](../../backend/internal/service/opencode_go.go) 等规则路由到 Responses；`muse-ember*` 是另一套第三方 relay 兼容问题。
- 识别函数 [`isOpenAIMuseEmberModel`](../../backend/internal/service/openai_muse_ember_request_compat.go) 会去掉 provider 前缀和 `:free` 等后缀；排查时同时看请求模型和最终上游模型。
- 兼容范围仅限 **API Key + legacy Codex HTTP + 非 compact**。固定 OAuth 身份、compact 和 WS 不走这套补丁，不要为了一个 relay 的坏 schema 改全局转换器。
- Vertex 形态（`vertex/muse-ember*`）会收敛不必要 reasoning 字段；OpenRouter（host 为 `openrouter.ai`）会移除其不支持的 web-search 工具/选择、空 `allOf`，但保留普通 function tools。
- `exec_command`、`write_stdin`、`multi_agent_v1.wait_agent` 的少数整数参数会被规范为 integer；流式响应里的对应 arguments 还会做增量整数化，遇到歧义/超限时失败开放，见 [`openai_muse_ember_response_compat.go`](../../backend/internal/service/openai_muse_ember_response_compat.go)。
- 回归入口是 [`openai_muse_ember_request_compat_test.go`](../../backend/internal/service/openai_muse_ember_request_compat_test.go) 和 [`openai_muse_ember_response_compat_test.go`](../../backend/internal/service/openai_muse_ember_response_compat_test.go)。

### Codex 固定 HTTP 易错点

- 不要从入站 UA、入站 `version`、账号配置或模型目录动态推导固定身份；固定值在 [`openai_codex_native_http.go`](../../backend/internal/service/openai_codex_native_http.go)。
- 不要把 API Key、WS 或第三方 relay 的请求当成固定 OAuth HTTP 请求。
- Standard/Lite 由最终账号和模型能力决定；未知能力允许保留请求声明或默认 Standard，但必须保持 `alignment_status=unverified`，不能把结构回退说成对齐通过。
- 已知传输配置不兼容时要 fail-closed，不能静默回退普通 Go TLS 或其他版本。
- 修改固定 HTTP 后至少检查 [0177 HTTP wire 回归](../../backend/internal/service/openai_codex_0177_reference_test.go)、[0177 TLS ClientHello 回归](../../backend/internal/pkg/tlsfingerprint/codex_0177_reference_test.go)、header order 和 compact/v2 回归；而不是只跑一个模型名单测。

## 7. 定向回归

以下命令都在 `backend/` 下执行，一次只跑一个包：

```bash
# 1. 内置模型描述符与最小客户端版本
GOMAXPROCS=1 go test -p 1 -parallel 1 ./internal/pkg/openai \
  -run 'TestBundledCodexModelMinimalClientVersions$'

# 2. 固定版本下限 + 版本 400 不冷却/不切号
GOMAXPROCS=1 go test -tags=unit -p 1 -parallel 1 ./internal/service \
  -run 'TestCodexPinnedEgressVersionMeetsBundledMinimalClientVersions$|TestRateLimitService_HandleUpstreamError_CodexClientVersionMismatchSkipsCooldownAndFailover$'

# 3. 账号/compact 映射 + 一次模型兜底
GOMAXPROCS=1 go test -tags=unit -p 1 -parallel 1 ./internal/service \
  -run 'TestResolveOpenAICompactForwardModel$|TestCodexHTTPCompactAdaptsToRemoteCompactionV2$|TestPrepareOpenAICompactFallbackRetryPreservesNativeTriggerAndContext$'

# 4. 推理档位计费 + GPT-6.3 价格覆盖
GOMAXPROCS=1 go test -tags=unit -p 1 -parallel 1 ./internal/service \
  -run 'TestReasoningEffortBillingMultiplier$|TestGPT63PricingAcrossTiersCacheTTLAndLongContext$'

# 5. Muse Ember 的兼容范围
GOMAXPROCS=1 go test -p 1 -parallel 1 ./internal/service \
  -run 'TestMuseEmberScopesPreserveFixture$'

# 6. WS 按轮模型解析 + HTTP/WS 线型隔离
GOMAXPROCS=1 go test -tags=unit -p 1 -parallel 1 ./internal/service \
  -run 'TestGPT63WebSocketResolvedModel$|TestCodexNativeHTTPAndWSBridgeUseIndependentWireContracts$'
```

`./internal/service` 首次编译较慢；后续共用 Go 构建缓存。CI 仍应跑 `go test -tags=unit ./...`、`go test -tags=integration ./...` 和 lint；这些不是本页建议的单机快速命令。

### 本页实际核实覆盖

2026-12-13 在本机以 10 核 / 16 GiB 环境、`GOMAXPROCS=1`、`-p 1 -parallel 1`、硬 CPU 30 秒和 4096 MiB 进程内存上限为例抽验：

- `./internal/pkg/openai -run TestBundledCodexModelMinimalClientVersions`：通过；测试 2.271 秒，含启动和缓存约 4.19 秒。
- `./internal/service -run TestCodexPinnedEgressVersionMeetsBundledMinimalClientVersions|TestRateLimitService_HandleUpstreamError_CodexClientVersionMismatchSkipsCooldownAndFailover`：通过；测试 1.822 秒，首次包编译/链接约 97.10 秒，已等待完成。
- compact 映射/一次兜底三条用例：通过；测试 1.090 秒，wall time 11.44 秒。
- 推理档位计费与 GPT-6.3 价格两条用例：通过；测试 1.035 秒，wall time 8.04 秒。
- Muse Ember 范围守卫：通过；测试 0.978 秒，wall time 43.85 秒（无 `unit` tag 的独立包构建）。
- WS 按轮模型解析与 HTTP/WS 隔离：通过；测试 1.203 秒，wall time 6.84 秒。
- 静态核对：46 个相对链接全部可解析；28 个关键符号、11 个引用测试名均存在。未执行真实供应商、线上服务、真实账号或生产数据库验证。

## 何时更新本页

在以下任一变化后更新基线日期、提交 SHA、入口表、关键符号和回归命令：

- 固定 Codex HTTP 版本、TLS/头序/正文布局、Standard/Lite 或 compact wire 变化；
- 模型目录、`minimal_client_version`、内置描述符、别名/effort 规则变化；
- 调度器、渠道/账号映射、passthrough、WS 或 retry/failover 语义变化；
- 推理档位策略、usage 计费来源或价格文件变化；
- Muse Ember/第三方 relay 兼容范围变化；
- 上游合入改变了本页链接的文件、函数或测试。
