---
name: proposal-workflow
description: >-
  AI-era Proposal Culture and asynchronous engineering decision workflow.
  Use when drafting or reviewing a UED-Design / SysArch-Design / Feat-Design Proposal,
  setting up GitHub Issue Types/Fields/Labels/Milestones, organizing PR-to-Issue traceability,
  or enforcing documentation hygiene (keeping decisions in GitHub Issues rather than Git).
---

# Proposal 文化与异步决策工程方法论

本 Skill 沉淀了一套与具体业务、语言和组织无关的 **AI 时代异步研发决策与交付规范**，适用于编写/评审 Proposal、配置 GitHub 协作流以及约束 PR 与文档边界。

---

## 1. 核心理念与五项基本原则

> **核心逻辑**：在 AI 编码能力大幅提升的背景下，研发效能的瓶颈不再是手写代码速度，而是**高质量决策的供给能力（Accepted Proposal / Resolution）**与**自动化质量门禁的吞吐能力**。人先把“要什么、分哪几期、长期不做什么、怎么验收”定义清楚，AI 才能高信噪比执行。

### 五项基本原则
1. **先决策，后编码**：所有重要产品、架构与模块功能改动，必须先通过 GitHub Issue 形成 Proposal 并达成决议，再合入代码。
2. **PR 强制绑定 Issue**：产品代码仓内每个 PR 均须关联明确的 Issue（Proposal / `Bug` / `Task`），拒绝无上下文的孤立 PR。
3. **决策与排期解耦**：Proposal 通过（`Accepted` + `Resolution`）不等于立即上线；具体合入与发布节奏统一由 `Milestone` 调度。
4. **演进留痕，不入代码库**：Proposal、评审记录与架构决策快照保留在 GitHub Issues 中，与 PR 双向索引形成完整演化链，**不以 Markdown 提交进 Git 代码库**。
5. **质量前置，人工兜底**：AI 负责辅助打磨规格、生成实现与初筛审查；高单测覆盖、完备 CI 与人工终审不可缺失。

---

## 2. 适用边界与 Issue 分类

### 2.1 五类标准 Issue Type

| Issue Type | 是否需 Proposal | 职责与核心关注点 | 编写要点 |
| :--- | :--- | :--- | :--- |
| **`UED-Design`** | **必须** | 产品长什么样、用户怎么用（形态取舍、交互流程、核心用例） | **与技术实现解耦**，聚焦用户视角、状态流转与业务边界 |
| **`SysArch-Design`** | **必须** | 系统怎么搭（跨模块架构、核心协议契约、目录/边界、演进原则） | 严控全局契约与不变量；宏观架构可拆分为子专题架构提案 |
| **`Feat-Design`** | **必须** | 局部模块/功能怎么做（常规功能设计与详细方案） | 聚焦关键流程、数据结构变更、错误处理与单测验收 |
| **`Bug`** | 否（豁免） | 缺陷修复（非预期行为） | 复现步骤、根因与回归测试 |
| **`Task`** | 否（豁免） | 非决策类事务性代码工作（如纯补单测、依赖升级） | 产品代码仓内应尽量少出现 |

### 2.2 产品代码仓准入红线
产品代码仓库的 Issues **仅追踪与代码变更直接对应的事项**，两类内容严禁混入：
1. **不对应代码变更的运维/客户配置工单**（如需要应另建独立运维仓）；
2. **未经收敛的原始零散需求**（原始反馈先在需求池归类取舍，收敛为清晰规格后再提正式 Proposal）。

---

## 3. GitHub 标准化配置

以原生 Issue 元数据替代泛滥的 `Proposal-*` / `priority:*` / 类型标签堆砌：

1. **原生 Issue Types（5 类）**：
   * `UED-Design`（绿，`Proposal for UED design`）
   * `SysArch-Design`（紫，`Proposal for system architecture`）
   * `Feat-Design`（蓝，`Proposal for a new functionality`）
   * `Bug`（红，`An unexpected problem or behavior`）
   * `Task`（黄，`A specific piece of work`）
2. **原生自定义 Issue Field（绑定至 3 类 Proposal Type）**：
   * 字段名：**`Proposal`**（Single Select）
   * 选项：**`Draft`**（灰） / **`Accepted`**（绿） / **`Rejected`**（橙）
   * 正文内**不要重复手写** `状态：Draft` 等静态文本，避免与 GitHub Field 状态脱节。
3. **标题规范**：
   * 三类 Proposal 标题统一写 **`Proposal: <简明主题>`**，**不要在标题中重复写 `[SysArch-Design]` 等分类前缀**，分类统一由 Issue Type 承载。
4. **仓库级唯一决议高亮 Label**：
   * **`Resolution`**（深绿 `#0e8a16`，语义：`Accepted Proposal`），作为 `Proposal = Accepted` 在列表页的唯一视觉高亮标签（`Draft` 与 `Rejected` 均不打该标签；拒绝时将 Field 置为 `Rejected` 并关闭为 `Not planned`）。
5. **排期与进度**：统一使用原生 `Milestone` 调度迭代优先级。

---

## 4. 全生命周期流程（SOP）

```mermaid
flowchart TD
    A["需求收敛 (原始想法先整理取舍)"] --> B["创建 Issue 并选定原生 Type"]
    B --> C{"是否 Proposal 类"}
    C -- "Bug / Task" --> H["挂入 Milestone 并关联开发分支"]
    C -- "UED / SysArch / Feat-Design" --> D["标题写 Proposal: 主题<br/>设置 Field: Proposal = Draft"]
    D --> E["异步评审与修订"]
    E --> F{"评审结论"}
    F -- "需完善边界/契约" --> D
    F -- "拒绝" --> G["Field 置为 Rejected<br/>关闭为 Not planned"]
    F -- "通过形成决议" --> I["Field 置为 Accepted<br/>打上 Resolution 绿标"]
    I --> J{"是否排入当前 Milestone"}
    J -- "暂缓排期" --> K["留在 Backlog 备查或预研"]
    J -- "进入当前迭代" --> H
    K -- "轮到排期" --> H
    H --> L["拆小 PR 实现 (描述必须绑定 Issue)"]
    L --> M["单测 + 自动化 CI + AI Code Review"]
    M -- "未通过" --> L
    M -- "通过" --> N["人工 Code Review 终审"]
    N -- "需修正或拆分" --> L
    N -- "Approve" --> O["合入主干并关闭/更新对应 Issue"]
```

### 治理要点
* **完整性前置，拒绝“先过再填空”**：标记 `Accepted` / `Resolution` 前必须写清关键取舍、SSOT 契约与验收标准，不得把核心决策留到编码期临场发挥。
* **自顶向下承接**：复杂需求先用 `UED-Design` 锁产品边界，再拆 `SysArch-Design`（架构/协议）和若干 `Feat-Design`（模块落地）。

---

## 5. 高质量 Proposal 编写规范（四要素 + 排版纪律）

AI 编码高度受“明确约束 + 评估函数”驱动。任何 Proposal 都必须落实以下 **四项必备要素**，严禁用 AI 生成缺乏取舍与边界的空洞水文：

1. **背景、分期范围（P0/P1/P2）与明确非目标（Non-Goals）**：
   * **分期范围（P0 / P1 / P2）**：明确初版必做（P0）与后续分阶段推进项（P1 / P2，如桌面壳封装、二期生态等）；
   * **明确非目标（Non-Goals）**：**只写原则性或长期大概率都不会做的事项**；切勿把“只是初版暂缓、后续排期要做”的功能混入非目标。
2. **SSOT（Single Source of Truth，单一事实来源）**：核心数据模型、状态机、接口/协议契约、交互用例在同一处给出唯一权威定义，杜绝多处口径打架。
3. **单元测试范围与客观验收标准**：列出必须覆盖的关键路径、异常场景与预期输出，作为编码与验收的客观评估函数。
4. **边界条件、关键取舍与反例/不变量（Anti-Examples & Invariants）**：说明为什么选方案 A 而不选方案 B，并显式列出禁止行为、并发/崩溃易错点及不可破坏的不变量。

### 排版与制图纪律（直观架构图 + 适度折叠）
* **Mermaid 图紧凑均衡**：
  * 单层横向并排节点控制在 **2–4 个等宽逻辑分组**内，严禁单排横向平铺 6–8 个细碎节点（会导致画布横向拉伸、字号缩小且上下留出大片空白）；
  * 避免在 `flowchart LR` 中一侧放极矮节点、另一侧嵌套超高纵向子图；长流程优先采用上下均衡的 `flowchart TD`。
* **主干平铺、细则折叠**：顶层保持高信噪比（概要、P0/P1/P2、非目标、核心架构图、不变量与实施切片），将单模块细则、目录清单与完整测试矩阵收进 `<details><summary>...</summary>...</details>`（`<summary>` 后必须空一行）。

### 参考章节骨架（按类型裁减，不死板套用）

```markdown
<!-- Title: Proposal: <简明主题> | Type: UED-Design / SysArch-Design / Feat-Design | Field Proposal: Draft -->

## 1. 概要、分期范围与明确非目标
- 背景与要解决的问题
- 分期范围（P0 本期必做 / P1 紧随迭代 / P2 远期排期）
- 明确非目标（Non-Goals · 原则性长期不做）

## 2. 方案设计 / 契约定义（SSOT）
- 全局架构/状态流转图（紧凑 Mermaid）
- 核心职责速览表 + 按模块 `<details>` 折叠的详细契约

## 3. 边界条件、关键取舍与反例
- 关键取舍对比（选 A 弃 B 的原因）
- 不可破坏的不变量（Invariants）与典型反例

## 4. 测试、验收与实施切片
- 小 PR 实施切片顺序
- `<details>` 折叠的完整单元测试、故障注入与端到端验收矩阵
```

---

## 6. 文档管理红线与四层质量防线

### 文档管理红线（Git vs Issues）
* **严禁将 Proposal、评审记录或架构决策草稿以 Markdown 提交进 Git 代码库**（防文档腐化与编码上下文污染）。
* **代码库内仅保留面向用户的源头文档**（如 `README.md`、使用说明与工程协作 Skill）。

### 四层代码质量防线
1. **高单元测试覆盖率**：锁定状态机、协议与边界行为不退化。
2. **完备自动化 CI 门禁**：编译、单测、竞态检查（如 `go test -race`）、Lint 全自动运行。
3. **AI Code Review 前置过滤**：人工介入前先完成边界遗漏与契约偏离初筛。
4. **人工 Review 终审兜底**：聚焦设计一致性、并发安全、系统副作用与测试有效性；**严控 PR 体积，先抽象再适配**。
