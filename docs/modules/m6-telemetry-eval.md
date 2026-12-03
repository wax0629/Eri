# M6 运行追踪、用量与外部评测

> **范围** 已确定日常运行与评测共用一套实现。具体 benchmark 和适配方式待选。\
> **更新日期**：2026-12-03  
> **关联文档**：[01-core-modules-draft.md](../01-core-modules-draft.md) | [02-interaction-and-scope.md](../02-interaction-and-scope.md) | [m1-model-provider.md](m1-model-provider.md) | [m2-agent-loop-state.md](m2-agent-loop-state.md) | [m3-context-skill-memory.md](m3-context-skill-memory.md) | [m4-tooling-mcp-policy.md](m4-tooling-mcp-policy.md) | [m5-scheduler-isolation.md](m5-scheduler-isolation.md)

---

## 一、谁负责什么

用户在工作台查看一次任务做了什么、用了多少 Token、时间花在哪一步。开发者评测同一套 Eri 时，用这些记录解释任务结果。

| 部分 | 职责 |
| --- | --- |
| Eri 运行时 | 按正常流程完成任务。上下文压缩、Skill 加载和 MCP 调用各维护一套实现 |
| M6 | 通过 M2 `LoopHook` 和各模块埋点记录 Trace，供工作台和外部评测按 `run_id` 读取 |
| 外部 benchmark | 优先复用已有题集、运行环境、执行流程和评分器，按原规则判分 |
| 项目测试 | 验证协议、恢复、并发和重连等工程行为，必要时用 M1 回放模型响应 |

评测依赖留在测试环境。先用适配脚本接通首个基准，结果沿用基准自己的格式。是否需要独立评测命令或专用表，等接入后再判断。

## 二、运行记录与计费

### 1. Trace 与 Span

每次 `Run` 对应一条 Trace。每次模型调用、工具执行或压缩各记一条 Span。M6 复用本地 `~/.eri/state.db`，按 `run_id` 和 `step_no` 查询，工作台据此展示执行时间线。

Inbox 中合并领取的事件共享同一条 Trace。可从 Trace 回看本次领取的所有来源。工具 Span 通过 `action_id` 定位 M2 的参数、结果与历史 Diff，子任务可按 `parent_run_id` 找到独立 Trace。模型 Span 关联 [M3 的 ContextManifest](m3-context-skill-memory.md)，同一步若有摘要和主模型等多次调用，按具体调用打开 Context。面板展示时对敏感字段脱敏。

`spans` 表保留 `id`、`run_id`、`step_no`、可空的 `parent_span_id`、`kind`、`name`、`started_at`、`ended_at`、`latency_ms`、`status`（`ok` / `error` / `denied`）、`error_code`。以下明细放入 `attributes_json`。

1. `llm` 记录 `provider`、`model`、`purpose`（`main` / `compaction` / `subtask`）、`ttft_ms`（首字延迟）、M1 五项互斥 Token（`input_uncached`、`cache_read`、`cache_write`、`output`、`reasoning`）、`has_cache_breakdown`、`cache_hit_ratio`（未上报缓存拆分时为 `null`）、`cost_usd`（可空）、`cost_status`（`exact` / `estimated` / `unknown`）、`stop_reason`。
2. `tool` 记录 `tool_name`、`source`（`builtin` / `mcp:<server>`）、`side_effect`、`truncated_to_blob`、`output_bytes`。
3. `compaction` 记录实际执行的 `stage`（`batch_mask` 或 `anchored_summary`）、估算的 `tokens_before`、`tokens_after` 和 `masked_count`。
4. `policy` 记录 `allow`、`rule_name` 和 `reason`。V1 默认的 `NoopPolicy` 跳过记录。

### 2. Token、命中率与费用

先展示供应商上报的用量。[M1](m1-model-provider.md) 将输入和输出拆成互斥的五项。M2 `MaxBudget`、工作台和评测报告共用同一次计算结果。

| 供应商返回 | 输入计费 | 缓存命中率 |
| --- | --- | --- |
| 输入和缓存明细 | 普通输入、缓存读、缓存写分别计价 | 总输入大于零时取缓存读取量除以总输入 |
| 输入只有总量 | 全部按普通输入价，两个缓存计费字段填零 | `has_cache_breakdown = false`，显示“未上报” |
| 没有 `usage` | 费用未知 | 未上报 |

命中率缺失或分母为零时存 `null`。只有供应商明确报告零命中且总输入大于零时才显示 0%。主循环命中率只统计 `purpose = "main"`，汇总时用有明细的调用累计缓存读取量和总输入后相除。

单价来自 `~/.eri/models.json` 的 `pricing`，单位为美元 / 百万 Token。`reasoning_per_1m` 省略时沿用输出价。

```text
cost_usd = (
    input_uncached * input_uncached_per_1m
  + cache_read     * cache_read_per_1m
  + cache_write    * cache_write_per_1m
  + output         * output_per_1m
  + reasoning      * reasoning_per_1m
) / 1_000_000
```

* `pricing.source = configured` 时按配置价计算（`cost_status = exact`），参考价（`pricing.source = estimated`）标为 `estimated`。缺少缓存拆分本身不改变费用状态。
* 只有用量非零的项需要单价。缺少必要单价或整个 `usage` 时，费用为 `null`，状态为 `unknown`。保留已知用量，提示金额上限无法保证，仍执行 `MaxSteps`。
* 每次摘要调用单独记为 `purpose = "compaction"` 的 `llm` Span，挂在相应压缩操作下，按摘要模型单价计入预算。汇总 Run 时每条 `llm` Span 只计一次。若有缺失，标出已知小计和缺失次数，总额标为未知。否则只要含参考价，总额就标为估算。

### 3. 两个可复算的例子

假设普通输入、缓存读、缓存写和输出的配置价依次为每百万 Token 3、0.30、3.75 和 15 美元。推理沿用输出价。

* **没有缓存明细**时，若供应商报告输入 10,000 Token，输入费用为 `10,000 × 3 / 1,000,000 = $0.030`，命中率未上报。输出另计。
* **有缓存明细且触发摘要**时，假设主循环总输出 3,000，已含推理 2,000，故普通输出计 1,000。主循环命中率为 `80,000 / 92,000 = 86.96%`。下表两次调用使用同一模型，合计金额同时用于预算、工作台和评测。

| 调用 | 普通输入 | 缓存读 | 缓存写 | 普通输出 | 推理 | 费用（美元） |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 主循环 | 2,000 | 80,000 | 10,000 | 1,000 | 2,000 | 0.1125 |
| 摘要 | 20,000 | 0 | 0 | 800 | 0 | 0.0720 |
| 合计 | 22,000 | 80,000 | 10,000 | 1,800 | 2,000 | 0.1845 |

## 三、如何接入现成 benchmark

先找能回答研究问题、允许接入外部 Agent 且有可复用评分器的基准。具体题集和框架待选。接通一道题时，按以下流程验收。

1. **准备任务时**沿用基准的环境和初始文件，为每次尝试准备独立工作区和会话。记录基准版本、题号、尝试编号、Eri 提交、模型和运行条件。
2. 适配脚本通过 CLI 或本地 HTTP 接口**提交任务**，保存题号、尝试编号和 `run_id` 的对应关系，等到任务结束或超时。Eri 使用日常的工具、Skill 和压缩流程。
3. 将答案或工作区改动交给**原评分器**，保留原始结果。运行结束只说明 Eri 停止执行，是否通过由评分器判定。失败和超时也保留记录。
4. 脚本**按 `run_id` 关联运行数据**，读取用量、费用、步数、首字延迟（TTFT）、缓存情况和耗时，合并到基准结果。若一次尝试涉及多个 Run，按 ID 去重后汇总，保留各自 Trace。端到端耗时按实际起止时间计算。

验收时，从一条成绩能查回对应 Trace，并核对用量与工作台一致。比较两个版本时固定模型、题集和运行条件，报告通过率、耗时与总用量，注明缓存状态和缺失数据。

### 需要对照时

优先改变测试输入或环境。例如固定 Eri 版本、模型和题目，在两份干净环境中分别提供和移除该题的 Skill，再用同一评分器判分。差异反映提供这份 Skill 的效果。仅凭这一对照，无法判断渐进加载节省了多少费用。

同样，单次压缩前后的 Token 差值只能说明当步上下文缩小了多少。若确需隔离某个内部改动，可在临时提交上做一次对照，记录差异和结果。产品配置与工作台不提供消融开关。

### 何时自建专项基准

协议解析、工具行为、故障恢复和 SSE 重连先写成普通项目测试。例如用 `ReplayProvider` 固定模型响应，由测试模拟进程中断或客户端慢消费，核对状态、文件和页面输出。评估真实模型的任务表现时需要重新调用模型。

只有现成 benchmark 覆盖不了明确的研究问题时，才考虑补充**至多一个** Eri 专项基准。例如论文若要量化中断恢复，可复用隔离工作区中的故障测试，统计恢复耗时、重复写入次数和重连后的结果一致性。题目和指标尚未选定。

## 四、Go 接口草案与待定项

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

实现时再确定首个基准、读取运行记录的具体接口和 Trace 面板的视觉细节。录制回放样本时应移除认证头和密钥。
