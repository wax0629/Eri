# AGENTS.md — Eri 仓库级研发规则索引

**Eri** 是零 CGO 单二进制 Go Agent 微内核（SDK + Runtime）与可扩展本地 Web 工作台。后端使用 Go（版本与依赖以 [go.mod](go.mod) 为准），正式前端工作台位于 [web/](web/)（`eri-ui-prototype/` 仅作早期参考原型留存，不纳入 Go/CI 门禁），命令入口以 [Taskfile.yml](Taskfile.yml) 为准。

---

## 1. SSOT 基线与文档边界（动代码前先查）

三份顶层 Proposal **常开（`OPEN`）作为活体标准基线**，涉及对应领域变更前用 `gh issue view <N>` 核对最新契约，严禁凭记忆猜接口：

| 入口 | 类型 | 权威内容 |
| :--- | :--- | :--- |
| **Issue #5** | `SysArch-Design`（常开） | 系统架构、M1–M6 契约、Core/Module/Pack/View 四层边界、10 条业务不变量 |
| **Issue #6** | `Feat-Design`（常开） | 目标目录形态、5 层依赖白名单、双轨 `go:embed`、测试/覆盖率/CI 与 Worktree 规范 |
| **Issue #7** | `UED-Design`（常开） | 可扩展工作台交互体验与视觉设计规范 |
| `docs/api/` | 对外接口契约（Slice 1 起） | 随代码版本同步的 HTTP/SSE 路径、字段、错误码与分页契约 |
| 子目录 `AGENTS.md` | 局部模块规则 | 改动对应路径时叠加读取（如后续 `web/AGENTS.md`；[eri-ui-prototype/AGENTS.md](eri-ui-prototype/AGENTS.md) 仅适用于旧原型） |

> 冲突处理：用户当前明确指令优先于仓库静态约定；若发现文档与源码或规则冲突，显式指出后再按约定推进。

---

## 2. 按需 Skill 路由（具体流程放 Skill，不塞进本文件）

| 触发场景 | 必须先读取的 Skill |
| :--- | :--- |
| 撰写/评审 `UED-Design` / `SysArch-Design` / `Feat-Design` Proposal、配置 Issue 元数据、界定 Git 文档边界 | [.agents/skills/proposal-workflow/SKILL.md](.agents/skills/proposal-workflow/SKILL.md) |
| 拆分子 Issue、创建/重命名/清理 PR 独立 Worktree、提交 PR、核对 `Refs`/`Closes` 与合后收尾 | [.agents/skills/pr-worktree-workflow/SKILL.md](.agents/skills/pr-worktree-workflow/SKILL.md) |
| 编写/重构单测、真 SQLite 组件测、契约测试或离线 E2E，设计 `internal/testkit` 夹具与控制测试信噪比 | [.agents/skills/testing-workflow/SKILL.md](.agents/skills/testing-workflow/SKILL.md) |

---

## 3. 全局硬红线（任何任务绝不可破）

1. **文档与 Issue 红线**：
   * 严禁将 Proposal 草稿、评审记录或临时计划 Markdown 提交进 Git（仅留在 GitHub Issues）。
   * 常开基线（`#5` / `#6` / `#7`）**永不关闭**：PR 对基线一律只写 `Refs #<N>`，仅对拆分出的具体执行子 Issue 写 `Closes #<sub-issue>`。
2. **分支与 Worktree 红线**：
   * 主仓库目录**始终停留在干净的 `main` 分支**，严禁直接在 `main` 编码或直接推送到 `main`。
   * 每个 PR 独占 `.worktrees/pr<N>-<slug>` 独立工作树；严禁改动其他并行 PR 的 `.worktrees/*` 目录。
3. **Go 架构与零 CGO 红线（由 `scripts/checkdeps` 与 CI 强制卡死）**：
   * 交付构建强制 `CGO_ENABLED=0`（严禁引入 `"C"` 或 `mattn/go-sqlite3`，存储使用纯 Go `modernc.org/sqlite`）；竞态测试显式用 `CGO_ENABLED=1 go test -race`。
   * 严守 5 层单向依赖：`pkg/core/model` → `pkg/core/{tool,store}` → `pkg/core` → 7 个平级 `pkg/ext/*` → `internal/{cli,server,webui,builtin}` → `cmd/eri`。
   * 仓库对外公开 Go 包只允许在 `pkg/...` 下；`pkg/core` 禁引 `pkg/ext/*`（用 `core.Option` 依赖倒置）；`pkg/ext/*` 纯 Headless、彼此零交叉依赖、禁引 `internal/*`；生产代码禁引 `internal/testkit`；`cmd/eri/main.go` 仅做入口装配。
   * 前后端双轨：`web/` 构建输出至 `internal/webui/dist/`（gitignored），默认 `!embedweb` 零 Node 依赖，单二进制发布加 `-tags embedweb`。
4. **测试与运行目录隔离红线**：
   * 提交 PR 前必须在当前 worktree 内跑通 **`task check`**（与 PR CI 等价）。
   * 严禁 `sqlmock`（SQLite 必须用 `t.TempDir()` 起真库测）；并发测试必用真 goroutine + `-race`；默认测试与 CI 严禁调外网付费 LLM API（用 `ReplayProvider` / `httptest`）。
   * 分层覆盖率：`pkg/core/...` ≥ 80%，`pkg/ext` & `internal/{cli,server,builtin}` ≥ 70%；复杂结构用轻量 Builder 构造高信噪比表驱动用例，严禁刷无意义 getter/本地假 mock 单测或整块复制大字面量，严禁放过 flaky test。
   * 三套运行目录隔离：日常 `~/.eri/`、本地开发 `./.runtime/dev/`（`task dev:api`）、测试 `t.TempDir()`；**严禁开发调试或测试读写 `~/.eri/`**。
5. **业务核心不变量红线**：
   * 改动内核、主循环、存储、工具、MCP、计费或 Pack 逻辑前，必须逐条核对 `#5 §3.2` 的 10 条不变量（截断零执行、未知 `side_effect` 不重跑、专用 Worktree 不回退、同步历史不触发执行、Layer 1 纯净与历史不可变、未知费用存 `null`、边界 `Steer` 恰一次、并发写不静默覆盖、Pack 零跨包依赖与 `auth.json 0600` 脱敏）。

---

## 4. 高频命令

```sh
task            # 列出全部可用命令（同 task --list）
task check      # 提交前一键总门禁（等价 PR CI：lint + test + 覆盖率 + 双轨零 CGO 构建）
task fmt        # 自动格式化 Go 源码（gofmt -w）
task lint       # 全量静态检查（lint:go + lint:web）
task test       # 单测 + 真 SQLite 组件测（-race -shuffle=on）
task test:e2e   # 离线 $0 Replay 端到端测试（-tags e2e）
task cov        # 运行测试并校验分层覆盖率（task cov:html 可看浏览器红绿行）
task dev        # 全栈联调（Go API + Vite HMR，可用 API_ADDR 改端口）
task dev:api    # 仅启动纯 Go 后端（隔离目录 ./.runtime/dev）
task build      # 构建带内置前端的单二进制（task build:api 仅编纯后端）
```
