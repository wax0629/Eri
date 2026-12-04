# M2：Agent Loop & State（核心执行引擎、状态持久化与扩展插槽）

> **状态**：设计已对齐（v1.0 · 具体 DDL 索引与编码细节推迟至实现期）  
> **更新日期** 2026-12-04\
> **关联文档**：[01-core-modules-draft.md](../01-core-modules-draft.md) | [02-interaction-and-scope.md](../02-interaction-and-scope.md) | [m1-model-provider.md](m1-model-provider.md)

---

## 一、模块定位与核心设计原则

M2 是整个 **Eri** 的执行心脏。它刻意保持**极薄的外层循环骨架**（单主循环 + 工具自治，遵循 Bitter Lesson，不写死垂类业务 DAG），把真正的工程壁垒沉淀在循环夹缝里的**步级持久化、崩溃恢复、熔断守卫、并发防重入与正交扩展插槽**中。

### 1. 三类状态严格分离（安全与可靠性铁律）

| 状态类型 | 涵盖内容 | 合法写入方 | 不可违背的约束 |
| :--- | :--- | :--- | :--- |
| **工作状态（Work）** | `messages`、`runs.current_step`、工具执行结果 | 主循环引擎（受模型决策推进） | 随 `for` 循环正常演进 |
| **控制状态（Control）** | `Session.paused` 暂停开关、`Abort` 信号、`ToolProfile` / 可选策略配置、预算与步数上限 | **仅限可信控制入口**（Web UI / CLI / 策略代码） | **协议与工具层隔离**：永不经 LLM 转发，绝不提供给 LLM 任何能修改控制状态的内置 Tool |
| **知识状态（Knowledge，归 M3）** | 历史摘要、项目记忆、用户偏好 | M3 压缩与记忆模块 | **只作参考与建议，永不作为权限或授权凭据** |

> **与 V1 默认宿主机权限的边界说明（对齐 M4/M5）**：上述控制状态隔离属于 **Agent 协议与工具接口层边界**。V1 默认 `full` 档位下，`bash` 经 M5 `HostExecutor` 以当前 OS 用户身份在宿主机直跑，理论上宿主机进程可绕过工具接口直接访问 `~/.eri/state.db` 等本机文件；因此 **V1 默认模式定位于受信任的本地个人工作区与工具**。若需进程级强制隔离（对抗恶意仓库/不可信命令），须开启 M4 可选安全模式（`PolicyHook` 中枢文件保护）并将 M5 `Executor` 替换为容器或 OS 沙箱执行器。

### 2. 架构乘法：4 个正交扩展插槽

为保证后续接入 `/goal`（长跑自动验收）、`Heartbeat`（心跳巡检）、`Cron`（定时任务）、`Webhook / IM` 及插件系统时**零侵入内核主循环**，M2 预留 3 个极简正交插槽（与 M3/M4 共同构成 4 大扩展面）：

1. **`InboxEvent`（`event_inbox`）统一入口**：所有想唤醒会话的来源（Web 对话、CLI、子任务回传、Cron/Timers、Heartbeat、未来 IM Webhook/WebSocket）统一封装为事件信封入收件箱表，天然共享去重、暂停检查、排队与监控。
2. **`LoopHook` 生命周期插槽**：主循环暴露 4 个极简钩子（`BeforeStep`、`BeforeToolCall`、`AfterToolCall`、`BeforeRunEnd`）。Watchdog、M4 可选策略钩子、M6 埋点、大输出落盘以及未来的 `/goal` 验收续跑均以 Hook 形式接入。
3. **`metadata_json` 透传扩展字段**：`sessions` 与 `runs` 表均保留内核透明的 `metadata_json` 列，承接上层模式（如 `/goal` 验收配置）与插件状态，免改内核表结构。
4. **能力与知识外置（M3/M4）**：`SKILL.md` + `Tool / MCP`。

---

## 二、存储选型与目录分层

### 1. 选型结论：SQLite WAL + 普通文件（Go `Store` 接口抽象）
- **为什么不选纯 JSONL**：无法低成本支持多会话并发状态查询（全局状态总览、M6 聚合统计）与原子跨实体事务（去重、Pause 校验与并发状态防竞态）。
- **为什么不选外部 PostgreSQL / 嵌入式 KV**：PostgreSQL 违背本地 Mac/Windows 零安装单二进制交付目标；嵌入式 KV 缺乏二级索引与 SQL 聚合。
- **最终方案**：
  - 使用纯 Go 零 CGO 的 **SQLite WAL**（`modernc.org/sqlite`）存储结构化状态与索引；
  - 配置文件与超大文本走普通文件，避免数据库膨胀并保留人类可读性；
  - 代码层通过 Go `Store` 接口解耦，多租户服务端部署场景下可平滑替换至 PostgreSQL。

### 2. 运行时数据目录（`~/.eri/`，不入 Git）与代码目录分工

```text
~/.eri/                     # 运行时个人数据目录（跨 Mac/Win 一致，支持 --home 覆盖）
├── models.json                # 【普通文件】M1 模型与供应商配置
├── auth.json                  # 【普通文件】M1 凭据（Unix 权限 0600）
├── state.db                   # 【SQLite WAL】M2–M6 结构化状态与索引
├── memory/                    # 个人笔记在 global/，项目笔记在 projects/<project_id>/
├── blobs/                     # 【普通文件目录】超大工具输出原文（如 act_99.txt，DB 只留摘要与路径）
└── replays/                   # 【普通文件目录】M1 离线录制回放夹具（.jsonl）
```

> 源码仓库按 `cmd/eri`（单二进制聚合 `eri serve` 服务与 `eri run`、`eri ls` CLI 子命令）+ `internal/{provider,loop,store,context,tool,scheduler,telemetry,server}` + `web/`（经 `//go:embed` 打入 `eri` 单二进制）+ `skills/` + `docs/` 分层组织。

---

## 三、核心实体关系与数据表设计

### 1. `Step` 的界定与落盘取舍
- **明确界定**：Agent 主循环是一个 `for` 循环，**完整跑完 1 圈 = 1 个 `Step`**（包含 1 次 LLM 推理 + 该次模型返回的全部工具调用执行完并收回 `tool_result`）。即使模型单次回复并行发起 3 个工具调用，也仍归属同 1 个 `Step`；触发本次 `Run` 的用户输入消息在循环前落盘，记 `step_no = 0`。
- **落盘取舍**：V1 **不单独建 `steps` 表**，仅作为逻辑编号 `step_no` 挂在 `messages`、`actions` 与 M6 `spans` 上，并在 `runs` 表维护 `current_step`，避免冗余中间表与额外写事务。

### 2. M2 核心实体关系图

```mermaid
erDiagram
    PROJECT |o--o{ SESSION : "sessions.project_id 可空"
    SESSION ||--o{ SESSION : "Fork/Handoff (parent_session_id)"
    SESSION ||--o{ RUN : "1 : N (同会话串行)"
    SESSION ||--o{ MESSAGE : "1 : N (线性seq)"
    SESSION ||--o{ EVENT_INBOX : "归属会话"
    RUN |o--o{ EVENT_INBOX : "领取后通过 run_id 关联，可合并多条"
    RUN ||--o{ RUN : "派发子任务 (parent_run_id)"
    RUN ||--o{ MESSAGE : "产出 (step_no)"
    RUN ||--o{ ACTION : "1 : N (step_no)"
    ACTION ||--o| BLOB_FILE : "0..1 超大输出落盘"
```

### 3. 项目、会话与执行记录（概念级）

`projects` 保存项目的 `id`、`name` 和可选的仓库关联。ID 在创建时分配，跨设备沿用。即使两个项目关联同一仓库，也保留各自的会话和记忆。

1. **`sessions`（会话容器）**：
   - `id`, `title`, `project_id`（引用 `projects.id`，独立会话为空）, `parent_session_id`（可空，记录 Fork 来源）, `active_model`, `paused`（bool，控制状态）, `metadata_json`, `created_at`, `updated_at`
   - 项目会话默认沿用项目目录。需要独立目录时，在会话元数据中记录这项要求及可选的仓库、分支或 PR 引用，随会话同步。单独关联一个 PR 不会自动切换目录。
2. **`runs`（单次完整执行）**：
   - `id`, `session_id`, `parent_run_id`（可空；父子任务关联）, `tool_profile`（`full`/`dream`/`readonly`）, `status`（5 态枚举）, `current_step`, `epoch`（单调递增租约号）, `stop_reason`, `error_message`, `usage_total_json`, `metadata_json`, `started_at`, `ended_at`
3. **`messages`（线性对话历史，M1 Canonical IR 落盘）**：
   - `id`, `session_id`, `run_id`, `step_no`, `seq`（同会话严格递增序号）, `role`（`user`/`assistant`/`tool_result`）, `content_json`, `provider`, `wire_api`, `model`, `thinking_level`, `stop_reason`, `usage_json`, `created_at`
4. **`actions`（不可变工具调用快照与崩溃恢复）**：
   - 不可变快照字段：`id`, `run_id`, `step_no`, `tool_use_id`, `tool_name`, `args_json`, `side_effect`（bool：`false=read_only`, `true=side_effect`）
   - 可变状态字段：`status`（`pending` / `running` / `ACCEPTED` / `BLOCKED` / `UNKNOWN`）, `block_reason`（命中可选策略钩子时的拦截说明）, `result_summary`, `blob_path`（可空）, `edit_diff_ref`（可空，指向 [M4 历史编辑](m4-tooling-mcp-policy.md)）, `started_at`, `ended_at`
5. **`event_inbox`（统一事件收件箱与幂等去重）**：
   - `event_id`（`UNIQUE` 业务幂等键）, `session_id`, `type`（`user_msg` / `subtask_done` / `cron` / `heartbeat` / `webhook`）, `source_session_id`（可空）, `source`（入口，如 Web 或 CLI）, `payload_json`, `created_at`, `run_id`（可空，关联同一会话的 Run）, `claimed_at`（可空，首次领取时间）
   - 待领取时 `run_id` 和 `claimed_at` 均为空，领取时一起写入。每个事件最多关联一个 Run。按 `run_id` 查回所有合并来源。执行结果和结束时间直接读取 `runs`。

**本机目录绑定**单独存在本机的 `state.db`。项目默认目录按 `project_id` 查，会话专用目录按 `session_id` 查。绑定中的绝对路径不写入可漫游的项目或会话元数据。解绑只清除本机映射，保留项目、会话和另一台设备的绑定。目录选择与缺失时的行为见 [M5](m5-scheduler-isolation.md)。

---

## 四、`Run` 状态机、主循环与主流避坑细则

### 1. `Run` 5 状态流转图（V1 精简版）

```text
               (Worker 开始执行)
  [queued] ─────────────────────► [running] ──────► [completed] (模型 stop 且 BeforeRunEnd 放行)
                                     │  │
                                     │  ├─────────► [aborted]   (用户点 Abort)
                                     │  │
                                     │  └─────────► [failed]    (不可恢复错 / 硬熔断 /
                                     │                           side_effect 崩溃 UNKNOWN)
```

- `queued` 表示已经有 Run、尚未开始主循环。待领取的 Inbox 事件没有 Run。领取后若进程中断，按原 Run 恢复，保留首次领取时间。
- **V1 精简说明（与 M4 同步）**：V1 对齐 Pi 极简哲学，取消日常工具调用前的阻塞审批弹窗，同步移除 `waiting_approval` 挂起态，状态机收敛为 5 态；`LoopHook.BeforeToolCall` 钩子位完整保留，后续引入可选安全模式或人工审批时可平滑扩展。

### 2. 主循环骨架与 3 条主流工程避坑细节（对齐 Codex / Claude Code / Pi）

每一圈 `for` 循环执行顺序：
1. `LoopHook.BeforeStep`（Watchdog 检查 `MaxSteps` / `MaxBudget` / `Session.paused`）；
2. 清空落盘的 **`Steer` 待注入队列**，将用户步间纠偏消息追加为新 `user` 消息；
3. 调 M3 组装上下文 → 调 M1 流式推理（绑定 `runCtx`，`Abort` 触发 `cancel()` 毫秒级断流）；
4. 若 `assistantMsg.StopReason != "toolUse"`：
   - 正常结束前过 **`LoopHook.BeforeRunEnd`**；若钩子返回 `Continue(prompt)`（如未来 `/goal` 验收未通过），注入该消息继续循环，否则标记 `completed` 退出；
5. **避坑 ①：`stop_reason == "length"` 截断保护（源自 Pi）**：若输出触及 `max_output` 被截断且含 `tool_use`，参数可能残缺——**一个都不执行**，统一生成合成错误 `tool_result` 令模型拆分重试；
6. 写入不可变 `actions` 快照 → 过 `LoopHook.BeforeToolCall`（M4 可选策略钩子，V1 默认全放行）：
   - **避坑 ②：策略拦截「拒绝（DENY）」不杀停循环（源自 Claude Code）**：开启可选策略规则且命中 `DENY` 时，将 `action` 记为 `BLOCKED`，写入带拒绝理由的 `tool_result` 并续跑，让模型自纠偏换方案（仅用户点 `Abort` 才硬终止）；
7. **避坑 ③：单步多工具读写串并行降级（源自 Pi）**：若本步所有工具均为 `read_only`，Go 并发执行提速；只要混入任意 `side_effect` 工具，自动退化为按序串行，防止写冲突；
8. 调 `LoopHook.AfterToolCall`（超大输出截断落 `blobs/`、Watchdog 死循环检测、M6 Trace 打点）。

### 3. 人工介入与 Watchdog 熔断
- **`Abort`（硬刹停）**：取消 `runCtx`，立刻掐断 SSE 流 / 杀掉正在执行的子进程；已完成的完整步历史全部保留在 `Session` 中，随时可发新消息继续。
- **`Steer`（柔和插话）**：不打断正在执行的工具，落盘排队，在当前步工具安全收尾后、下一步调 LLM 前注入。
- **Watchdog（内置 `LoopHook`）**：
  - `MaxSteps`（单次 Run 步数上限，如默认 25~30 步）；
  - `MaxBudget` 按 [M6](m6-telemetry-eval.md) 的规则累计每次模型调用费用，含摘要。只上报输入总量时，全部按普通输入价计入预算。使用参考价时提示估算。缺少用量或必要单价时，提示无法按金额硬熔断，仍以 `MaxSteps` 限制步数。
  - **两段式 Doom Loop 检测**：对工具调用算指纹 `hash(tool_name + normalized_args)`；若连续 3 次同指纹失败或连续 5 步全错无进展，**第 1 次注入系统警告给模型自救换思路，紧接着再犯则硬熔断终止 `Run`**。

---

## 五、崩溃恢复、并发保护与跨会话边界

### 1. 崩溃恢复：不可变快照 +「未知 ≠ 未发生」
1. 每个工具注册时静态声明 `read_only` 或 `side_effect`；
2. 调用外部工具前先将不可变快照（`tool_name`, `args_json`, `side_effect`）落盘，并先写 `status = running`；
3. `eri` 异常强杀重启后扫描未终态 `runs` / `actions`，按三态收口（`ACCEPTED` / `BLOCKED` / `UNKNOWN`）：
   - **`read_only` 工具**中断于 `running` → 天然幂等，**自动安全重跑、无感续跑**；
   - **`side_effect` 工具**中断于 `running` → **绝不盲目重跑**，将 `action` 标为 **`UNKNOWN`** 并把本次 `Run` 置为 `failed`（在消息流中清晰输出中断的工具名与参数现场），由用户查看后发新消息决定跳过或重跑。

### 2. 本机并发与防重入

以下 SQLite 规则只约束本机。`runs.epoch` 用于识别旧 Worker。开启[跨端续聊](../03-glassbox-and-sync.md)后，收到的历史消息和远端 Run 状态仅供展示与后续上下文使用，不进入 `event_inbox`，也不作为本机崩溃恢复的待执行任务。原机失联时的“状态无法确认”是同步提示，不增加 Run 状态。

1. **接收事件时**，先做格式校验并写入事件表。提交成功后立即确认接收。Web/CLI 用本次提交的稳定 ID，定时器用到期批次，外部投递用来源的投递 ID。重试复用同一 `event_id`，返回已有记录，保留原接收时间和领取关系。深层检查留到执行期。针对当前 Run 的 `Steer` 走步间注入，`Abort` 走控制入口。
2. **领取事件时**，空闲 Worker 在同一个 SQLite 写事务中复查会话未暂停、没有待启动或执行中的 Run、候选事件仍未领取。按稳定的入队顺序取事件（同一时间戳也要保留写入顺序），可以合并同会话相邻的待处理用户消息，逐条保留原文和顺序。创建一个 Run，将这一批事件的 `run_id` 和 `claimed_at` 一起写入。若条件失效或写入不完整则整批回滚。事务提交后才开始执行。
3. **不同会话可并行**，Worker 数由 [M5](m5-scheduler-isolation.md) 限制。同会话串行，沿用 `runs.epoch` 防止旧 Worker 误写。暂停或容量不足时事件保持待领取。失败、中止或重启不会解除领取关系，也不会让同一事件自动再触发一个 Run。
4. **查询 Inbox 时**，按当前会话或本机全部会话读取事件，保留还没有 Run 的行。等待时长从 `created_at` 算到 `claimed_at`，尚未领取时算到当前时间。合并的多条事件分别计算等待时长，按 Run 统计执行次数、耗时和费用。未到期的计划只存在 `timers` 中。

### 3. 会话派生、项目归属与跨会话通信
- **线性消息流 + 原地绑定 + 统一 `Fork / Handoff`**：
  - V1 `messages` 采用线性 `seq` 历史（不建复杂树）；
  - 空闲的独立会话可原地设置 `project_id`，会话 ID 和已有消息保留。选择本机工作目录是另一项操作。
  - `Fork / Handoff` 新建会话并记录 `parent_session_id`。可用 `up_to_step` 选定分叉点，携带原文或 M3 摘要，指定目标 `project_id`。新会话可沿用目标项目的默认目录或另选 Worktree。分叉保留磁盘文件和 Git 状态。
- **跨会话通信 3 层边界**：
  1. **只读拉取（Pull）**：通过 M4 只读工具按需查看其他会话摘要（零副作用、不打断）；
  2. **受控父子委托（Spawn → Return）**：派发子 `Run`（记 `parent_run_id`，限制最大嵌套深度防无限套娃），子任务完工自动往父会话 `event_inbox` 写 `subtask_done` 唤醒父会话；
  3. **平级自由互推（Push）**：V1 默认不对 Agent 开放无约束跨会话互发消息（杜绝跨会话乒乓死循环与低权→高权越权注入）。

---

## 六、核心 Go 接口草案与推迟至编码期细项

```go
type LoopHook interface {
    BeforeStep(ctx context.Context, s *StepContext) error
    BeforeToolCall(ctx context.Context, act *Action) (PolicyDecision, error)
    AfterToolCall(ctx context.Context, act *Action, res *ToolResult) error
    BeforeRunEnd(ctx context.Context, run *Run, lastMsg *Message) (EndDecision, error)
}

type Store interface {
    // Project / Session / Run / Message / Action / InboxEvent 和本机目录绑定的存取与原子事务
    // V1 默认实现：SQLiteStore（modernc.org/sqlite + WAL + busy_timeout）
}
```

**推迟至编码期细化的低层实现项**：
- 项目、会话、执行记录和本机目录绑定的 SQLite DDL、索引与迁移脚本。
- Doom Loop 参数规范化哈希细节、具体步数/费用默认阈值；
- `Store` 事务接口方法签名颗粒度与错误包装。
