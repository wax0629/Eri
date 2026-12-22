# Eri 研发协作

Eri 是零 CGO 的单二进制 Go Agent 微内核（SDK 与 Runtime），提供可扩展的本地 Web 工作台。依赖以 [go.mod](go.mod) 和 [web/package.json](web/package.json) 为准，命令见 [Taskfile.yml](Taskfile.yml)。

用户当前指令优先于仓库约定和 Skill。沿用已授权的范围，完成实现与验证。文档、规则和源码存在冲突时，说明差异及处理依据。改动具体路径时叠加该路径的局部 `AGENTS.md`。

## 按改动范围核对契约

变更对应领域前，用 `gh issue view <编号>` 核对下表中相关的常开基线。同一任务内可复用已确认且未变化的内容。只读定位不需要预读全部设计。

| 改动 | 依据 |
| --- | --- |
| 内核、模块接口、分层或业务不变量 | [#5 系统架构](https://github.com/wax0629/Eri/issues/5)，含 M1–M6 与 Core、Module、Pack、View 边界 |
| 目录、依赖、构建、测试、CI 或工作树规范 | [#6 工程规范](https://github.com/wax0629/Eri/issues/6) |
| 工作台交互与视觉设计 | [#7 体验规范](https://github.com/wax0629/Eri/issues/7) |
| 黑盒验收、Agent Eval、PR 体积与注释/汇报规范 | [#205 Eval 与工程交付防线基线](https://github.com/wax0629/Eri/issues/205) |
| 各 Slice / 大功能的细粒度执行契约 | 对应 Slice 父 Issue（如 `#167`、`#168`、`#192`）；开工前须按 `#205 §1.4` 核对定稿并以最新单源覆盖维护 |
| HTTP 或 SSE 对外契约 | [docs/api/](docs/api/)，随实现同步路径、字段、错误码与分页 |

改动内核、主循环、存储、工具、MCP、计费或 Pack 前，逐条核对 #5 §3.2 的十项不变量。对受影响的行为补具名回归测试。凭证另按 `auth.json` 权限 `0600` 和脱敏要求处理。

## 按任务使用项目技能

| 任务 | 入口 |
| --- | --- |
| 编写或评审设计提案，配置 Issue 元数据，确定文档归属 | [proposal-workflow](.agents/skills/proposal-workflow/SKILL.md) |
| 拆分执行任务，管理工作树，提交 PR，核对关联或合后收尾 | [pr-worktree-workflow](.agents/skills/pr-worktree-workflow/SKILL.md) |
| 新增、重构或评审单测、组件测试、契约、离线 E2E 或测试夹具 | [testing-workflow](.agents/skills/testing-workflow/SKILL.md) |
| 设计、重构或验收 `web/` 前端页面、令牌、微交互与真机视觉回归 | [web-frontend-workflow](.agents/skills/web-frontend-workflow/SKILL.md) |

## 工程边界

- 设计提案、评审记录和临时计划留在 GitHub Issues。#5、#6、#7、#205 保持常开，只用 `Refs` 引用。仅完整解决具体执行子 Issue 时用 `Closes`。
- 文档防漂移按写入边界分工：`docs/api/`、包内 `doc.go` 与 CLI 说明由对应任务在同 PR 同步（受 `scripts/checkdocs` 门禁校验）；父 Issue 进度表由合入后的 `tracking-sync` 单一写入者自动刷新，不在开发 PR 中手改；`README.md` 仅在 Slice/Preview 关单收口时统一更新。
- 主仓库保持在干净的 `main`，不在主分支开发或直接推送。每个 PR 独占 `.worktrees/pr<N>-<slug>`，不改动其他并行工作树。
- 公开 Go 包只放在 `pkg/`。依赖从上层指向下层，基础到入口依次为 `pkg/core/model` → `pkg/core/store` → `pkg/core`（含工具契约）→ 平级 `pkg/tools` 与八个 `pkg/modules/*` → `internal/{cli,server,webui,builtin}` → `cmd/eri`。具体白名单见 [checkdeps](scripts/checkdeps/)。
- `pkg/core` 通过 `core.WithTools` 与 `core.Option` 接入工具与模块，不导入 `pkg/tools` 或 `pkg/modules/*`。`pkg/tools` 与各 `pkg/modules/*` 保持 Headless，不互相导入、不跨模块导入且不依赖 `internal/*`。生产代码不引入 `internal/testkit`。`cmd/eri/main.go` 只做入口装配。
- 交付构建用 `CGO_ENABLED=0`，不引入 `"C"` 或 `mattn/go-sqlite3`。默认 `!embedweb` 无需 Node，`web/` 构建到忽略提交的 `internal/webui/dist/`，单二进制发布使用 `-tags embedweb`。
- `./.runtime/dev/` 用于本地开发，`t.TempDir()` 用于测试。开发和测试都不读写 `~/.eri/`。默认测试与 CI 使用 `ReplayProvider` 或 `httptest`，不调用外网付费模型。
- `evals/` 是独立黑盒裁判层：`scripts/checkdeps` 强制 `evals/...`（含生产与测试及传递依赖闭包）严禁导入 `pkg/*`、`internal/*`、`cmd/*`、`scripts/*`（仅允许标准库、纯 Go 三方依赖与 `evals/...` 自身，且受零 CGO 约束）；CI 双硬锁严禁单 PR 同时改 `evals/**` 与任何非 `evals/**` 文件，普通 PR 强制用合并基线 `main` 的密封原卷考 PR 二进制，`evals/acceptance` 优先复用 `ERI_EVAL_BIN` 预编译二进制并按 `ERI_EVAL_TARGET` 过滤切片目标题。
- PR 体积与默认禁注释红线：常规功能 PR 目标 500–1,200 行（硬上限 ≤ 2,000 行），规则/文档/日常纯 `evals/` PR 目标 50–500 行（硬上限 ≤ 800 行；宿主联调/E2E/Eval 基座等单一内聚大改动按 `delivery.md` 例外执行，不为了凑行数强拆），开 PR 前须自检 `git diff --stat origin/main`。函数与测试默认不写复述行为或步骤编号的废话注释（测试以表驱动与清晰 `t.Run` 命名表达意图），仅保留 `pkg/` 一句话导出 godoc、非显而易见 Why/暗坑/不变量注释及工具指令注释；PR 正文与对话收工汇报均遵守 [delivery.md](.agents/skills/pr-worktree-workflow/references/delivery.md) 的「三不报」（PR 正文用正式四段结构，对话交接用自然口吻简明汇报）。

## 验证与交付

开发时按影响范围运行检查。SQLite 用真实 `modernc.org/sqlite` 临时库，不用 `sqlmock`。并发测试用真实 goroutine 和 `CGO_ENABLED=1 go test -race`。涉及主循环或 HTTP/SSE 端到端链路时加跑 `task test:e2e`。

提交 PR 前在本工作树通过 `task check` 和 `git diff --check`。覆盖率下限为 `pkg/core/...` 80%，`pkg/tools/...`、`pkg/modules/...` 与 `internal/{cli,server,builtin}` 70%。报告实际结果和未验证项，偶发失败需查明原因。

用 `task` 查看命令。`task status` 一键聚合远端 Slice 进度、本地工作树与模块代码实装率（支持 `-- --json` / `--offline`）；`task dev:api` 启动隔离后端，`task dev` 用于全栈联调，`task build:api` 与 `task build` 分别验证两条构建路径，`task eval:acceptance` 与 `task eval:agent` 分别运行离线黑盒验收与按需真模型 Eval。
