# M6：Telemetry & Eval Harness（可观测性与量化消融评测）

> **状态**：设计已对齐（v1.0 · 低层编码细节与具体测试题集编排推迟至实现期）  
> **更新日期**：2026-12-03  
> **关联文档**：[01-core-modules-draft.md](../01-core-modules-draft.md) | [02-interaction-and-scope.md](../02-interaction-and-scope.md) | [m1-model-provider.md](m1-model-provider.md) | [m2-agent-loop-state.md](m2-agent-loop-state.md) | [m3-context-skill-memory.md](m3-context-skill-memory.md) | [m4-tooling-mcp-policy.md](m4-tooling-mcp-policy.md) | [m5-scheduler-isolation.md](m5-scheduler-isolation.md)

---

## 一、模块定位与核心设计原则

M6 承担 **Eri** 的可观测性与量化验证闭环，服务双重目标：
1. **日常可调试性**：让每次 `Run` 的耗时分布、Token/KV Cache 命中率与真实折后费用在本地 Web 控制台一目了然；
2. **毕业论文实验底座**：内置统一评测运行器（`eri eval`），支持零费用离线回归/压测与在线控制变量消融实验，一键导出论文直接可用的 Markdown / CSV 对比表。

核心原则：
* **零外部监控依赖**：不引入 Jaeger / Prometheus / Langfuse 等重型外部中间件，全部 Trace/Span 与评测结果直接复用 `~/.eri/state.db`（SQLite WAL），同时保留极简 `Tracer` 接口供未来对接 OTLP 导出。
* **旁路零侵入采集**：通过 M2 `LoopHook` 与 M1/M3/M4/M5 埋点旁路写入，不污染主循环业务语义。
* **分层验证、各司其职**：明确区分 **离线固定模型回放（测纯 Go 系统可靠性与并发）** 与 **在线真实模型消融（测上下文/工具策略对真实智能表现与成本的增益）**。

---

## 二、可观测性数据模型：Trace / Span 与真实成本口径

### 1. 结构化 `spans` 表
一次 `Run` 即是一条完整的 **Trace**；循环内每步发生的独立操作记录为一条 **Span**，挂在 `run_id + step_no` 下，构成 `Run → Step → Span` 层次树，供 Web 控制台渲染瀑布时间线并供 SQL 聚合统计：

* **`spans` 表核心字段草案**：
  * `id`, `run_id`, `step_no`, `parent_span_id`（可空）, `kind`（`llm` / `tool` / `compaction` / `policy`）, `name`（如模型名、工具名、策略名）, `started_at`, `ended_at`, `latency_ms`, `status`（`ok` / `error` / `denied`）, `error_code`, `attributes_json`（各类型专属明细）。
* **4 类 Span 关键属性**：
  1. **`llm`**：`provider`、`model`、`purpose`（`main` / `compaction` / `subtask`）、`ttft_ms`（首字延迟）、M1 五项互斥 Token（`input_uncached`、`cache_read`、`cache_write`、`output`、`reasoning`）、`has_cache_breakdown`、`cache_hit_ratio`（未上报缓存拆分时为 `null`）、`cost_usd`（可空）、`cost_status`（`exact` / `estimated` / `unknown`）、`stop_reason`；
  2. **`tool`**：`tool_name`、`source`（`builtin` / `mcp:<server>`）、`side_effect`、`truncated_to_blob`、`output_bytes`；
  3. **`compaction`**：`strategy`（如 `batch_mask` / `anchored_summary`）、`tokens_before`、`tokens_after`、`masked_count`；
  4. **`policy`**：`allow`、`rule_name`、`reason`（V1 默认 `NoopPolicy` 不产生噪音；开启可选安全模式时自动记录）。

### 2. 统一费用、预算与实验报表口径
M2 Watchdog `MaxBudget`、M6 `spans` / `runs` 账单、Web 控制台 `Trace & Lab` 与 `eri eval` 报表**强制共用同一套单价与算式**：

* **单价元数据（`~/.eri/models.json` 中模型条目的可选 `pricing` 对象，单位：美元 / 百万 Token）**：
  * `input_uncached_per_1m`、`cache_read_per_1m`、`cache_write_per_1m`、`output_per_1m`；
  * `reasoning_per_1m`（**可选**；若省略则默认等于 `output_per_1m`，与主流厂商推理 Token 按输出价计费的规则一致）；
  * `source`：`configured`（用户填写的实际/合同单价 → `cost_status = exact`）或 `estimated`（内置/参考价 → `cost_status = estimated`，界面与报表显式标为**估算**）。若模型缺价、缺少该次非零分桶对应的单价，或供应商未返回 `usage`，则 `cost_usd = null` 且 `cost_status = unknown`（标为**未知**，**绝不按 `0` 静默混算**；报表需标注缺失条数，`MaxBudget` 提示无法按金额硬熔断并回退依赖 `MaxSteps`）。
* **两项核心效率算式**（基于 M1 五项互斥 `Usage`）：
  * **KV Cache 命中率**：当 `has_cache_breakdown = true` 且总输入 `total_in = input_uncached + cache_read + cache_write > 0` 时，记为 `cache_read / total_in`；若 `has_cache_breakdown = false` 或未返回 `usage`，记为 `unknown`（`null`），避免误显示为 `0%`；
  * **单次 `llm` Span 折后成本（USD）**：
    ```text
    cost_usd = (
        input_uncached * input_uncached_per_1m
      + cache_read     * cache_read_per_1m
      + cache_write    * cache_write_per_1m
      + output         * output_per_1m
      + reasoning      * reasoning_per_1m   // 未配置时取 output_per_1m
    ) / 1_000_000
    ```
* **摘要调用计入规则**：M3 Tier 2 锚定摘要（或 `naive_summary`）触发的 LLM 调用必须记录为独立的 `llm` Span（通过 `parent_span_id` 挂在对应 `compaction` Span 下，`purpose = "compaction"`），按该摘要模型自身单价计费，并**全额计入所属 `Run` 总费用、M2 `MaxBudget` 与 `eval_cases.cost_usd`**（报表可拆列主循环费用 vs 摘要费用；KV Cache 命中率默认统计主循环 `purpose = "main"`，避免一次性摘要调用扭曲主循环缓存命中曲线）。
* **完整计算样例（从原始用量到 `Run` 总费用）**：
  * 假设模型单价（`/ 1M tokens`）：`input_uncached = $3.00`、`cache_read = $0.30`、`cache_write = $3.75`、`output = $15.00`（`reasoning_per_1m` 未单独配置，沿用 `$15.00`）。
  * **主循环 Step 1（`purpose = "main"`）**：假设供应商原始回包 `completion_tokens = 3,000`（含 `reasoning_tokens = 2,000`），经 M1 归一化为互斥桶：`input_uncached = 2,000`、`cache_read = 80,000`、`cache_write = 10,000`、`output = 1,000`、`reasoning = 2,000`。
    * 输入费用：`(2,000×3.00 + 80,000×0.30 + 10,000×3.75) / 1,000,000 = 0.0060 + 0.0240 + 0.0375 = $0.0675`
    * 输出+推理费用：`(1,000×15.00 + 2,000×15.00) / 1,000,000 = 0.0150 + 0.0300 = $0.0450`
    * Step 1 小计：`$0.1125`；主循环 KV Cache 命中率：`80,000 / (2,000 + 80,000 + 10,000) = 86.96%`
  * **压缩摘要调用（`purpose = "compaction"`，假设同模型）**：`input_uncached = 20,000`、`cache_read = 0`、`cache_write = 0`、`output = 800`、`reasoning = 0`。
    * 摘要小计：`(20,000×3.00 + 800×15.00) / 1,000,000 = 0.0600 + 0.0120 = $0.0720`
  * **`Run` 总费用（同步累加至 `MaxBudget` 与实验报表）**：`$0.1125 + $0.0720 = $0.1845`（若其中任一 Span 为 `unknown`，总费用同时标出 `unknown` / 已知下界与缺失 Span 数；若含 `estimated` 且无 `unknown`，整体标为 `estimated`）。

---

## 三、两层评测体系与 `eri eval` 运行器

### 1. 两层评测边界（避免误用离线回放）

| 层级 | 底层 Provider | 费用 | 测什么（核心职责） | 不测什么 |
| :--- | :--- | :--- | :--- | :--- |
| **第 1 层：离线确定性回归 & 压测** | M1 `ReplayProvider`（录像回放 / 脚本化模拟延迟与故障） | **\$0** | M1 异构流式碎片解析、M2 状态机/Watchdog 熔断/崩溃三态恢复、`event_inbox` 幂等去重与合并、M4 校验与策略拦截、M5 Go 并发与 SSE `after_seq` 续接压测 | **不用于**评估会改变模型输出行为的上下文/Prompt/懒加载策略 |
| **第 2 层：在线控制变量消融实验** | 真实大模型 API（单组实验锁死同一基座模型与题集） | 真实调用 | 锁定基座模型，通过开关矩阵控制单一变量，定量评估 M3/M4 机制对通过率、真实成本、KV Cache 命中率、总步数与延迟的影响 | 不拿来测底层高并发（易受厂商 429 限流干扰） |

### 2. 统一运行器与 2 张评测表
通过极简 CLI 子命令 **`eri eval run --suite <path> --matrix <path>`** 驱动批量实验，结果写入 SQLite：
* **`eval_runs`（实验批次表）**：`id`, `suite_name`, `mode`（`offline` / `online`）, `model`, `config_matrix_json`（记录本次实验的策略开关组合）, `total_cases`, `passed_cases`, `total_cost_usd`（可空）, `cost_status`（`exact` / `estimated` / `unknown`）, `unknown_cost_cases`, `avg_cache_hit_ratio`（可空）, `started_at`, `ended_at`。
* **`eval_cases`（单题成绩单）**：`id`, `eval_run_id`, `case_id`, `run_id`（外键关联至真实 `runs` 与 `spans`，支持一键回溯每道题的完整 Trace）, `passed`（bool）, `steps`, `input_uncached_tokens`, `cache_read_tokens`, `cache_write_tokens`, `output_tokens`, `reasoning_tokens`, `cache_hit_ratio`（可空）, `cost_usd`（可空，含摘要调用）, `cost_status`（`exact` / `estimated` / `unknown`）, `latency_ms`, `failure_tag`（如 `F1/F2/F3` 压缩错误归因或异常分类）。
* **一键出表**：`eri eval report --compare <id1,id2,...> --format md|csv` 直接输出论文对比表。

---

## 四、毕业论文核心 3 组实验方案（方案 A · 已暂定）

聚焦 **上下文与缓存效率、工具/技能扩展效率、Go 底座可靠性与并发性能** 三大主轴，全部与 M1–M5 已对齐架构严丝合缝：

### 实验 1（在线真模型）：M3 工作上下文减负策略与 KV Cache 协同消融
* **研究问题**：在长程多步任务中，不同工作上下文压缩策略对**任务通过率、真实折后成本、KV Cache 命中率与总步数（验证学术界“摘要拉长轨迹效应”）**的影响。
* **控制变量**：锁死同一真实模型与 15–20 道多步真实代码排查/修复任务，仅切换配置项 **`context.compactor_strategy`**：
  1. `none`（无减负基线）
  2. `sliding_mask`（逐轮滑窗遮蔽 —— 量化展示破坏 KV Cache 前缀的真实费用代价）
  3. `batch_mask`（阈值批处理观察遮蔽）
  4. `naive_summary`（传统全量重写摘要 —— 验证约束遗忘与轨迹拉长效应）
  5. `batch_mask_then_anchored`（Eri 默认两级链：批处理遮蔽 + 锚定增量摘要）
* **核心指标**：`Pass@1` 通过率、真实折后费用（\$，含摘要调用）、KV Cache 命中率（%）、首字延迟（TTFT）、平均完成步数、压缩相关失败归因（F1 触发误判 / F2 信息丢失 / F3 漏读），并固定记录基座模型、题集与缓存状态。

### 实验 2（在线真模型）：M3+M4 工具与 Skill 渐进懒加载消融
* **研究问题**：在挂载大量外部 MCP 工具（如 50–80 个真实/模拟工具）与多个 `SKILL.md` 时，全量注入 vs 懒加载（以及“动态改 Layer 1” vs “固定代理保缓存”）对 **Token 成本、KV Cache 命中率、工具选择准确率与端到端延迟** 的定量增益。
* **控制变量**：锁死同一真实模型与 15–20 道跨工具/多 Skill 综合任务，切换 **`tool.loading_mode` + `skill.loading_mode`** 共 **4 组对照**（确保工具与 Skill 的收益可分别独立归因）：
  1. `eager` + `eager`（全量基线：全量 MCP 工具 Schema 与全量 Skill 正文直接注入 Layer 1）
  2. `eager` + `progressive`（**Skill 单变量对照**：工具仍全量，仅 Skill 改为 L0 索引 + `load_skill` 按需加载）
  3. `lazy_expand` + `progressive`（工具动态展开对照：固定 Skill 渐进，检索后动态将工具 Schema 注入 Layer 1 `tools` 列表）
  4. `lazy_proxy` + `progressive`（Eri 默认方案：固定 Skill 渐进，工具走固定 `search_tools` + `call_mcp_tool` 代理元工具，保持 Layer 1 字节零变更）
* **归因对照关系**：`① vs ②` 单独归因 **Skill 渐进披露** 收益；`② vs ③ / ④` 单独归因 **工具懒加载** 收益；`③ vs ④` 单独归因 **固定代理保 KV Cache** 收益；`① vs ④` 为组合总收益。
* **核心指标**：首轮与总输入 Token 降幅、KV Cache 命中率、首步工具/Skill 命中准确率、任务通过率、真实折后费用、首字延迟（TTFT）与端到端耗时（实验报表须记录基座模型、题集版本与缓存状态）。

### 实验 3（离线 \$0 成本）：M2+M5 Go 运行底座可靠性与高并发 SSE 压测
* **研究问题**：作为 Go 服务化 Agent 运行底座，Eri 在崩溃强杀、死循环与高并发流式推流场景下的可靠性、内存与延迟表现如何？
* **实验组成**（基于 `ReplayProvider`，\$0 费用且排除外部 API 限流干扰）：
  * **3a · 故障注入与崩溃恢复**：构造 `read`（`read_only`）与 `edit`/`bash`（`side_effect`）半路 `SIGKILL` 强杀、`event_inbox` 重复投递与连发、Doom Loop 死循环用例，量化对比无恢复/盲目重跑基线与 Eri 方案的 **只读自动续跑率、副作用重复执行率（目标 0%）、Doom Loop 止损 Token 比例与恢复耗时**；
  * **3b · Go 并发与流式推流压测**：模拟 10 / 50 / 100 并发会话匀速流式推送 + 随机 F5 刷新重连 + 注入卡死慢消费客户端，实测 **常驻内存占用、SQLite WAL 写入吞吐、SSE 推送 P99 延迟、以及 `Snapshot + after_seq` 续接丢字/重字率（目标 0%）**。

> **可选未来扩展**：若后期论文希望补充安全维度，可零侵入接入 M4 可插拔 `PolicyHook` + `ToolProfile`（`readonly`/`dream`），增加 20 条左右 Prompt Injection / 记忆投毒红队对照用例（纯 Prompt 防御 vs 代码级确定性拦截）。

---

## 五、核心 Go 接口草案与推迟项

```go
type SpanKind string // "llm" | "tool" | "compaction" | "policy"

type Tracer interface {
    StartSpan(ctx context.Context, runID string, stepNo int, kind SpanKind, name string) (context.Context, Span)
}

type Span interface {
    SetAttrs(attrs map[string]any)
    End(status string, err error)
}
```

**推迟至编码期细化的低层实现项**：
* `eval/` 目录下具体测试题集（Task Suite）JSON/YAML 格式与自动化断言脚本（如单元测试通过、文件内容校验）；
* `ReplayProvider` 录像文件脱敏规则（确保录制文件不残留任何 HTTP Auth Header 或 API Key）；
* 前端 Trace 瀑布面板与对比统计视图的具体组件样式。
