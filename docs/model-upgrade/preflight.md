# Sub2API 模型升级本地预检

`scripts/model-upgrade/preflight.py` 是提交前的只读增量检查入口。它面向模型升级相关的本地改动，检查实际会被提交的暂存索引快照，并复用仓库现有工具和 CI 约束，不替代远端 CI。默认从仓库根执行：

```bash
python3 scripts/model-upgrade/preflight.py
python3 scripts/model-upgrade/preflight.py --json
```

机器可读模式只向 stdout 输出 JSON；人读模式会逐项显示 `PASS`、`FAIL`、`SKIPPED`、`INCOMPLETE` 及耗时。脚本不会格式化、修复、安装、下载、启动服务、执行全量构建或改写仓库文件。Git 索引会以只读方式物化到系统临时树，所有静态工具只在该临时树中运行。

## 退出码和结论

| 退出码 | 总结论 | 含义 |
| --- | --- | --- |
| `0` | `pass` | 所有适用且必查的本地检查均通过，没有必查项未验证。 |
| `1` | `fail` | 至少一项必查失败，例如版本不一致、格式错误、未用代码提示或锁文件漂移。 |
| `2` | `incomplete` | 没有失败，但至少一项必查因工具缺失、版本不匹配或时间预算不足而无法验证；不得视为全绿。参数或仓库发现错误也返回 `2`。 |

`SKIPPED` 只表示该检查对本次改动不适用，例如没有改动 Go 文件时跳过 Go lint。`INCOMPLETE` 表示检查本应执行但没有得到可信结论。失败优先于未完成。

## 检查项

| 检查 ID | 内容 | 失败或未完成条件 |
| --- | --- | --- |
| `toolchain_alignment` | 解析 `backend/go.mod` 的 Go 版本，并核对所有 Go 构建镜像、CI `go-version-file` 和精确的 `go version \| grep -q` 断言。 | 任一镜像未钉版本或版本不一致、断言不一致、硬门禁 workflow 缺少断言，或找不到声明。 |
| `lockfile_contract` | 检查 `backend/go.sum`、`frontend/pnpm-lock.yaml` 等锁文件存在，且 `backend-ci.yml` 使用对应缓存和生效的 `--frozen-lockfile` 安装步骤。 | 锁文件缺失、CI 接线缺失、`--frozen-lockfile=false`，或安装步骤/作业被 `if: false` 禁用。 |
| `changed_files` | 对基线到索引的暂存 diff 执行 `git diff --cached --check`；从索引快照读取 Python/JSON/Go 内容，Python 做 AST 语法解析，JSON 做解析，Go 文件用 `gofmt -l` 检查。 | 尾随空白/冲突标记、无效 UTF-8、语法错误、未格式化 Go 文件；读取或工具故障为未完成。 |
| `staged_snapshot` | 检查索引与工作树是否一致。 | 存在未暂存或未跟踪路径时为 `INCOMPLETE`，因为实际提交不会包含这些磁盘版本。 |
| `local_go` | 仅在需要 Go 验证时确认本机 Go 版本精确等于 `backend/go.mod`，并固定 `GOTOOLCHAIN=local`。 | 工具缺失、版本探测超时/失败、版本不一致时为未完成，避免隐式联网下载工具链。 |
| `go_lint_hints` | 在索引快照中对所有受影响的后端 Go 包运行完整包 lint；只删除文件的包也会纳入，因此调用者删除造成的旧行 unused 提示不会被 diff 行过滤掉。 | 报告受影响包的 lint/未用代码提示为失败；工具缺失、版本探测超时/失败或版本不符时为未完成。该输出只是 lint 提示，不是编译结论。 |
| `dependency_locks` | 仅在相关清单变化时运行：Go 在索引快照中使用离线 `go mod tidy -diff`；前端在快照内单独的临时目录运行 frozen pnpm 锁校验。 | 明确的 `pnpm-lock.yaml` 待更新或配置不匹配为失败；项目包管理器冲突、缺缓存、启动错误等不能证明锁漂移时为未完成。 |
| `read_only` | 在 Git 工作树 diff/status 前中和仓库配置的 clean/process 过滤器，并比较检查前后的索引/工作区 diff、状态和未跟踪文件内容摘要。 | 过滤器无法安全中和，或任何仓库内容被检查过程改变时为失败/未完成。 |

没有配置 Python/前端 formatter 时，预检不猜测代码风格；Python 只验证语法，前端 ESLint、typecheck 和 Vitest 仍由 `backend-ci.yml` 的完整 CI 负责。YAML 也没有引入第三方标准库替代实现。

## 基线和覆盖范围

默认基线是 `HEAD`，因此普通开发时应先暂存预期提交的改动，再比较索引快照：

```bash
git add <paths>
python3 scripts/model-upgrade/preflight.py
```

如果只改了工作树但没有暂存，`staged_snapshot` 会明确标记 `INCOMPLETE`；不能用磁盘上修好的版本覆盖暂存区内仍有错误的对象。要在本地提交后比较整个分支：

```bash
python3 scripts/model-upgrade/preflight.py --baseline <local-base-sha>
python3 scripts/model-upgrade/preflight.py --baseline <local-base-sha> --json
```

基线必须是本机已有的 commit 或 ref。脚本只执行本地 `git rev-parse`、`git diff` 和 `git ls-files`，不会 fetch、pull 或访问远端。报告会列出相对基线的改动文件数量和名称。

覆盖范围是：索引快照中改动文件的静态语法/空白/Go 格式、所有受影响 Go 包的 lint 提示、Go 版本声明、Go 构建镜像、CI 版本断言、锁文件存在与 CI 接线，以及相关清单变化时的离线锁一致性。CI 配置在匹配前会去掉 YAML/Dockerfile 注释，因此被注释掉的断言或缓存配置不会被算作生效。以下内容不在本地预检中执行：

- `go test`、`go build`、全量 `golangci-lint`、race 和集成测试；
- 前端 ESLint、typecheck、Vitest 和依赖安装；
- `govulncheck`、`gosec`、`pnpm audit` 等联网安全扫描；
- Docker 镜像、跨平台 release matrix、发布和真实供应商验证。

因此 `pass` 只证明报告所述增量静态范围，不代表代码可编译或整个 CI 会通过。

## 时间预算和慢项

默认总预算是 `30s`，其中定向 lint 最多 `20s`，单项依赖一致性检查最多 `10s`。后续命令只能使用剩余总预算：

```bash
python3 scripts/model-upgrade/preflight.py --time-budget 30 --lint-timeout 20 --dependency-timeout 10
```

每次检查的结果都带 `duration_ms`。总预算约束受检工具及其剩余时间；Git 发现、索引快照物化和最终只读摘要属于必要的本地准备/收尾，可能使实际墙钟略超软预算。超时会被标为 `INCOMPLETE`，并给出精确的后续命令，而不会把超时解释成通过或失败。若机器较慢，应在确有必要时单独增加预算并记录实际耗时，不要用 `GOMEMLIMIT` 代替 CPU/内存硬限制。

## 离线和只读约束

子进程统一禁用交互凭据并设置离线环境。Go 会清除继承的 `GOPRIVATE`、`GONOPROXY`、`GONOSUMDB`、`GOINSECURE` 等直连提示，并设置 `GOTOOLCHAIN=local`、`GOPROXY=off`、`GOSUMDB=off`、`GOENV=off`、`GOWORK=off`，把 `GOCACHE`、`GOTMPDIR` 和 golangci-lint cache 也放到索引临时树。pnpm 固定 `manage-package-manager-versions=false`、`COREPACK_ENABLE_PROJECT_SPEC=0`、`COREPACK_ENABLE_NETWORK=0`，使用临时 `PNPM_HOME`、store、cache 和空 user/global config，并传入 `--offline --frozen-lockfile --lockfile-only --ignore-scripts --ignore-pnpmfile`，防止 Corepack、pnpm 自安装或执行仓库 pnpmfile。Corepack 缺少缓存版本时会因网络禁用而失败，预检保留该错误并报告 `INCOMPLETE`。所有 lint、格式化、Go 依赖 diff 和 pnpm 锁校验都在索引临时树内运行；脚本从不运行 `gofmt -w`、`eslint --fix`、可写 `go mod tidy` 或安装。Git 的 worktree diff/status 与索引物化使用命令级 clean/smudge/process 覆盖，仓库配置的过滤器不会执行。

如果工具缺失或不能离线完成，保留 `INCOMPLETE` 和原因，不读取旧 `audit.json`、旧扫描报告或历史输出冒充本次结果。典型处理命令如下：

```bash
# 先安装或切换仓库声明的 Go 版本，再检查本机版本
GOTOOLCHAIN=local go version

# 在正确 Go 版本下检查模块和校验文件；-diff 不写文件
cd backend && GOTOOLCHAIN=local GOPROXY=off go mod tidy -diff

# 使用与 backend-ci.yml 相同版本的 golangci-lint
cd backend && golangci-lint run --timeout=60s ./affected/package

# 如前端依赖已按锁文件准备好，只在临时副本检查清单一致性
tmp=$(mktemp -d)
cp frontend/package.json frontend/pnpm-lock.yaml frontend/.npmrc "$tmp"/
mkdir -p "$tmp/home" "$tmp/store"
(cd "$tmp" && PNPM_HOME="$tmp/home" npm_config_userconfig=/dev/null pnpm install \
  --frozen-lockfile --lockfile-only --offline --ignore-scripts --ignore-pnpmfile \
  --config.manage-package-manager-versions=false --store-dir="$tmp/store" --reporter=append-only)
```

预检不会自动执行这些安装或修复动作。工具版本、离线缓存和运行时间由开发机决定，所以必须在结果中保留 `unverified` 边界。

## 测试和离线正反例

测试只使用临时 Git 仓库、合成配置和伪造的命令响应，不需要网络：

```bash
PYTHONDONTWRITEBYTECODE=1 python3 scripts/model-upgrade/test_preflight.py
```

覆盖的语义包括：

- 正常暂存 Python 改动的文本和 JSON 两种输出、退出码 `0`、只读性和索引字节不变；
- CI Go 断言与 `backend/go.mod` 版本不一致时退出码 `1`；
- 暂存坏语法被工作树修复仍退出 `1`，并报告未暂存路径；
- 只删除调用者时仍 lint 受影响包，不依赖 `--new-from-rev` 行过滤；
- 注释掉 CI 版本断言/缓存/frozen 安装时两个声明检查均退出 `1`；
- 暂存非法 UTF-8 JSON 时格式检查退出 `1`；
- `gofmt` 报告未格式化文件时退出码 `1`；
- `golangci-lint` 报告未用代码提示时退出码 `1`；
- linter 缺失或超时时为必查 `INCOMPLETE`、退出码 `2`；
- Go/linter 版本探测在输出匹配 banner 后超时或非零退出仍为必查 `INCOMPLETE`、退出码 `2`；
- Go 构建镜像去掉版本 tag、`--frozen-lockfile=false` 或禁用 frozen 安装步骤时退出码 `1`；
- Go/pnpm 锁文件漂移时退出码 `1`；pnpm 项目配置冲突时退出码 `2` 且保留原始错误；
- Go 直连环境变量被清除、Git clean 过滤器不产生仓库副作用、lint 对 `go.sum` 的写入只落在临时快照，pnpm 不继承外部 `PNPM_HOME`、不启用 Corepack 网络且缓存缺失时为 `INCOMPLETE`。

测试不会把伪造的 lint 结果当作真实编译结果，也不会改变仓库的测试断言。

## 与现有 CI 的分工

脚本直接对照暂存快照中的 `backend/go.mod`、三个 Go 构建 Dockerfile、`backend-ci.yml`、`security-scan.yml` 和 `release.yml` 的有效版本断言。下列检查仍由远端 CI 负责：

- `backend-ci.yml`：单元测试、集成测试、前端安装/typecheck/关键 Vitest、全量 `golangci-lint` 和部署脚本检查；
- `security-scan.yml`：`govulncheck`、pnpm audit 和例外验证；
- `codex-alignment.yml`：Python 合约、`codexprobe` race 和定向 Go 回归；
- `release.yml`：跨平台二进制、镜像矩阵、发布和发布后检查。

如果本地预检的 `toolchain_alignment` 失败，应同时修正 `backend/go.mod`、所有相关 Docker 构建镜像和 CI 断言，而不是只改其中一处。若预检通过，仍须等到候选 SHA 的远端 CI 通过；本地未验证、超时、未暂存或工具缺失的项不能从最终结论中消失。当前只校验 `go` directive；独立的 preferred `toolchain` directive 不在本轮增量范围。`frontend/.npmrc` 单独变化不会触发锁一致性检查，但改 package/lock 时会进入临时副本并影响校验。
