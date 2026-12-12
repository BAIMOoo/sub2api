# Sub2API 模型清单升级离线工具

`scripts/model-upgrade/upgrade.py` 把本地模型清单对比、最小接口用例生成、发布前检查和脱敏验收证据汇总放在一个命令里。它面向当前 Sub2API 的 Codex 模型升级场景，默认复用仓内 `codex exec 0.177.3` 离线夹具入口。

## 边界

- 只读本地 JSON。工具不访问网络、供应商、数据库、密钥或真实账号。
- 不执行清单或验收证据中的任何命令。证据 schema 会拒绝 `command` 等未知字段。
- 不存在“根据两次成功自动推断所有账号已测”的规则；矩阵按预期账号逐格计算。
- 不验证账号归属、请求真实性或发布授权。没有证据的格子只能是 `unverified`。
- 不改现有 Go 测试、模型清单、监控、CI、版本或业务代码。

## 输入来源

### 仓库固定的模型目录

当前基线直接使用：

```text
backend/internal/pkg/openai/codex_*.json
```

目录模式会读取所有 `codex_*.json`，因此可以直接比较固定描述符和指定本地快照。单项描述符也受支持。

### 已有合规入口获取本地快照

工具本身不包含抓取命令。只在已授权的既有环境里使用现成入口，然后把得到的 JSON 保存到本机：

- 仓内请求格式与 Catalog Client Version 入口：`frontend/src/api/codex.ts` 的 `fetchCodexModelsManifest` / `buildCodexModelsManifestUrl`。当前默认版本为 `0.177.3`，对应 `/v1/models?client_version=...`。
- 后端模型目录入口：`GET /backend-api/codex/models`，实现和测试见 `backend/internal/handler/openai_codex_models_handler.go`、`backend/internal/service/openai_codex_models_service.go`。
- 已授权的 Codex 对齐采集流程会读取隔离目录中的 `models_cache.json`；读取位置见 `tools/codex_alignment/runner.py`。只复制脱敏后的目录 JSON，不复制账号、令牌、Cookie、代理或原始请求。

远端获取不是本工具的步骤，也不在本次交付中执行。拿到文件后，先记录本地摘要并做结构校验：

```bash
shasum -a 256 "$HOME/model-snapshot.json"
python3 scripts/model-upgrade/upgrade.py compare \
  --old backend/internal/pkg/openai \
  --new "$HOME/model-snapshot.json" \
  --pinned-version 0.177.3 \
  --format json
```

摘要只用于固定本地输入来源，不能证明文件由官方签发。工具能校验 JSON、版本号、slug、重复项、别名目标和版本下限，不能替代公开来源核对。

## 支持的清单形状

支持三种本地输入：

1. 单个模型描述，顶层有 `slug`。
2. `{"models": [...]}` 清单，可带 `catalog_version`、`client_version` 和 `aliases`。
3. 一个只含 `codex_*.json` 描述符的目录。

`aliases` 是可选对象，例如：

```json
{
  "catalog_version": "0.177.3",
  "aliases": {
    "gpt-6.2-sol-high": "gpt-6.2-sol",
    "gpt-6.3-astra-persistent": "gpt-6.3-astra"
  },
  "models": [
    {"slug": "gpt-6.3-astra", "minimal_client_version": "0.177.0"}
  ]
}
```

工具比较新增、删除和以下关键能力字段：最低客户端版本、Lite 声明、上下文窗口、压缩阈值、推理等级、输入模态、工具模式、搜索能力、可见性、优先级等。数组型能力字段会按集合语义排序，避免仅因顺序变化产生噪声。

别名检查包括目标不存在、目标为循环、别名与模型同名冲突。版本检查包括：

- `--pinned-version` 低于任一模型 `minimal_client_version`；
- 清单自身的 `catalog_version` / `client_version` 低于模型最低版本；
- 两版清单目录版本不同会在输出中单列，但版本变化本身不等于失败。

## 验收证据格式

证据必须是脱敏聚合数据。账号只使用不可逆、不可识别个人的本地别名，例如 `sample-a`、`sample-b`；不要放邮箱、真实账号 ID、令牌、Cookie、请求正文或命令。工具严格拒绝未知字段；拒绝非法标识或版本时只报告字段/索引位置，不回显原始输入值。

```json
{
  "schema": 1,
  "expected_accounts": ["sample-a", "sample-b"],
  "expectations": [
    {
      "stage": "offline_fixture",
      "model": "gpt-6.3-astra",
      "scenarios": ["responses_standard", "responses_lite", "responses_compact"],
      "accounts": ["sample-a", "sample-b"]
    }
  ],
  "observations": [
    {
      "stage": "offline_fixture",
      "model": "gpt-6.3-astra",
      "scenario": "responses_standard",
      "account": "sample-a",
      "result": "pass",
      "reason_code": "fixture_ok"
    }
  ]
}
```

字段说明：

| 字段 | 规则 |
| --- | --- |
| `schema` | 必须为 `1` |
| `expected_accounts` | 本次计划覆盖的脱敏账号别名，不能重复；每个成员必须至少进入一个 `expectations[].accounts` |
| `expectations` | 每个阶段、模型、场景的预期账号；省略 `accounts` 时使用全部预期账号 |
| `observations` | 每次实际观察；`result` 只能是 `pass`、`fail`、`unverified` |
| `reason_code` | 可选、小写蛇形；用于给失败或未验证补充本地原因 |

同一个阶段、模型、场景、账号可以有多条观察。两条 `pass` 仍只代表一个账号通过，另外的账号不会自动变绿；输出会保留观察次数。`fail` 优先于 `unverified`，`unverified` 和缺失观察都优先于 `pass`。超出最小生成清单且模型存在的额外阶段/场景会作为信息性覆盖保留，但不会替代任何必需模型/场景的缺测；额外覆盖自身失败或未验证仍会阻止绿灯。

## 完整流程

下面的样例全部是合成数据，不会联网，也不代表真实供应商结果。

### 1. 无变化

```bash
PYTHONDONTWRITEBYTECODE=1 python3 scripts/model-upgrade/upgrade.py compare \
  --old scripts/model-upgrade/examples/catalog-old.json \
  --new scripts/model-upgrade/examples/catalog-old.json \
  --pinned-version 0.177.3
```

预期：新增、删除、字段变化和模型级用例均为空，退出码 `0`。

### 2. 清单对比、变更和用例

```bash
PYTHONDONTWRITEBYTECODE=1 python3 scripts/model-upgrade/upgrade.py compare \
  --old scripts/model-upgrade/examples/catalog-old.json \
  --new scripts/model-upgrade/examples/catalog-new.json \
  --pinned-version 0.177.3
```

合成样例演示：

- 新增 `gpt-6.3-astra`；
- 删除旧样例模型；
- `gpt-6.2-sol` 的上下文窗口、推理等级和输入模态字段变化；
- 别名新增与一致的目标映射；
- 新增模型的 Standard、Lite、Compact 用例，以及字段变化对应的定向用例；
- 复用仓内 `TestForward_CodexExec0177NativeWireLayouts` 等精确离线入口。

退出码为 `0` 表示对比本身没有本地一致性阻断；出现版本下限或别名不一致时退出 `1`。

### 3. 不完整证据

```bash
PYTHONDONTWRITEBYTECODE=1 python3 scripts/model-upgrade/upgrade.py report \
  --old scripts/model-upgrade/examples/catalog-old.json \
  --new scripts/model-upgrade/examples/catalog-new.json \
  --pinned-version 0.177.3 \
  --evidence scripts/model-upgrade/examples/evidence-incomplete.json
```

该样例只包含同一示例账号 `sample-a` 的两次 Standard 成功。输出会显示：

- `sample-a` 的 Standard 格子为通过，观察次数为 2；
- `sample-b` 仍是未验证；
- Compact 没有证据，仍是未验证；
- 总结论为未验证，退出码 `2`。

这是必须保留的反例：两笔同账号成功不能证明第二个账号或 Compact 场景已测。

### 4. 补齐证据

```bash
PYTHONDONTWRITEBYTECODE=1 python3 scripts/model-upgrade/upgrade.py report \
  --old scripts/model-upgrade/examples/catalog-old.json \
  --new scripts/model-upgrade/examples/catalog-new.json \
  --pinned-version 0.177.3 \
  --evidence scripts/model-upgrade/examples/evidence-complete.json \
  --format json
```

合成补齐文件覆盖 2 个阶段、2 个模型、3 个场景、2 个预期账号，共 24 个矩阵格。全部通过时退出码为 `0`。这仍然只证明合成证据矩阵通过，不是线上发布授权。

### 5. 明确失败

```bash
PYTHONDONTWRITEBYTECODE=1 python3 scripts/model-upgrade/upgrade.py report \
  --old scripts/model-upgrade/examples/catalog-old.json \
  --new scripts/model-upgrade/examples/catalog-new.json \
  --pinned-version 0.177.3 \
  --evidence scripts/model-upgrade/examples/evidence-failed.json \
  --format json
```

样例在 `provider_live / gpt-6.3-astra / responses_compact / sample-b` 放入明确失败。结果应为 `23` 个通过、`1` 个失败、`0` 个未验证，总结论失败，退出码 `1`。失败不会被其他账号或场景的成功抵消。

### 6. 错误输入

```bash
PYTHONDONTWRITEBYTECODE=1 python3 scripts/model-upgrade/upgrade.py compare \
  --old scripts/model-upgrade/examples/catalog-old.json \
  --new scripts/model-upgrade/examples/invalid-catalog.json \
  --format json
```

样例含重复 slug。显式传入空的 `--pinned-version` 或 `--evidence` 也会 fail-closed，而不是关闭门禁或丢弃参数。标准输出为空，标准错误给出 JSON 错误对象，退出码 `64`，不会打印 traceback，也不会回显被拒绝的敏感值。

## 退出码

| 退出码 | 含义 |
| --- | --- |
| `0` | 对比输入有效且无一致性问题；`report` 模式下已有证据全部覆盖并明确通过 |
| `1` | 发现本地一致性阻断，或证据中至少一个失败；失败优先于未验证 |
| `2` | 无明确失败，但存在缺失账号、缺失场景、缺失预期或 `unverified` 证据 |
| `64` | 参数、文件、JSON、schema、标识或版本输入错误；显式空参数同样报错 |

`compare` 不产生验收状态；`report` 即使证据全绿，只要版本下限、别名等对比问题存在，退出码仍为 `1`。

## 人读与 JSON

默认是中文人读输出。首行 `总结论` 与 JSON 顶层 `status` / 进程退出码一致；验收段落单独显示 `证据矩阵结论`，因此清单一致性问题不会被矩阵全绿掩盖。加 `--format json` 后输出稳定排序的 JSON，包含顶层 `status` / `exit_code` 和：

- `comparison`：目录版本、模型/别名计数、新增、删除、能力字段、别名和问题；
- `interface_cases`：由差异生成的最小接口用例和已有离线入口；
- `pre_release_checklist`：本地命令、残留引用检查和人工授权项；
- `acceptance`：阶段、模型、场景、预期账号、实际覆盖、观察次数和状态，以及缺失计划账号与不抵扣缺测的额外覆盖。

输出不含时间戳、绝对工作目录或输入中的未知字段，便于重复比较。

## 复用现有离线入口

工具只生成入口，不执行命令。当前 `0.177.3` 基线复用：

| 目的 | 现有入口 |
| --- | --- |
| 版本下限 | `backend/internal/service/openai_codex_minimal_client_version_test.go` 的 `TestCodexPinnedEgressVersionMeetsBundledMinimalClientVersions` |
| Standard/Lite/Compact | `backend/internal/service/openai_codex_0177_reference_test.go` 的 `TestForward_CodexExec0177NativeWireLayouts` |
| HTTP 报文 | 同文件的 `TestCodex0177HTTPWireReference` |
| 原生 TLS | `backend/internal/pkg/tlsfingerprint/codex_0177_reference_test.go` 的 `TestCodex0177ClientHelloMatchesNativeReference` |
| 别名映射 | `backend/internal/pkg/openai/codex_bundled_models_test.go` 的 `TestBundledCodexMinimalClientVersionAliases` |

工具打印的命令已使用 `GOMAXPROCS=1`、`-p 1 -parallel 1` 和单包 `-run`。当前 `backend/go.mod` 要求 Go `1.27.5`；本地工具链或缓存镜像版本不匹配时，不得降级验证或补网下载。本机是否需要执行、执行时如何施加 CPU/内存硬上限，按根目录 `AGENTS.md` 的约束处理；耗时和退出码应单独记录。不能把命令“已列出”写成“已执行通过”。

## 仍需人工或后续授权

以下项目不在本工具能力边界内，报告中始终保留为人工项：

- 使用真实供应商账号、真实凭据或线上服务验证；
- 对 OAuth、PAT、SetupToken 等凭据类型分别进行供应商级覆盖；
- 证明每个计划账号都有可接受的模型权限、Lite/Standard 模式和 Compact 能力；
- 上游清单来源、发布摘要和官方二进制真实性的人工复核；
- 候选分支 CI、合并、打标签、部署和生产验收。

缺失这些证据时，结论只能是未验证或仅限本地矩阵通过，不能写成“全部账号已通过”或“可以发布”。

## 测试与确定性

工具只用 Python 标准库。17 项测试不联网、使用临时目录和合成数据，覆盖无变化、新增/删除/字段变化、坏 JSON 结构、别名与版本不一致、同账号重复成功、缺失 Compact、补齐、明确失败、命令字段拒绝、目录导入，以及本次 R1 的 5 组反例：额外通过覆盖不得抵扣缺测、人读总判定一致、计划账号必须出现、显式空参数报错、错误不回显敏感输入：

```bash
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover \
  -s scripts/model-upgrade -p 'test_*.py' -v
```

测试同时比较重复运行的人读/JSON核心结果及退出码。生成器排序了模型、字段、别名、阶段和场景；不应在工具输出中加入当前时间或随机 ID。

## 排障

- “找不到输入文件”：使用仓库根目录相对路径，或确认 `$HOME` 展开后的本地文件确实存在。
- “模型 slug 重复”：目录内不能同时放同 slug 的旧、新快照；一次只给一个版本目录。
- “catalog/client version 不一致”：多文件清单声明了不同目录版本，先拆成两个输入。
- “别名目标不存在”：检查目标是否为当前新清单中的 slug；不要拿旧清单和残缺别名文件混合。
- “缺少预期覆盖”：新增/变化模型已有生成用例，但证据 `expectations` 没为该模型/场景声明计划。
- “未验证”：查看对应阶段的账号格子；`observations: 0` 或 `missing_observation` 都不是通过。
- “缺失计划账号”：把该账号加入至少一个阶段的 `expectations[].accounts`，再补齐对应观察；只在其他额外场景出现也不能替代生成清单中的必需缺测。
