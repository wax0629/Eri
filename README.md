# Eri

> **架构基线**：[Issue #5 — Proposal: Eri 可裁剪 Go Agent 微内核与标准工作台架构基线](https://github.com/wax0629/Eri/issues/5)

**Eri** 是一个从零使用 **Go（零 CGO 单二进制）** 构建的**可裁剪、可嵌入通用 Agent 微内核（SDK + Runtime）**，同时提供一套开箱即用的**本地 Web 工作台与 CLI（`cmd/eri`）**。

开发者既可以直接运行 `eri` 作为日常研发与通用任务助理，也可以将 `pkg/core` 与 `pkg/ext/*` 作为 Go 库按需裁剪组装（或基于后续声明式 `Eri Pack` 扩展机制），构建独立的垂类 Agent 应用（如交易复盘画布工作台），无需重复编写多模型适配、执行循环、记忆管理、定时调度与流式推流底座。

---

## 核心能力

1. **微内核与按需扩展（`pkg/core` + `pkg/ext/*`）**
   * **常驻微内核（`pkg/core`）**：内置三大线协议模型适配（OpenAI-Compatible / Anthropic Messages / Google Gemini）、跨厂商消息清洗、5 桶互斥计费、`$0` 离线录制回放、SQLite WAL 状态存储、单主循环与生命周期钩子、统一 `Tool` 接口及本地 HTTP + 单连接 SSE 事件总线。
   * **按需扩展（`pkg/ext/*`）**：通过 Go Functional Options 按需挂载上下文两级压缩（`ext/context`）、`SKILL.md` 与白盒 Markdown 记忆（`ext/knowledge`）、自研 Go MCP Host（`ext/mcp`）、逐 Action 崩溃恢复与熔断（`ext/reliability`）、文件/命令工具与 Worktree 隔离（`ext/coding`）、定时触发与外部 IM 通道（`ext/automation`）及 Span 追踪与外部基准关联（`ext/telemetry`）。
2. **本地服务化与四栏运行工作台（`cmd/eri`）**
   * 单二进制内嵌 SQLite WAL 与本地 Web 工作台（后续排期可选独立桌面端外壳封装）；
   * 左侧按跨设备 `Project` 与独立会话组织（与本机工作目录绑定物理分离），中间为主对话流（支持切模型、`Steer` 与历史分叉），右侧提供 **`Files` / `Inbox` / `Trace` / `Context`** 四栏运行视图，直接核对文件变更、事件队列、步级耗时费用与实际请求上下文。
3. **跨设备按需续聊（`eri-sync`）**
   * 支持在多设备间按需同步项目、会话、记忆与客户端端到端加密凭据（`auth.json`）；执行中的任务留在发起设备，换机无需手动交接。
4. **单套主流程与外部 Benchmark 验证**
   * 日常运行与评测共用同一套实现，优先接入现成外部基准与评分器，按 `run_id` 关联运行 Trace 评估任务表现、Token、费用与首字延迟（TTFT）。

---

## 协作与演进规范

本仓库遵循 **Proposal 文化与异步决策工程规范**（详见仓库内 Skill：[`.agents/skills/proposal-workflow/SKILL.md`](.agents/skills/proposal-workflow/SKILL.md)）：

* **演进留痕，不入代码库**：架构与功能决策统一通过 GitHub Issues 管理（早期设计草稿归档于 Git 历史提交 `43542e7`），代码库仅维护面向用户的源头文档与协作 Skill。
* **先决议，后编码**：重要体验、架构与功能变更须先创建标题为 `Proposal: <主题>` 的 Issue，设置对应原生 Issue Type（`UED-Design` / `SysArch-Design` / `Feat-Design`）与 `Proposal` 字段状态；评审通过并打上 **`Resolution`** 标签后，按 `Milestone` 拆分为小 PR 绑定对应 Issue 合入。
