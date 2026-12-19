## 目标与改动范围
- 目标：
- 改动边界：

## 关联 Issue
<!-- 常开基线 #5/#6/#7 或部分交付用 Refs #编号；完整解决具体执行子 Issue 用 Closes #编号 -->
- Refs #
- Closes #

## 同域文档与防漂移自检
- [ ] **HTTP/SSE 接口或错误码**：若修改 `internal/server/`，已同 PR 同步 `docs/api/*.md` 并通过 `scripts/checkdocs`
- [ ] **CLI / 配置 / 工具说明**：若修改命令、标志或 `pkg/tools/` 契约，已同 PR 同步帮助文本或 `doc.go`
- [ ] **并行写隔离**：未在本 PR 中修改 `README.md`（留待 Slice 收口统一更新），且未手工编辑父 Issue 进度表

## 验收证据与未验证项
- 本地门禁：`task check`（含 `lint` / `test` / `cov` / 双轨零 CGO 构建）
- 未验证项 / 说明：
