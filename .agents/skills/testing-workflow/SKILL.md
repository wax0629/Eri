---
name: testing-workflow
description: 在 Eri 新增、重构或评审 Go 单测、SQLite 组件测试、共享契约套件、离线 E2E 和 internal/testkit 夹具时使用。
---

# 测试设计与验收

根据要防止的行为回归选择最小有效测试。涉及 #5 §3.2 的实现为受影响的不变量提供具名回归。不要为覆盖率测试无逻辑的访问器，或用自制假实现验证尚无消费方的接口。

- [测试层次与隔离](references/components.md) 用于选择单测、真库、并发、HTTP/SSE、共享契约或离线 E2E。
- [夹具与断言](references/examples.md) 用于表驱动用例、Builder、透传和不变性检查。

开发时优先运行受影响包。`task test` 覆盖单测与组件测试，`task cov` 检查分层覆盖率。按[仓库门禁](../../../AGENTS.md#验证与交付)完成交付验证，记录实际命令与未验证场景。偶发失败需要复现和修复。
