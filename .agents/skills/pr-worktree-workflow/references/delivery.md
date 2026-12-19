# PR 交付与收尾

## 本地与远端

- 本地提交使用 Conventional Commits，例如 `docs(eng): 简化技能入口`。说明动机，检查暂存内容，排除构建产物、覆盖率文件与临时计划。
- **文档防漂移分工**：改动 `internal/server/` 路由/错误码、CLI 参数或 `pkg/tools/` 契约时，必须在**同 PR** 同步更新 `docs/api/*.md`、帮助文本或 `doc.go`（`task check` 中的 `scripts/checkdocs` 会强制校验）。**禁止**在并行开发 PR 中手工修改父 Issue 进度表或顺手改 `README.md`；父 Issue 进度由合入后的 `.github/workflows/tracking-sync.yml` 自动同步，`README.md` 留待 Slice/Preview 验收关单时统一更新。
- 提交 PR 前执行仓库 [验收门禁](../../../../AGENTS.md#验证与交付)。修订后重新验证当前提交。无需额外启动本地审查代理，Agent 也不主动在 PR 评论区触发 `/review`（或在派发任务时要求子会话触发）；PR 打开后由 CodeRabbit 自动初筛，深度代码审查（使用 `task pack` / `carbon-pack` 网页评审或手动触发 PR-Agent `/review`）由用户自主决定。
- 获准推送并创建 PR 时，核对源分支、目标 `main` 和 Milestone。正文写清目标、范围、验收结果及待验证项。发布后复核远端正文及关联。

| 关联对象 | 写法 |
| --- | --- |
| #5、#6、#7 常开基线 | 只用 `Refs #编号` |
| 部分交付或仍有未完成项 | `Refs #编号` |
| 完整解决的具体执行子 Issue | `Closes #编号` |

## 合入与清理

对照最新 head SHA 核对 GitHub Actions 的 CI，确认依赖检查、竞态测试和零 CGO 构建通过。单独记录审查机器人结果，不让等待机器人阻塞 CI 核对。偶发失败需复现并修复，不能用重跑成功代替排查。通过本地与远端门禁后由人工终审，按明确授权合并。

确认已合入 `main` 后核对默认分支 CI 和离线 E2E。获准清理时，检查本工作树的未提交、未跟踪和需留存的忽略文件，确认提交已合入。只移除本任务工作树与已合入的本地分支，保留未保存工作。复核主仓状态、工作树列表和关联 Issue。
