# 任务拆分与工作树隔离

## 划分任务

- **开工前契约核对门禁（`#205 §1.4`）**：启动新 Slice 或重大功能前，先与主理人核对关键阈值、数据结构与 API 边界，将定稿直接覆盖写入该 Slice 独立父 Issue（作为细粒度唯一单源，不留旧稿与补丁段并存；`#5`/`#6`/`#7` 只维护高层原则与不变量），再冻结 `target:<slice>` 黑盒考卷并拆分编码任务。
- 每个执行子 Issue 尽量瞄准单一内聚功能点，以独立验收、可评审和可回退为拆分依据；允许跨多个文件，但不要仅为省 PR 或按同目录归类而把多个独立工具、机制或页面模块打包进同一 Issue。并行写入冲突也应拆分，文件数和 Diff 大小仅作参考。
- 扩展接口和首个真实消费方一起落地。并行子任务在 Issue 中明确互不重叠的文件范围，共享装配与 `internal/testkit/` 由指定任务统一修改。
- 获准新建执行子 Issue 时，写明父基线、目标、边界与可检查的验收条件。按实际类型设置 `Task`、`Bug` 或 `Feat-Design`，建立 GitHub 原生 Sub-Issue 关联并核对当前 Milestone。新建父 Slice Tracking Issue 时，在正文放置 `<!-- eri:auto-progress:start --><!-- eri:auto-progress:end -->` 锚点由 `tracking-sync` 自动维护进度，不再手写静态状态列。
- 拆分新 Wave 或执行收口前，先运行 `task status`（或 `task status -- --json`）核对活跃 Slice、`ready-for-acceptance` 待验收项、本地工作树卫生与模块实装状态。

## 工作树生命周期

主仓保持干净的 `main`，以最新 `origin/main` 为开发基线。多个任务同时启动时统一同步一次，避免争用主仓锁。分支建议使用 `feat/`、`fix/`、`chore/`、`refactor/` 或 `docs/` 前缀。

| 状态 | 目录约定 |
| --- | --- |
| GitHub 尚未分配编号 | `.worktrees/wip-<slug>` |
| 已取得真实 PR 编号 | 用 `git worktree move` 调整为 `.worktrees/pr<N>-<slug>` |
| Review 返工 | 在原工作树和原分支更新同一个 PR |

编码、测试和提交都在当前任务的工作树中进行。不要猜测 PR 编号，也不要进入、修改或清理其他并行任务的工作树。
