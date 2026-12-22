# 模型升级前置验收清单与离线回归

本文用于模型目录升级、客户端最低版本升级和模型映射变更前的离线验收。它只证明本机
Sub2API 入口、映射、重试、计费和错误分类的可观察行为，不替代真实供应商、部署、数据库
升级或线上流量验证。

## 基线与判定

- 本次候选基线：`16c7cf2f070ead8c800dedc24c8062b7a83658b5`（`v0.2.32`）。
- GPT-6.3 Astra 的仓内声明最低客户端版本：`0.177.0`。
- 固定 Codex direct HTTP 出站版本：`0.179.0`，必须不低于所有内置模型的最低版本。
- 通过条件：下面每项不变量至少有一个可执行用例覆盖真实入口；正向和反向行为都能区分；
  定向测试实际执行且退出码为 0；没有通过删除、跳过或弱化旧断言取得通过。
- 未覆盖真实 OAuth/PAT/SetupToken、真实供应商响应、线上 TLS/压缩、数据库迁移和部署时，
  只能记为 `unverified`，不得写成通过。

## 可复用验收清单

| 编号 | 输入 | 期望 | 已有测试名或缺口 | 验证命令 |
| --- | --- | --- | --- | --- |
| M1 目录与版本门禁 | 官方 slug `gpt-6.3-astra`、日期/effort 变体、内置模型清单 | 别名归一到 `gpt-6.3-astra`；最低版本为 `0.177.0`；固定 `0.179.0` 不低于该下限；未知 `gpt-6.3` 系列不被误认；高出版本被门禁拒绝 | `TestGPT63AstraIdentityAndEffort`、`TestBundledCodexModelMinimalClientVersions`、`TestBundledCodexMinimalClientVersionAliases`、`TestCodexBaseInstructionsForModel`、`TestCodexPinnedEgressVersionMeetsBundledMinimalClientVersions` | C1、C2 |
| M2 官方普通请求 | Responses 请求 `gpt-6.3-astra`，`stream:false`，`reasoning.effort:high` | 实际出站模型仍为 `gpt-6.3-astra`，effort 保留；不允许的 `none/minimal/auto/ultra/persistent` 在触达上游前明确失败 | `TestGPT63NativeResponsesOutbound`、`TestGPT63StrictEffortAllowlistRejectsUnknownAndNestedAuto`、`TestOpenAIResponsesHandlerReturnsClean400JSONForGPT63ValidationErrors` | C2、C4 |
| M3 官方与第三方映射 | 官方账号映射到无供应商前缀的 Astra；第三方账号映射到 `openai/gpt-6.3-astra` 或其它供应商命名空间 | 官方账号可解析本地 effort/compact 后缀；第三方命名空间保持配置原样，不被官方规则误改 | `TestGPT63PassthroughHTTPAndWSResolveLocalSuffixes`、`TestGPT63ThirdPartyRelayPreservesVendorNamespacedModelMapping`、`TestGPT63ThirdPartyRelayPassthroughAdmissionMatchesWireModel` | C2 |
| M4 渠道准入与实际出站一致 | 渠道映射 `upgrade-public -> upgrade-astra`，账号再映射到实际出站模型；渠道 `BillingModelSource=upstream` 且限制模型 | 调度准入、模型限制、请求体替换和真实出站使用同一个最终模型；官方 OAuth 非流式请求的 SSE 上游回复与第三方 SSE 正向路径都命中；若白名单只允许渠道别名而不含最终模型，则在调度前拒绝且零上游请求 | 服务层 `TestOpenAISelectAccountForModelWithExclusions_UpstreamRestrictionSkipsDisallowedAccount` 等；handler 层 `TestModelUpgradeAcceptanceChannelAdmissionMatchesMappedWire`（含 `alias_only_allowlist_rejects_before_upstream`） | C2、C3 |
| M5 全局映射与账号映射 | 全局 compact fallback 指向 `gpt-6.3-astra-max`；账号映射再指向 Astra 或非 Astra | 全局映射和账号映射按稳定顺序解析；Astra 目标保留 `max` effort；映射到非 Astra 时移除仅属于 Astra 的 effort | `TestGPT63PassthroughCompactGlobalFallbackPreservesEffort`、`TestGPT63PassthroughCompactSameEffectiveModelDoesNotRetry`、`TestGPT63CompactFallbackMappedNonAstraDoesNotInheritAstraEffort` | C2 |
| M6 映射后的推理档位 | 账号映射 `public -> gpt-6.3-astra`；输入 `reasoning.effort=high/max` 或 `-max` 后缀 | 保留受支持 effort，先做显式映射和上限策略，再写上游；非 Astra 目标不继承 Astra 专属 effort；采样字段可移除但任务字段不可丢 | `TestGPT63RawChatSampling`、`TestGPT63ResponsesToChatDropsSamplingAfterMapping`、`TestGPT63MappedAliasPersistentCeilingEnforcedAcrossHTTPFallbacks` | C2 |
| M7 首发与重试去重 | compact 首次请求 400，再尝试全局或账号 fallback | 最终 wire model 相同则只发一次，不产生无意义第二次请求；最终模型不同才重试一次；重试正文沿用已解析 effort，不重新继承错误来源模型的档位 | `TestGPT63PassthroughCompactSameEffectiveModelDoesNotRetry`、`TestGPT63PassthroughCompactGlobalFallbackPreservesEffort`、`TestGPT63CompactFallbackMappedNonAstraDoesNotInheritAstraEffort` | C2 |
| M8 版本错误与套餐限制 | 同一 Codex 400 文案，账号元数据最低版本分别为 `0.999.0` 和 `0.177.0`；池内有两个账号 | `0.999.0` 属于已知版本滞后：只请求一次、不冷却、不换号，返回 400 JSON，`error.type=invalid_request_error` 且 `error.message` 保留上游诊断；`0.177.0` 满足固定版本，真实套餐限制写入账号×模型冷却并切换第二个账号，最终返回有效 JSON 200 | `TestOpenAIGateway_FixedHTTP400VersionLagSurfaces400WithoutCooldownOrFailover`、`TestOpenAIGateway_FixedHTTP400GenuinePlanGatedKeepsCooldownAndFailover`、`TestOpenAIGateway_FixedHTTP400ExplicitCompactVersionLagSkipsFallback`、`TestModelUpgradeAcceptanceAccountSwitchBoundary` | C2、C3、C5 |
| M9 计费归属 | compact 或映射请求从 `gpt-5.5` 回退到 `gpt-6.3-astra`；计费来源分别为默认、显式 upstream、requested、channel_mapped | 默认按实际 Astra 价格计费；显式 upstream 使用映射后的 billing model；requested 按用户原始模型计费；channel_mapped 按渠道映射模型计费；非 Astra 回退不错误继承 Astra 原价 | `TestGPT63CompactFallbackAndMappingBillAtAstraPricing`（默认/requested/channel_mapped）、`TestOpenAIGatewayServiceRecordUsage_ResponsesMappedBillingModelHonorsBillingModelSource`（显式 upstream/requested）、`TestGPT63NonAstraCompactPreservesOriginalDefaultBilling` | C2 |
| M10 普通与流式 | Responses 普通 JSON、SSE、WS→HTTP 首轮 | 非流式客户端收到 200 JSON 时校验 content-type、id/status/model 且无 SSE 帧；SSE 客户端收到 `text/event-stream` 且含 `response.completed`；固定 Codex HTTP 官方出站即使下游非流式也使用 `stream=true`，其真实形状 SSE 必须转换为下游 JSON；响应已提交后不得追加重复 `response.failed` | `TestGPT63NativeResponsesOutbound`、`TestGPT63PassthroughHTTPAndWSResolveLocalSuffixes`、`TestOpenAIGateway_FixedHTTP400WSHTTPBridgePreservesGenuinePlanGatedFailover`、`TestModelUpgradeAcceptanceChannelAdmissionMatchesMappedWire`、`TestOpenAIEnsureForwardErrorResponse_PreservesCommittedStreamError` | C2、C3、C4 |

## Astra 示例

### 输入

官方 OAuth 普通 JSON：

```json
{
  "model": "upgrade-public",
  "stream": false,
  "reasoning": { "effort": "high" },
  "input": "summarize the upgrade risk"
}
```

第三方 API Key 流式：

```json
{
  "model": "upgrade-public",
  "stream": true,
  "reasoning": { "effort": "high" },
  "input": "summarize the upgrade risk"
}
```

渠道配置示例：

- 渠道映射：`upgrade-public -> upgrade-astra`
- `RestrictModels=true`
- `BillingModelSource=upstream`
- 定价/白名单只允许最终出站模型，而不是只允许公开别名

### 账号映射与期望

| 账号 | 请求 stream | 账号映射 | 实际出站 | 期望 |
| --- | --- | --- | --- | --- |
| 官方 OAuth | `false` | `upgrade-astra -> gpt-6.3-astra` | `gpt-6.3-astra`，`stream=true`（固定 Codex HTTP），上游返回真实形状 SSE | 下游 `application/json` 200，JSON id/status/model 有效且无 SSE 帧；effort 保留 |
| 第三方 API Key | `true` | `upgrade-astra -> openai/gpt-6.3-astra` | `openai/gpt-6.3-astra`，`stream=true` | 下游 `text/event-stream` 200，含 `response.completed`；effort 保留 |

计费字段应能还原映射链：原始模型为 `upgrade-public`，渠道映射模型为 `upgrade-astra`，计费来源为
`upstream` 时使用实际出站模型。这里默认来源（空字符串）也按 Astra 原价计费；显式 upstream
来源要由通用的 `RecordUsage` 用例证明，不应把默认来源结果标成 upstream 证据。

版本错误示例中，账号元数据声明 `minimal_client_version=0.999.0` 且固定出站为 `0.179.0` 时，
即使 400 文案同时包含“not supported when using Codex with a ChatGPT account”，也只能发送一次并
返回 400 JSON；实际响应保留上游诊断，不要求字节级原样。账号元数据满足 `0.179.0` 时，真实套餐
限制仍应写入模型级冷却并切换第二个账号。

### 负例

- 渠道白名单只允许 `upgrade-astra`，但账号实际映射到 `gpt-6.3-astra` 或
  `openai/gpt-6.3-astra` 时，调度必须拒绝该账号，不能让它先通过准入再在出站阶段失败；
  handler 组合应返回 `404 model_not_found`，上游调用次数为 0。
- 账号映射到非 Astra 目标时，不允许把全局 Astra fallback 的 `max` 或 Astra 专属 effort 写进重试正文。
- 版本滞后保护不能吞掉真实套餐限制；`0.177.0` 满足 `0.179.0` 固定版本时，真实套餐 400 仍应触发
  模型级冷却和换号。
- 无交互任务流已经提交 200 SSE 后再出错时，已有 `TestOpenAIEnsureForwardErrorResponse_PreservesCommittedStreamError`
  必须保持原流错误，不得再追加第二个终止事件。

## 本轮测试与不重复理由

本轮仍只修改 `backend/internal/handler/model_upgrade_acceptance_test.go` 和本文档，没有改动生产逻辑、
旧测试或其它验收文件。handler 文件保留两个 `TestModelUpgradeAcceptance` 前缀的顶层用例：

1. `TestModelUpgradeAcceptanceAccountSwitchBoundary`：通过真实 `OpenAIGatewayHandler.Responses`
   和真实 failover 循环，区分“已知版本滞后只发一次且 400 JSON 保留诊断”与“真实套餐限制冷却并换号后
   返回有效 JSON 200”。
2. `TestModelUpgradeAcceptanceChannelAdmissionMatchesMappedWire`：通过真实 handler、渠道映射、
   账号映射、渠道模型限制和上游捕获，覆盖官方 OAuth 非流式的 SSE→JSON、第三方 API Key 流式，以及
   “只允许渠道别名”的 404 零上游负例；同时检查出站 stream、下游 content-type、JSON 的
   id/status/model 且无 SSE 帧，以及流式 SSE `response.completed` 终止帧。

没有在 `service`、`pkg/openai` 或 `pkg/apicompat` 新增重复单测，原因是现有用例已经直接覆盖目录版本、
普通/流式转换、账号映射、全局映射、重试去重、推理档位和计费归属；新增文件只在已有单测之间补齐
handler 层的组合缺口。M8 的 overlay 是历史故障对照，不是“新增测试通过”的替代证据。

## 可执行命令与硬资源边界

仓库硬限原文：“本机 Go 验证须先确认执行环境的 CPU 与内存硬上限。复用缓存，每次只跑一个单包定向测试
（`GOMAXPROCS=1`、`-p 1 -parallel 1`，用 `-run` 指定用例）。全量测试、集成测试和 lint 交给候选分支 CI；
`GOMEMLIMIT` 不能代替硬上限。”

`taskpolicy -m` 不能作为完整 Go 进程树的内存硬限：R2 探针在 48 MiB 上限下直接写 96 MiB 的进程被
`SIGKILL`（-9），同一限额内经 fork+exec 的子进程却写完 96 MiB 并退出 0；两者 CPU `RLIMIT_CPU` 均为 900。
因此旧配方只约束了父进程，不能证明编译、链接和测试子进程受 4 GiB 内存上限约束。下面改用预载镜像的
Docker cgroup v2 总限额；它覆盖容器内全部进程，且不拉镜像、不联网。

强制前置条件：本地已有 `go1.27.5 linux/arm64` 镜像（命令中为 `golang:1.27.5-alpine`）和完整模块缓存；
Docker 使用 cgroup v2。任一项不满足就停止，不得改用 1.27.4、`taskpolicy`、`GOMEMLIMIT`、父进程单限、
RSS 观察值或并发数冒充硬限。

容器复跑时，`internal/service` 的 C2/C5 在 4 GiB 下可能编译 OOM；本机实测可在测试容器内的
`timeout -s KILL 900 go test` 命令前加 `export GOMEMLIMIT=2700MiB GOGC=40`。这是提前回收的软策略，不替代 4 GiB 硬限制；OOM 不能视为有效负例。

```sh
set -eu
repo_root=$(git rev-parse --show-toplevel)
toolchain_image='golang:1.27.5-alpine'
go_mod_cache="${GOMODCACHE:-$HOME/go/pkg/mod}"
go_build_cache="${XDG_CACHE_HOME:-$HOME/.cache}/s2a-go1275-linux-arm64"
overlay_dir="${TMPDIR:-/tmp}/s2a-upgrade-overlay"
mkdir -p "$go_build_cache" "$overlay_dir"

# 只检查本地镜像；缺失即失败，禁止 docker pull。
docker image inspect "$toolchain_image" >/dev/null
docker run --rm --pull=never --network none --memory 4g --memory-swap 4g --cpus 1 \
  --pids-limit 256 --ulimit cpu=900:900 \
  -v "$repo_root:/src:ro" -v "$go_mod_cache:/go/pkg/mod:ro" \
  "$toolchain_image" sh -ec '
    set -eu
    test "$(go version)" = "go version go1.27.5 linux/arm64"
    test "$(ulimit -t)" = "900"
    test "$(cat /sys/fs/cgroup/memory.max)" = "4294967296"
    test "$(cat /sys/fs/cgroup/memory.swap.max)" = "0"
    test "$(cat /sys/fs/cgroup/cpu.max)" = "100000 100000"
    test -d /src/backend && test -d /go/pkg/mod && command -v timeout >/dev/null
  '

run_go_test() {
  docker run --rm --pull=never --network none --memory 4g --memory-swap 4g --cpus 1 \
    --pids-limit 256 --ulimit cpu=900:900 \
    -v "$repo_root:/src:ro" -v "$go_mod_cache:/go/pkg/mod:ro" \
    -v "$go_build_cache:/tmp/gocache" -v "$overlay_dir:/overlay:ro" \
    "$toolchain_image" sh -ec '
      set -eu
      test "$(go version)" = "go version go1.27.5 linux/arm64"
      cd /src/backend
      GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off GOTELEMETRY=off GOFLAGS=-mod=readonly \
      GOMODCACHE=/go/pkg/mod GOCACHE=/tmp/gocache GOMAXPROCS=1 \
        timeout -s KILL 900 go test "$@"
    ' sh "$@"
}
```

C1：模型目录、别名、最低客户端版本和指令身份。

```sh
run_go_test -tags=unit -v ./internal/pkg/openai \
  -run '^(TestGPT63AstraIdentityAndEffort|TestBundledCodexModelMinimalClientVersions|TestBundledCodexMinimalClientVersionAliases|TestCodexBaseInstructionsForModel)$' \
  -count=1 -p 1 -parallel 1
```

C2：GPT-6.3、映射、重试去重、固定版本硬门禁、版本保护和计费定向回归。

```sh
run_go_test -tags=unit -v ./internal/service \
  -run '^(TestGPT63|TestRateLimitService_HandleUpstreamError_CodexFixedHTTP|TestOpenAIGateway_FixedHTTP400|TestCodexPinnedEgressVersionMeetsBundledMinimalClientVersions|TestOpenAIGatewayServiceRecordUsage_ResponsesMappedBillingModelHonorsBillingModelSource)' \
  -count=1 -p 1 -parallel 1
```

C3：本轮新增的 handler 组合验收。

```sh
run_go_test -tags=unit -v ./internal/handler \
  -run '^TestModelUpgradeAcceptance' -count=1 -p 1 -parallel 1
```

C4：handler 400、WS 策略和已提交错误响应入口。

```sh
run_go_test -tags=unit -v ./internal/handler \
  -run '^(TestOpenAIResponsesHandlerReturnsClean400JSONForGPT63ValidationErrors|TestOpenAIWSReasoningEffortPolicyForCompositePoolAccount|TestEnsureForwardErrorResponseSkipsCommittedPolicyDeniedResponse|TestOpenAIEnsureForwardErrorResponse_PreservesCommittedStreamError)$' \
  -count=1 -p 1 -parallel 1
```

C5：历史 compact fallback 故障 overlay。此命令是负向对照，预期退出码 1；不要用其失败作为产品回归。

```sh
git show 1a863eff7^:backend/internal/service/openai_compact_fallback.go \
  > "$overlay_dir/openai_compact_fallback.go"
printf '{"Replace":{"/src/backend/internal/service/openai_compact_fallback.go":"/overlay/openai_compact_fallback.go"}}\n' \
  > "$overlay_dir/overlay.json"
run_go_test -tags=unit -v -overlay=/overlay/overlay.json ./internal/service \
  -run '^TestOpenAIGateway_FixedHTTP400ExplicitCompactVersionLagSkipsFallback$' \
  -count=1 -p 1 -parallel 1
```

### 本机硬限探针与本轮阻塞

2026-12-13 在本机 Docker cgroup v2 上限 `128 MiB / 0.5 CPU`、`pids=64` 下，容器内只读 cgroup 文件分别为
`memory.max=134217728`、`memory.swap.max=0`、`cpu.max=50000 100000`、`pids.max=64`。两个 CPU 忙子进程运行
1.006 秒累计 CPU 0.500 秒；另一个 96 MiB 写页子进程在 64 MiB 总限下返回 -9。证据表明总限额覆盖容器内
子进程，但这只是隔离机制验证，不是 Go 测试证据。

本轮本机只有缓存的 `go1.27.5 darwin/arm64`，本地 Docker 镜像只有 `golang:1.27.4-alpine`，没有命令要求的
`go1.27.5 linux/arm64` 镜像。因此 C1–C5 均未启动，没有本轮退出码或耗时；最小解锁条件是预载准确的
Linux/arm64 1.27.5 工具链镜像并提供完整离线模块缓存，之后从预检开始串行执行。

### 上一轮历史结果（非本轮证据）

以下仅为旧 `taskpolicy` 环境下的历史观察，不证明修复后的 C3，也不证明子进程受内存硬限，不能作为本轮通过证据。

| 命令 | real / 包内时间 | 退出码 | 通过项计数 | 峰值 RSS |
| --- | --- | --- | --- | --- |
| C1 | 1.02s / 0.399s | 0 | 4 个顶层用例 | 164,610,048 B |
| C2 | 5.72s / 1.266s | 0 | 41 个顶层用例、148 个子用例，共 189 个 PASS 事件 | 1,819,574,272 B |
| C3 | 11.66s / 0.991s | 0 | 2 个顶层用例、5 个子用例，共 7 个 PASS 事件 | 1,612,398,592 B |
| C4 | 4.04s / 0.931s | 0 | 4 个顶层用例、6 个子用例，共 10 个 PASS 事件 | 1,627,062,272 B |
| C5（预期失败） | 6.94s / 1.131s | 1 | 3 个版本滞后子用例失败，2 个控制子用例通过 | 1,838,923,776 B |

## 未验证与限制

- 未使用真实供应商、真实账号、线上服务、密钥或线上数据库；真实 OAuth/PAT/SetupToken 和供应商套餐差异
  仍为 `unverified`。
- 未执行全量 Go 测试、集成测试、lint、前端或远端 CI；这些继续由候选分支 CI 负责。
- 测试只验证本地 handler/service 的可观察行为，没有证明真实模型目录、网络 TLS、数据库调度快照和线上
  版本状态一致。
- overlay 只复现一个已修复的版本滞后窗口，不代表所有历史版本都能无损编译或复现。
- 本轮未启动 C1–C5；修复后的测试代码尚未经过编译或执行，C3 以及 C5 的负向对照均为 `unverified`。
- `taskpolicy -m` 未覆盖本机 fork+exec 子进程，不把父进程限额、峰值 RSS、`ulimit -v` 或 `GOMEMLIMIT`
  当作硬内存证据；cgroup 探针只证明可用机制，不替代缺失的 Go 1.27.5 离线工具链验证。
