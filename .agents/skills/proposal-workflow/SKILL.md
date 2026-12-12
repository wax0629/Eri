---
name: proposal-workflow
description: 在 Eri 起草或评审 UED-Design、SysArch-Design、Feat-Design 提案，配置 Issue 元数据或判断设计资料是否进入 Git 时使用。
---

# 设计决策与文档边界

重要的产品、架构和模块设计先在 GitHub Issue 中达成决议，再实现。复杂需求先划清产品边界，再拆分架构契约与模块设计。Bug 和非决策性 Task 可直接定义复现或验收条件。

- [Issue 类型与状态](references/metadata.md) 用于选择类型、设置字段、决议标签和排期。
- [提案内容与排版](references/template.md) 用于起草和审核目标、契约、取舍与验收。

优先沿用同一目标的 Issue，独立的新设计决策通过 Proposal Issue 追踪。新建和对外更新遵循授权。设计草稿、评审和临时计划留在 Issues，Git 维护 README、正式接口与使用文档、工程规范和技能。进入实现后按 [PR 规则](../pr-worktree-workflow/SKILL.md) 交付。
