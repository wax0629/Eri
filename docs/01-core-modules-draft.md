# 核心模块总览与进度索引（v1.0 · M1–M6 全部已对齐）

> **状态**：阶段 2 已完成（M1–M6 详细设计均已落盘至 `docs/modules/`，下文第二节保留初期草案脉络供回溯，**最新权威设计以各模块文档为准**）  
> **定位**：用 Go 从零构建的轻量、通用、可扩展 **Agent Harness（运行底座，项目名 Eri）**，原生支持 **Skill + MCP** 插件化，内置可控上下文治理、事件驱动并发与量化评测体系。  
> **使用方式**：按第三节进度表直达各模块 `v1.0` 设计文档；下一步进入阶段 3（毕业设计正式题目与一页构想提纲）与阶段 4（Go 垂直切片编码）。

---

## 一、整体模块拓扑（单向依赖）

```text
           [ CLI / TUI / 轻量 Web 控制台 / Eval Runner ]  (薄客户端，HTTP + SSE)
                              │
                     [ Runtime API & Event Bus ]
                              │
         ┌────────────────────┴────────────────────┐
         ▼                                         ▼
[ M5. Scheduler & Isolation ]             [ M6. Telemetry & Eval ]
 (并发Worker池 / 沙箱隔离)                 (Trace/Span / 录制回放 / 消融评测)
         │                                         ▲
         ▼                                         │ (旁路事件采集)
[ M2. Agent Loop & State Machine ] ────────────────┘
 (执行循环 / 状态与断点持久化 / 熔断 / 人工接管)
    │                     │                     │
    ▼                     ▼                     ▼
[ M1. Model Provider ] [ M3. Context & Skill ] [ M4. Tooling, MCP & Policy ]
 (多协议适配/切换/回放) (组装/压缩/Skill/记忆)  (原生工具/MCP Host/确定性安检门)
```

---

## 二、核心模块简明草案

### M1. Model Provider（模型适配、多厂商切换与录制回放）
- **核心职责**：
  - 定义统一内部消息模型（Canonical IR）与 `Provider` 流式接口（流式增量、Tool Calls 解析、Thinking/Reasoning 块兼容、Token 与 Prompt Cache 用量统计、超时退避重试）。
  - 适配主流底层线协议（OpenAI-Compatible、Anthropic Messages、Google Gemini），覆盖绝大多数国内外模型与本地模型。
  - **模型注册表与个人循环列表（借鉴 Pi）**：支持用户自定义常用模型列表（Model Cycle List），允许通过快捷键 / API 在会话中途快速切换模型，并自动处理跨厂商切换时的消息格式转换。
  - 内置 `ReplayProvider / MockProvider`：支持真实流量录制与 0 成本确定性回放，服务于回归测试与高并发压测。
- **待深入对齐**：
  - [ ] V1 首批接入哪几家线协议（OpenAI / Anthropic / Gemini 是一次性全接还是分批）？
  - [ ] 跨厂商切模型时，上一轮异构 `thinking` 块与 `tool_call_id` 的标准化转换规则。
  - [ ] 配置文件格式（YAML / JSON）；交互载体已定为本地 Web 控制台 + 极简 CLI 共享 HTTP API（见 [02-interaction-and-scope.md](02-interaction-and-scope.md)），待确认模型切换 API 与快捷键绑定细节。

---

### M2. Agent Loop & State（核心执行引擎与状态持久化）
- **核心职责**：
  - 驱动单次任务/会话的 `LLM 推理 ↔ 工具执行` 主循环，支持流式中断（Interrupt）与人工介入（Attach/Inject）。
  - 步级持久化（Checkpoint / Event Log 落盘 SQLite WAL），保证进程异常退出后可从中断步无损恢复。
  - 确定性熔断守卫（Watchdog）：最大步数、Token/费用预算上限、连续重复失败（Doom Loop）检测。
- **已确认的交互前提（详见 [02-interaction-and-scope.md](02-interaction-and-scope.md)）**：
  - 概念分层：`Session` 为持久会话容器（可选绑定 `Workspace`），`Run` 为一次完整执行过程；不割裂前台对话与后台任务，支持硬停止（Abort）、步间柔和插话（Steer）与单会话非阻塞异步审批。
- **待深入对齐**：
  - [ ] `Session` 历史存储采用线性消息流还是支持可分叉消息树（V1 深度）？以及“独立会话关联/转入工作区携带摘要”的底层实现机制。
  - [ ] `Run` 显式状态机（如 `PENDING → RUNNING → WAITING_APPROVAL → COMPLETED / FAILED / CANCELLED`）与 SQLite WAL 表结构定义。
  - [ ] 崩溃恢复时，对“正在执行到一半的外部副作用工具”如何界定幂等与人工确认策略？

---

### M3. Context, Skill & Memory（上下文工程与能力装载）
- **核心职责**：
  - 独立上下文组装管道（Context Pipeline）：优化静态前缀稳定度以提升 KV Cache 命中率。
  - **Skill 渐进式加载（Progressive Disclosure）**：启动只注入 Skill 索引元数据，按需加载完整 SOP 与参考文档，保持内核业务无关。
  - **上下文压缩（Compaction）**：超长工具输出自动截断落盘、早期历史按阈值摘要压缩，防止上下文膨胀与注意力退化。
  - **分层记忆**：区分会话/任务级工作记忆与项目/工作区级共享记忆（V1 优先轻量结构化文件 + SQLite 索引，暂不引入重型向量库）。
- **待深入对齐**：
  - [ ] Skill 规范是否直接兼容主流 `SKILL.md`（YAML frontmatter + Markdown 正文）目录约定？
  - [ ] 压缩触发策略（Token 比例阈值 / 轮次阈值）以及摘要后如何保留可追溯指针？
  - [ ] 跨任务共享基线与文件变更冲突提醒在 V1 做到什么深度？

---

### M4. Tooling, MCP Host & Policy Gateway（工具宿主与确定性安全网关）
- **核心职责**：
  - 统一 `Tool` 接口，同时托管本地最小原生工具集（文件读写/补丁、检索、受控命令执行）与**自研 MCP Host**。
  - **工具 Schema 按需懒加载**：支持挂载大量 MCP 工具时，仅暴露轻量索引/搜索元工具，命中后动态展开具体 JSON Schema，显著压降 Token 成本。
  - **确定性 Policy Gateway（策略拦截中间件）**：非 LLM 代码级规则引擎，对每次工具调用做出三态裁决：`ALLOW`（放行）、`DENY`（硬拦截，如越权路径/高危命令/敏感文件）、`REQUIRE_APPROVAL`（挂起等待人工审批）。
- **待深入对齐**：
  - [ ] 自研 MCP Host V1 覆盖范围：先做 `stdio`（JSON-RPC 2.0 进程管理），还是同时支持 Streamable HTTP？
  - [ ] 策略规则的配置表达方式（声明式规则文件 + 路径白名单 + 命令黑/白名单）。
  - [ ] 工具懒加载的具体交互机制（`search_tools` 检索模式 vs 分类目录展开模式）。

---

### M5. Scheduler & Isolation（并发调度、事件总线与环境隔离）
- **核心职责**：
  - Go Goroutine Worker 池 + `context.Context` 并发任务生命周期控制、限流与优雅退出。
  - 统一 **Event Bus**：对外以标准事件流（SSE）广播实时状态（Token 增量、工具起止、审批请求、步骤落盘），实现内核与 CLI/TUI/Web 解耦。
  - 可插拔 `Sandbox` 隔离接口：屏蔽不同隔离后端差异，支持多任务并行互不污染。
- **待深入对齐**：
  - [ ] V1 默认隔离后端：针对通用工作目录（路径边界守卫 / 目录隔离）与 Git 仓库（按需启用 Git Worktree），以及是否同步纳入 **Docker 容器沙箱**？
  - [x] 交互载体优先级：已确认为 **本地服务化内核（HTTP + SSE） + Go `embed` 本地 Web 控制台（类 Codex 布局，不上 Electron） + 极简 CLI（启停/调试/评测）**（详见 [02-interaction-and-scope.md](02-interaction-and-scope.md)）。

---

### M6. Telemetry & Eval Harness（可观测性与量化评测闭环）
- **核心职责**：
  - 全链路结构化 Trace / Span 记录（`Run → Step → Span(LLM / Tool / Policy / Compaction)`），持久化耗时、Token/Cache、费用、策略拦截明细。
  - 两层评测体系：
    1. **离线确定性回归层（0 成本）**：基于 `ReplayProvider` 验证状态机流转、崩溃恢复、安全规则拦截与 Go 并发压测；
    2. **在线控制变量消融层（论文核心）**：锁死同一基座模型，通过开关对比不同 Harness 机制的量化增益。
- **候选评测维度（5 维）**：
  1. 任务通过率与稳定性（`Pass@1` / `Pass^k`，抽样自 Terminal-Bench / SWE-bench Lite 或自建工程任务集）；
  2. 上下文与 Token 效率（MCP/Skill 全量注入 vs 懒加载、KV Cache 命中率、延迟对比）；
  3. 确定性安全防护（参考 AgentDojo 构造红队注入/越权集，对比纯 Prompt vs Policy Gateway 的拦截率与误拦率）；
  4. 故障容错与熔断（强杀恢复成功率、恢复耗时、Doom Loop 止损 Token）；
  5. Go 后端并发与资源开销（多并发会话内存、SSE P99 延迟、SQLite WAL 吞吐）。
- **待深入对齐**：
  - [ ] 最终毕业论文聚焦哪 3 组核心对比实验（避免铺太开导致实验周期过长）？

---

## 三、对齐进度表

| 模块 | 名称 | 状态 | 备注 |
| :--- | :--- | :--- | :--- |
| M1 | Model Provider & 多模型切换 | 设计已对齐 | 已落盘至 [modules/m1-model-provider.md](modules/m1-model-provider.md)（错误枚举、回放 JSONL 等低层细节推迟至编码期） |
| M2 | Agent Loop & State | 设计已对齐 | 已落盘至 [modules/m2-agent-loop-state.md](modules/m2-agent-loop-state.md)（SQLite+文件混合、5 态精简状态机、LoopHook 插槽、崩溃三态与跨会话边界） |
| M3 | Context, Skill & Memory | 设计已对齐 | 已落盘至 [modules/m3-context-skill-memory.md](modules/m3-context-skill-memory.md)（4层稳定前缀、批处理观察遮蔽+锚定增量摘要、`SKILL.md`渐进披露、白盒Markdown记忆+零代码Dreaming） |
| M4 | Tooling, MCP Host & Policy | 设计已对齐 | 已落盘至 [modules/m4-tooling-mcp-policy.md](modules/m4-tooling-mcp-policy.md)（Pi式4原语+4元工具、自研Go MCP Host、`lazy_proxy`保KV Cache、V1纯Pi默认放开+Tool Profile+可选Policy钩子） |
| M5 | Scheduler & Isolation | 设计已对齐 | 已落盘至 [modules/m5-scheduler-isolation.md](modules/m5-scheduler-isolation.md)（`Executor`、`WorkspaceIsolator` Worktree、单 SSE 快照+`after_seq`、事件驱动 Worker 池、优雅关闭与 V1 `timers` 表） |
| M6 | Telemetry & Eval Harness | 设计已对齐 | 已落盘至 [modules/m6-telemetry-eval.md](modules/m6-telemetry-eval.md)（SQLite `spans` 零依赖追踪、真实折后费用/KV Cache 口径、离线回放与在线消融双层评测、锁定论文 3 组核心实验） |
