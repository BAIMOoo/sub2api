# Codex 0.179.0 Responses 入站兼容性核验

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
