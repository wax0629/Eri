---
name: pr-worktree-workflow
description: >-
  Eri repository delivery SOP for splitting execution sub-issues, developing in isolated
  per-PR Git worktrees (.worktrees/pr<N>-<slug>), enforcing Refs vs Closes on evergreen
  baseline proposals, running local Taskfile gates, and cleaning up after merge.
  Use whenever starting implementation work, creating a branch/worktree, opening a PR,
  or cleaning up after a PR is merged.
---

# PR 与独立 Git Worktree 交付 SOP

本 Skill 定义 Eri 仓库从「拆执行子 Issue」到「PR 合入与工作树清理」的端到端代码交付流程，与 `proposal-workflow`（前置决策）配合构成完整研发闭环。

---

## 1. 核心原则

1. **主目录永远干净在 `main`**：所有代码修改必须在 `.worktrees/` 下的独立工作树完成，支持多 PR / 多 Agent 并行开发互不干扰。
2. **常开基线只 `Refs`，子 Issue 才 `Closes`**：顶层标准基线 Proposal（`#5` 系统架构、`#6` 工程规范、`#7` 交互视觉）保持常开（`OPEN`）作为活体 SSOT；实现 PR 严禁对其写 `Closes`，只关闭对应的具体执行子 Issue。
3. **先拿到真实 PR 编号再定名 `pr<N>-<slug>`**：绝不猜测未分配的 PR 编号。
4. **门禁前置、CI 全绿合入**：本地 `task check` 与远端 PR CI 均通过才可请求人工终审与合入；未经用户确认不擅自合并 PR。

---

## 2. 标准五步执行流程

### Step 1：拆分或确认执行子 Issue
动代码前，确认本次改动已有对应的执行子 Issue（`Task` / `Bug` / 模块级 `Feat-Design`）；若尚未创建，先在对应父基线（`#5` / `#6` / `#7`）下建子 Issue：

* **单 PR 粒度硬校准（对标实测 ~600–1,200 行舒适区）**：
  * 在本仓测试与边界标准下，实际 PR 总行数通常达到粗略估算的 **`2x–2.5x`**（单组 `foo.go + foo_test.go` 普遍落盘 `400–900` 行）。
  * 每个执行子 Issue 必须收敛到 **1 个核心机制、1–2 个生产 `.go` 文件**（预估生产代码控制在 **`~150–300` 行**，使最终含测总 Diff 稳在 **`~600–1,200` 行**、变更文件 `2–4` 个以内）；一旦草案出现 **3 个及以上新增生产 `.go` 文件**（如同时包含装配骨架 + 门面业务 + 独立组件），必须继续拆分。
  * **纯扩展接口随首个真实消费方落地**：尚未被本 PR 调用的 `Hook` 接口不要提前单独塞进底座骨架 PR（既避免撑大骨架体积，也杜绝为纯数据结构/空接口单独堆砌测试）。
* **并行波次防冲突设计**：同一波并行开发的多个子 Issue 必须在正文中明确**互不重叠的文件白名单**（禁止同波并行修改共享装配文件或 `internal/testkit/*`；~30 行的薄装配委托留到下游集成子任务统一接通）。

```sh
# 1. 创建子 Issue 并挂入 Milestone
gh issue create --repo wax0629/Eri \
  --title "<type>: <简明任务主题>" \
  --milestone V1 \
  --body "> 父基线：#<基线号>。\n\n## 目标\n...\n\n## 验收标准\n- [ ] ..."

# 2. 设置原生 Issue Type（Task / Bug / Feat-Design）并关联为父基线的 Sub-Issue
gh api -X PATCH /repos/wax0629/Eri/issues/<SUB_NUM> -f type=Task --silent
SUB_ID=$(gh api /repos/wax0629/Eri/issues/<SUB_NUM> --jq '.id')
gh api -X POST /repos/wax0629/Eri/issues/<PARENT_NUM>/sub_issues -F sub_issue_id="$SUB_ID" --silent
```

### Step 2：创建独立工作树（开发期暂名 `wip-<slug>`）
在主仓库根目录确认 `main` 干净且已同步到最新 `origin/main`，再拉出隔离工作树：

```sh
git checkout main
git pull --ff-only origin main
git worktree add -b <type>/<slug> .worktrees/wip-<slug> main
```

* 分支前缀建议：`feat/`、`fix/`、`chore/`、`refactor/`、`docs/`。
* **多工作树隔离红线**：严禁查看、修改或清理其他并行进行中的 `.worktrees/*` 目录。
* **多会话并行派发守则**：批量开启多个新会话并行领任务前，先在当前主目录统一执行一次 `git pull --ff-only origin main`，并告知各子会话直接基于当前 `main` 执行 `git worktree add`（避免多会话同时在主目录并发 `git pull` 争抢 `.git` 锁）；**严禁要求子会话在推送前自起本地 subagent 做代码审查**（代码审查统一交给仓内已配置的 PR Review Bot）。

### Step 3：开发与提交前本地门禁
所有编码、测试与 Git 提交均在 `.worktrees/wip-<slug>` 目录内完成：

```sh
cd .worktrees/wip-<slug>

# 提交前必跑全量门禁（等价 PR CI）
task check
git diff --check

# 若涉及端到端或 HTTP/SSE 链路改动，额外执行离线 E2E
task test:e2e
```

* 提交遵循 Conventional Commits（如 `feat(core): ...`、`fix(store): ...`、`chore(eng): ...`），重点写清“为什么”。
* 清理临时产物（`bin/`、`coverage.out` 已在 `.gitignore` 中，确认 `git status` 无意外跟踪文件）。
* 本地 `task check` 与 `git diff --check` 通过后**直接进入 Step 4 推送开 PR**，不要在本地额外拉起 subagent 做预审（仓库已配置 CodeRabbit 自动初筛与按需 PR-Agent 审查）。

### Step 4：推送、开 PR 并对齐目录名 `pr<N>-<slug>`
1. 推送分支并创建 PR（**严格区分 `Refs` 与 `Closes`**）：
   ```sh
   git push -u origin <type>/<slug>

   gh pr create --repo wax0629/Eri \
     --base main \
     --head <type>/<slug> \
     --milestone V1 \
     --title "<type>(<scope>): <简明标题>" \
     --body "$(cat <<'EOF'
   Refs #<基线号>
   Closes #<子Issue号>

   ## 概要
   ...

   ## 变更清单
   * ...

   ## 本地验证
   * `task check`: PASS
   EOF
   )"
   ```
2. 拿到 GitHub 返回的真实 PR 编号 `#N` 后，在主仓库根目录将工作树重命名为规范目录名：
   ```sh
   git worktree move .worktrees/wip-<slug> .worktrees/pr<N>-<slug>
   ```
3. 观察远端 **GitHub Actions `CI` 工作流**状态，确认必跑门禁 Job（`Lint & Dep Check`、`Unit & Component Tests (-race)`、`Zero-CGO Build`）全绿（**不要使用 `gh pr checks --watch` 阻塞死等 `CodeRabbit` 等外部 Review Bot**）：
   ```sh
   RUN_ID=$(gh run list --repo wax0629/Eri --workflow CI --branch <type>/<slug> --limit 1 --json databaseId --jq '.[0].databaseId')
   gh run watch "$RUN_ID" --repo wax0629/Eri --exit-status
   ```
4. 若需根据 Review 意见返工，继续在 `.worktrees/pr<N>-<slug>` 内修改、重跑 `task check` 并推送即可。

### Step 5：PR 合入后的标准收尾
确认 PR 已合入 `main` 后，在主仓库根目录执行清理与回归确认：

```sh
git checkout main
git pull --ff-only origin main
git worktree remove .worktrees/pr<N>-<slug>
git branch -d <type>/<slug>

# 确认主仓与工作树列表洁净，并核对 main 触发的 CI（含 Offline E2E）通过
git worktree list
git status -sb
gh run list --repo wax0629/Eri --branch main --limit 2
```

---

## 3. 常见反例（Anti-Examples）

| 场景 | 正确做法 | 严禁错法 |
| :--- | :--- | :--- |
| PR 实现了 `#5` / `#6` / `#7` 的一部分 | PR 描述写 `Refs #5` + `Closes #<子Issue>` | 写 `Closes #5` / `Closes #6` 把常开基线自动关掉 |
| 刚开始写一个新需求 | 在主仓拉 `.worktrees/wip-<slug>`，开 PR 后 move 为 `pr<N>-<slug>` | 直接在主目录切分支改代码，或提前瞎猜编号命名 `pr10-xxx` |
| 仓库里同时存在多个 `.worktrees/` | 只在自己本次任务的工作树内操作 | 顺手 `rm -rf .worktrees/` 或改动别人正在开发的 worktree |
| PR CI 出现偶发红灯（Flaky） | 在 `.worktrees/pr<N>-<slug>` 用 `-race -count=20` 复现根治 | 狂点 Re-run 碰运气绿了就合并 |
| 本地跑完小改动急着推 PR | 先跑完 `task check`（含 `checkdeps` 与分层覆盖率）再 push | 跳过本地检查，把 CI 当编译器反复试错 |
| 开 PR 后盯守远端门禁或派发新会话 | 只 watch GitHub Actions `CI` workflow；`task check` 过完直接推 PR 交由仓内 Review Bot | 用 `gh pr checks --watch` 阻塞干等 `CodeRabbit`，或让新会话自起 subagent 重复 Review |
