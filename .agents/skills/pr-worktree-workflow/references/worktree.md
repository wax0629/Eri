# 任务拆分与工作树隔离

## 划分任务

- 以独立验收、可评审和可回退为拆分依据。多个独立机制或并行写入冲突值得拆分。文件数和 Diff 大小仅作参考。
- 扩展接口和首个真实消费方一起落地。并行子任务在 Issue 中明确互不重叠的文件范围，共享装配与 `internal/testkit/` 由指定任务统一修改。
- 获准新建执行子 Issue 时，写明父基线、目标、边界与可检查的验收条件。按实际类型设置 `Task`、`Bug` 或 `Feat-Design`，建立 GitHub 原生 Sub-Issue 关联并核对当前 Milestone。

## 工作树生命周期

主仓保持干净的 `main`，以最新 `origin/main` 为开发基线。多个任务同时启动时统一同步一次，避免争用主仓锁。分支建议使用 `feat/`、`fix/`、`chore/`、`refactor/` 或 `docs/` 前缀。

| 状态 | 目录约定 |
| --- | --- |
| GitHub 尚未分配编号 | `.worktrees/wip-<slug>` |
| 已取得真实 PR 编号 | 用 `git worktree move` 调整为 `.worktrees/pr<N>-<slug>` |
| Review 返工 | 在原工作树和原分支更新同一个 PR |

编码、测试和提交都在当前任务的工作树中进行。不要猜测 PR 编号，也不要进入、修改或清理其他并行任务的工作树。
