# Codex 0.179.0 Responses 兼容性核验

[最后一阶段](#固定直接-http-出站升级)记录所有者批准后的静态升级。前两阶段是当时保留 0.177.3 出站的入站修复证据。

## 历史入站基线

2026-12-22，fork 基线及本地 origin/main 均为 `5389d521af9eb7338a0e257ab0731819b343453b`。保持固定直接 HTTP 出站 0.177.3 和上游 WS 身份。生产未访问。

## 源码与范围

- openai/codex 的 rust-v0.177.3 为 `58a34cdec07973026e933ce8ee6d436df11d22b9`，rust-v0.179.0 为 `def35dcf1e9d26e96d542cbe87d9db15d088cb6b`。两版的 `codex-rs/protocol/src/openai_models/reasoning_effort.rs` 相同，Persistent 发送 disabled。`codex-rs/core/src/session/reasoning_effort.rs` 中新版新增读取活跃 pin 的方法，压缩后的重置状态不共享。两版内置 Astra 均声明 Lite 和最低 0.177.0。
- Wei-Shaw/sub2api #9376（`e397d7608a592c90e1e7a7be28c2c3a30d5d87cc`）已有本地移植 `4b165b5e998e5161f4065cdc2eedaacb4800d19c`。#9445（`e86e168009eee6ee31ae960d476d63999f418e7d`）的 Chat 回退已从序列化正文提取，补齐 Responses 的动态更新读取。#9464（`11e765b65ec65e2da8b2a4ff7c221f279c3769e7`，核验时未合入）仅采用 GPT-6.3 用量标签语义。
- 原始请求和转发正文分别取最后一个可识别的直接 input 数组更新。没有更新时回读顶层值。校验仍检查不支持的字段。仅用量把 disabled 记为 persistent。WS 透传接受新帧时更新请求和转发记录，沿用现有模型解析和传输。

## 断网 HTTP 采集

官方发布包 `codex-x86_64-unknown-linux-musl.tar.gz` 的 SHA-256 与发布摘要一致，为 `8b465d21c85547983e2b4c789f5c05075b746fcff7cd67455b65481c78c93e74`。解包后为 `edfc602904a8b44824d8741ee1c38574ba880734157e17181de72aa56deac316`。使用 linux/amd64 python:3.13-alpine3.24 只读容器，禁网，清空代理，chatgpt.com 指向回环，临时 CA，合成账号，模拟 accounts/check，拒绝 WS，模型目录使用二进制内置值。执行 codex exec --skip-git-repo-check，提示词为 Say ok。未安装独立 code-mode host。以下仅保留请求投影和压缩正文摘要。

| 模型及本地选择 | 捕获的 reasoning | 工具位置 | zstd 正文 SHA-256 |
| --- | --- | --- | --- |
| gpt-5.5 high | `{"effort":"high"}` | 顶层 tools | `deeb9a5b3b07cefad8329254ab7fd6fe3ce9cbedfbc0c97c0da2508c59d0a269` |
| gpt-6.3-astra persistent | `{"effort":"disabled","context":"all_turns"}` | 首项 additional_tools | `8df11b7cfc1c18af5d35c659305b1f7be4fc107771c10a8b0e36d062ba9d3c42` |

与仓内 0177 的 standard.json 和 astra.json 对比，顶层键集合相同，client_metadata 新见 originator=codex_exec。两次头名顺序分别等于 http.json 的 standard_and_compact_order 和 lite_order，zstd 帧头均为 28b52ffd0058，窗口 2 MiB，无字典或校验和。未对齐完整工具或提示词内容。未验证 0.179.0 原生 TLS、compact、真实供应商、原生 WS 交易或在线部署。

## 回归证据

基线 TestAstraPersistentAllowed 读到 nil，TestAstraPersistentCapped 已能正确降档但原始请求标签为空。候选以这两个用例分别检查原样保留和 xhigh 降档，并用 TestAstraActiveUpdateUsage、TestAstraWSTurnUsage、TestAstraWSMappedTurnUsage 检查缓存前缀、历史、转义更新、继承模型和新轮清空。TestForward_CodexExec0177NativeWireLayouts 对仓内固定夹具追加合成更新，覆盖 Standard、Lite、透传与普通 HTTP。动态更新样本均由测试构造。

本地验证使用断网容器、1 CPU、4 GiB 硬限制、GOMEMLIMIT=2600MiB、GOMAXPROCS=1，单包串行执行 go test -tags=unit -count=1 -p 1 -parallel 1 并指定 -run。service、pkg/openai、pkg/tlsfingerprint、handler/dto、handler 的定向用例通过。Python 监控离线套件 68 项通过。缺少离线 pnpm 包，未运行前端整套测试。通过 Vue 3.5.43 SSR 实际渲染 UsageTable.vue 的 reasoning_effort 插槽与原格式化函数，允许时单行 Persistent，降档时另起一行 ↳ XHigh。未运行浏览器整页或远端 CI。

## 独立审查后的回归

2026-12-22，以 `cbd4cab4a3f8d1f12b8bf9138476edec07dd5d8f` 为修复前基线。新增用例先在该版执行，使用合成数据、断网容器及本地回环。表中原始结果仅描述各用例所覆盖的路径。

| 编号 | 修复前观察 | 候选断言 |
| --- | --- | --- |
| B1 | 纯公开对象在顶层记为空，在更新中回读 low，更新对象也未降档 | TestPublicPersistentUsage 和 TestPublicPersistentCapped 将公开对象与 Codex disabled/all_turns 分开覆盖。允许时原样传输并记 persistent。别名解析为 Astra 后，限制生效于活动更新，降档只移除 persistent，保留同级字段。拒绝策略返回错误。 |
| B2、N2 | 续帧不带模型，原生 WS 路径请求档为 low，桥接路径为 xhigh | TestAstraIngress 用本地 WebSocket 连接发送两帧 response.create，首帧 alias 经渠道和账号映射到 Astra，次帧省略模型。两种路径都从策略前帧读取 persistent，转发 xhigh，顶层仍为 low。模拟上游以捕获连接或 HTTP 记录器实现。 |
| B3 | 账号别名、渠道与账号组合、渠道放行三种请求档均为 low | TestResponsesMappedPersistentUsage 以 HTTP handler、模拟账号、真实模型映射逻辑和用量仓库桩检查请求档与出站正文，覆盖放行、降档。 |
| B4 | 0.179.0 的 client_metadata.originator 被带到固定 0.177.3 出站 | TestForward_CodexExec0177NativeWireLayouts 在 Standard/Lite 的普通与透传分支检查仅去除该版本新增的身份字段。保留官方 HTTP 头和其余元数据。未改 WS 身份、TLS 或版本。 |
| B5 | Responses 形态经 Chat 入口放行、降档均记录 low | TestAstraChatShape 对最终转发正文与结果进行核对，分别记录 persistent 和 xhigh。 |
| N1 | DTO 将 persistent 与 none、未知值视作相同空档 | TestUsageLogFromService_Persistent 区分未分级的不同标签。Vue SSR 实测管理表格允许时显示 Persistent，降档另显示 ↳ XHigh。 |
| N3 | 原分组策略独立检查顶层值和最后可识别的更新 | TestPublicPersistentCachePolicy 锁定原有限制。顶层超限且当前为 low 时，deny 仍拒绝，降档时限制顶层且用量为 low。已被后续更新覆盖的历史项保持原样。未放宽缓存策略。 |

本轮未增加供应商调用，也未切换固定版本。合成 SSE 用量只用于测试入账字段，不代表供应商计费。

## 固定直接 HTTP 出站升级

2026-12-22 从干净的 `37fefe77382e00f8d6e7209ebc1e1cb80e7d0b6d` 开始。所有者本轮批准直接 HTTP 的 0.179.0 静态版本。验证覆盖本地候选，不更新生产与监控基线。本地 `origin/main` 仍指向 `5389d521af9eb7338a0e257ab0731819b343453b`，未刷新远端。

### 官方实采与差异

[实采方法与版本差异](../backend/internal/service/testdata/codex_exec_0179_linux_amd64/README.md)和[发布摘要、容器、各次压缩正文摘要](../backend/internal/service/testdata/codex_exec_0179_linux_amd64/provenance.json)配套使用。本轮同时核对官方 CLI 和 code-mode-host，使用只读断网容器、回环 HTTPS、合成认证、`Say ok` 和本地 SSE。早期仅 CLI 的采集记录继续保留。两次启动的工具和配置更新可不同。

| 项目 | 观察与候选行为 |
| --- | --- |
| 版本与头序 | 0.177.3 基线在新断言下仍发旧版本。新捕获的固定头值仅 version 和 UA 改变。Standard、Lite、Compact、Cookie 与 turn state 的顺序未变。`TestCodex0179HTTP` 用实际请求构造器、头序写入器及 zstd 解码核对版本、元数据关联、正文与每次尝试的原文。 |
| 元数据 | 官方 `core/src/client.rs` 在 HTTP 请求构建时传入 originator。新样本的 `client_metadata.originator` 全为 `codex_exec`，旧出站删除此字段。本次在固定 HTTP 最后一次整理会话元数据时写入。监控用布尔检查核对头和正文，双方同缺为 unverified，双方同错为 drift。旧版缺失字段不触发新版证据要求。 |
| 正文与工具 | 最新 CLI 样本仍省略顶层 instructions。Standard、Compact 的 tools 多出 list_mcp_resources、list_mcp_resource_templates 和 read_mcp_resource，Lite、Astra 的 functions.exec 描述有变。网关保留调用方工具和提示。`TestForward_CodexExec0179NativeWireLayouts` 在普通、透传路径完整比对解码 JSON，仅归一账号隔离标识和明确预期的降档字段。保留 0158、0171、0177 历史输入测试。 |
| 动态强度 | `core/src/session/reasoning_effort.rs` 按受信任历史和 pin 决定是否记录更新，`core/src/client.rs` 还检查模型能力。本轮 Lite 末项 low，Astra 末项 disabled。顶层同值。网关保留历史，不替外部客户端生成或去重更新。顶层及活动项分别受限，历史前缀不动。实采 Astra 在 xhigh 上限下两处均降为 xhigh，原始请求档 persistent。分歧值和旧缓存使用合成用例。 |
| Compact 与流式 | 通过本地合成 plan 调用、超出阈值的用量事件和压缩结果得到三次 POST。第二次走 Responses V2，最后一项是 compaction_trigger，第三次携带 compaction。摘要为 auto 时实采 sequential_cutoff。gzip、zstd SSE 和错误体按仓内 repository 解压回归核对，另测了重试、首输出超时、套餐限制和版本拒绝。 |
| 版本下限 | 两版官方 `models-manager/models.json` 均有 15 个模型，slug 集合、minimal_client_version、use_responses_lite、默认及支持的推理档位相同。仓内 5 项带最低版本的内置描述符最高为 Astra 的 0.177.0。门禁接受 0.179.0 并拒绝合成的 0.179.1 下限。真实套餐限制保留冷却和切号，已知版本滞后不误冷却。 |
| TLS 互操作 | 另起仅信任临时根的隔离容器，不设客户端 CA 环境变量或代理，官方程序在三种模型上完成 TLS 1.3 与 HTTP/1.1。恢复原始容器信任根后，Standard 进程退出 1，服务端记录 60 次 unknown CA 告警，零 Responses POST。`TestCodex0179TLSInterop` 用独立 Linux 测试进程验证现有网关传输握手及 SSE，证书验证保持启用。未改 TLS profile，未采集或宣称 0.179.0 指纹相等。 |
| 隔离 | `TestCodex0179Isolation` 以入站 0.177.3 和 9.99.9 核对固定 HTTP，WS 桥接调用实际的 upstreamWSWire 构造器，API Key 和桥接均核对未注入固定字段的正文。另有 Cookie、插件、TLS、OAuth、PAT 和 SetupToken 的模拟账号测试。WS 兜底 0.146.0，前端目录查询 0.177.3。 |

### R2 与前序回归

| 场景 | 基线与处理 |
| --- | --- |
| 混合 effort 和公开对象 | 原分组策略将对象视为超出固定档位，用量却记 low 或 high。官方 CLI 未给出混合样本。依据既有分组规则，`TestAstraMixedPersistent` 统一将对象记为 persistent，保留放行原文，降档移除对象并记录 xhigh。`TestAstraMixedPersistentRetainsValidation` 检查显式固定档的拒绝映射和非法值校验仍生效。 |
| 首输出超时 | `config.go` 仅为 high、xhigh、max 指定额外超时。原行为符合约定，未新增配置或修改计时器。`TestAstraFirstOutputTimeout` 用 120 秒与 300 秒分别核对 high→low、low→max、high→Persistent、low→Persistent 受限至 xhigh。 |
| WS v2 passthrough | `TestAstraPassthroughLocal` 以两个真实回环 WS 端点传递两帧 response.create。透传按既有约定忽略账号普通 model_mapping，测试采用渠道映射。首轮 alias→Astra 为 low，续轮省略模型并携带公开对象更新，原始档 persistent，实际帧与结果 xhigh，顶层仍为 low。非透传、桥接与 HTTP 账号和渠道映射另由 `TestAstraIngress`、`TestResponsesMappedPersistentUsage` 等覆盖。 |
| OAuth 纯公开对象 | 旧版普通和透传会在分组处理后补入模型默认 low。`TestAstraPublicOAuth` 确认放行时不补固定档，保留对象、摘要和同级设置，降档时实际正文与用量同为 xhigh。 |

### 本地验证边界

- Go 1.27.5 使用无外网的容器和复用缓存，硬限 1 CPU、4 GiB，`GOMAXPROCS=1`、`GOMEMLIMIT=2600MiB`、`-p 1 -parallel 1 -count=1`。按 [离线工作流](../.github/workflows/codex-alignment.yml) 正则逐包跑 pkg/openai、pkg/tlsfingerprint、repository、service 和 server/middleware，另跑 handler、handler/dto 的定向回归及 pkg/codexprobe 的 `-race -run '^TestProbe'`。原 middleware 正则无匹配，已增加 GroupModelAllowlist。
- 离线 Python 监控 69 项、模型升级工具 44 项。工具默认生成 0179 HTTP、正文和 Linux TLS 互操作测试入口，显式 0177 仍选历史夹具。
- 按锁文件在临时目录安装公开依赖，禁用安装脚本，断网执行前端关键集及目录、用量、格式化等 42 个文件 723 项测试和 vue-tsc。回环展示真实 UsageTable、DataTable 和样式，合成两行。无头 Chrome 桌面 1120 像素及移动 392 像素视口分别核对 DOM 和截图。放行时一行 Persistent，降档时另显示 ↳ XHigh。
- 未连接真实供应商或使用真实凭据。未运行正式账号的 WS、付费请求、全量 Go、集成、lint、远端 CI、迁移、生产巡检、发布或部署。未实测的供应商接受度、官方无工具 Lite、真实动态变档和线上版本均为 unverified。合成用量不代表账单。

## 2026-12-22 补验清单

起点 `244faa1c6e7cf6299fb94be0540ca3662f520b7e`，授权和候选均为直接 HTTP 0.179.0。本地缓存 `origin/main` 为上文 5389d521a，`git show origin/main:backend/internal/service/openai_codex_native_http.go` 为 0.177.3。远端 main、生产与宿主机批准值未刷新。下列“前验”仅指上文已有本地记录，不能转作新提交的结果。

### 阶段一

- 对照 GitHub API `repos/openai/codex/releases/tags/rust-v0.179.0` 的 release 487135826，重新下载该发布的两份 musl 归档。解包前后分别 `shasum -a 256`，全部匹配 [provenance](../backend/internal/service/testdata/codex_exec_0179_linux_amd64/provenance.json)，容器内 `codex --version` 为 0.179.0。
- 对 `backend/internal/service/testdata/codex_exec_{0177,0179}_linux_amd64/` 用 Python json.load 比较 http.json，除 version、user-agent 外头值、头序、摘要流式选项及 zstd 描述相同。standard、lite、astra、compact 四份 JSON 顶层键集相同，metadata 仅新增 originator。具体内容差异见上表。复用原检查 CA 下的采集，未保留压缩原文，无法重算原压缩字节摘要。
- 新增 `backend/internal/pkg/tlsfingerprint/testdata/codex_exec_0179_linux_amd64_clienthello.json`。详见[原生回退取证](../backend/internal/service/testdata/codex_exec_0179_linux_amd64/README.md#independent-native-trust-run-2026-12-22)。仅回退 span 内的路由发现可比。原始信任拒绝本地证书，POST 级别未验。0158、0171、0177 保留为历史入站兼容及 0177 TLS 比较依据。

### 阶段二逐项复核

后端文件相对 `backend/internal/`。Go 复验入口为单包 `GOMAXPROCS=1 GOMEMLIMIT=2600MiB go test -tags=unit -count=1 -p 1 -parallel 1 -run REGEX ./internal/PACKAGE`，使用 codex-alignment.yml 正则，另含下表头序、Cookie、指令和冷却用例。表内已注明本次静态检查与前验边界。

| 路径 | 复核结果及未动原因 |
| --- | --- |
| service/openai_codex_native_http.go、openai_gateway_service.go | 固定 0.179.0，WS 兜底 0.146.0。TestCodex0179Isolation 前验通过。 |
| service/openai_codex_exec_lite.go、openai_codex_http_mode.go | 工具、指令位置同实采。baseline_selected 与 unverified 分列，日志取 codexExecHTTPVersion。 |
| service/openai_codex_version_cooldown_guard.go、openai_codex_version_cooldown_guard_test.go | 前验版本拒绝及真实套餐分支通过，沿用已有判断。 |
| pkg/openai/codex_bundled_models.go | Astra 0.177.0 下限满足，未发现需同步的目录变化。 |
| pkg/tlsfingerprint/httporder.go、profiles.go、httporder_test.go | 头序及显式 accept-encoding 不变。TestOpenAIHeaderOrder、TestNewOrderedWriteConn 单列，原生证据不用于改写生产 profile。 |
| pkg/codexprobe/probe.go、wire.go、probe_test.go、repository/codex_alignment_probe.go | UA 结构不变，沿用 direct_egress、account_ids 和发行版名特例。TestProbe 前验含 race。 |
| service/openai_codex_0179_reference_test.go | TestCodex0179HTTP、Isolation 及 TestForward_CodexExec0179NativeWireLayouts 前验通过，复用四份正文。 |
| pkg/tlsfingerprint/codex_0179_reference_test.go | 原 TestCodex0179TLSInterop 补验前单跑通过。新增 NativeHTTPFallbackOffer 子测读取独立来源、校验摘要和 0177 公共字段，原握手测试保留。 |
| service/openai_codex_version_floor_test.go、openai_codex_minimal_client_version_test.go | 前一文件不存在，下限和上游隔离由后一文件 TestCodexPinnedEgressVersionMeetsBundledMinimalClientVersions、TestCodexUpstreamFallbackVersionAndIsolationInvariants 覆盖。 |
| service/openai_codex_exec_wire_contract_test.go、openai_instructions_fork_contract_test.go | 旧格式提升与调用方指令所有权保持。额外选择 TestOpenAIPassthroughForkInstructionsAreCallerOwned。 |
| repository/http_upstream_codex_decompression_test.go、upstream_cookie_jar_test.go | 压缩响应及账号 Cookie 前验通过，另选 UpstreamCookie。 |
| frontend/src/api/codex.ts、api/__tests__/codex.spec.ts、components/keys/__tests__/UseKeyModal.spec.ts（均在 frontend/src 下） | grep 核对三处目录版本均为 0.177.3。未动 UI。前验已跑，本轮 pnpm 9 离线缺 components-sdk，pnpm 11 缺 airtracker 元数据，未重跑 Vitest。 |
| .github/workflows/codex-alignment.yml | approved_body_fixture_version 已为 0.179.0，远端结果未知。 |
| tools/codex_alignment/{evidence,runner,capture,test_monitor,test_reporting}.py | 0179 originator 与 0177 安装 ID 门槛并存。runner 的首个 hello 不提供 HTTP 回退定位，未用于本次取证。监控行为保留。 |
| scripts/model-upgrade/{upgrade,test_upgrade,test_preflight}.py | 既有 Linux 测试名包含新子测，旧版本入口保留。 |
| FORK_CONTRACT.md、GLOSSARY.md | 已批准 0179，未集成，不改历史状态，无新术语。 |
| docs/CODEX_EXEC_WIRE_CONTRACT.md、CODEX_ALIGNMENT_MONITOR.md、CODEX_ALIGNMENT_RUNBOOK.md | 前者补充证据范围，后两者已区分候选和宿主机批准值。 |

### 后续门禁

3. 推送与三项远端 CI 未授权。OAuth、PAT、SetupToken 各路由、工具续轮和实时模型目录均未验，需独立真实调用许可。
4. 合入、Release 新标签与生产停机升级分别待批准。Release 必需，未验证镜像摘要、数据库或生产健康。
5. 部署验收后方可授权同步 /opt/sub2api-alignment 与 build.json、备份调整 /etc/sub2api-alignment/config.json、检查 /var/lib/sub2api-alignment-deployment-20261018/observer.json 和 /etc/systemd/system/codex-alignment.service.d/egress.conf、仅核对 /var/lib/sub2api-alignment/native-home/auth.json 到期及账号摘要。以上及沙箱 acceptance、两个 timer 均未执行。
6. 全局技能历史、工单回填与关闭均未授权，待验收证据。

### 补验执行记录

- `UV_OFFLINE=1 uv run --with-requirements tools/codex_alignment/requirements.txt python -m unittest discover -s tools/codex_alignment -p 'test_*.py' -v` 69 项通过。`python3 -m unittest discover -s scripts/model-upgrade -p 'test_*.py' -v` 44 项通过。
- `gofmt -l` 检查改动的 Go 文件，`git diff --check` 无输出。Python 对 0179 offer 逐字段与 0177 公共投影比较，无差异。Docker 在初次 Go 握手测试通过后停止，新的 Go 子测、逐包复验、race 及 vet 需以最终提交的独立执行结果为准。
