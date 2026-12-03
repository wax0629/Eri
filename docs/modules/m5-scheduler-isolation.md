# M5：Scheduler, Event Bus & Isolation（并发调度、事件总线、定时触发与环境隔离）

> **状态**：设计已对齐（v1.0 · 低层编码细节推迟至实现期细化）  
> **更新日期**：2026-12-03  
> **关联文档**：[01-core-modules-draft.md](../01-core-modules-draft.md) | [02-interaction-and-scope.md](../02-interaction-and-scope.md) | [m2-agent-loop-state.md](m2-agent-loop-state.md) | [m3-context-skill-memory.md](m3-context-skill-memory.md) | [m4-tooling-mcp-policy.md](m4-tooling-mcp-policy.md)

---

## 一、执行环境与工作区隔离（Isolation）

### 1. 命令执行抽象（`Executor` 接口）
* M4 `bash` 工具底层命令执行统一收口在 M5 的 `Executor` 接口之后，与上层工具注册、主循环完全解耦。
* **V1 默认实现**：`HostExecutor`（宿主机直接执行，对齐 M4 Pi 式极简默认体验，支持进程组回收）。
* **后续安全模式演进位**：预留 `DockerExecutor`（或 OS 沙箱执行器）实现同一接口；未来开启严格安全模式防止 `bash` 越界时，M2 与 M4 签名零改动。

### 2. Git Worktree 按需工作区隔离（`WorkspaceIsolator`）
针对“通用底座不绑死 Git，但同一 Git 仓库多会话并行改代码容易互相覆盖”的现实需求，采用按需隔离策略：
* **普通非 Git 目录 / 未开启隔离的会话**：直接共用原工作区目录，不做无谓拷贝。
* **Git 仓库工作区**：新建会话时支持按需勾选/指定启用独立 Worktree 分支，由 M5 自动管理 `git worktree add`，实现同仓库多会话并行修改互不污染。
* **Worktree 存放路径（对齐 Codex 做法）**：
  * 默认集中存放在 `$ERI_HOME/worktrees/`（`$ERI_HOME` 默认为 `~/.eri`），避免污染原项目仓库与 `.gitignore`；
  * 允许用户通过 `--home` / `$ERI_HOME` 环境变量或配置项 `worktree_root` 自行挪至其他盘符（如 Windows D 盘避免 C 盘膨胀）；
  * 会话删除或归档时支持 `git worktree remove` + `git worktree prune` 清理回收。

---

## 二、Event Bus 与 SSE 流式推送

### 1. 单标签页单全局 SSE 长连接
* 严格遵循浏览器 HTTP/1.1 同域名 6 连接上限约束：单个 Web 控制台标签页统一只维护 **1 条全局 SSE 长连接**（如 `GET /api/events`），同时承接：
  * 全局状态总览事件（各会话运行态变更、新增/结束 Run）；
  * Inbox 更新通知（事件入库、领取、等待条件或关联 Run 状态变化）。
  * 当前聚焦会话的流式增量事件（Token/Thinking 增量、工具起止与输出预览、步骤完成落盘）。

**Inbox 复用全局 SSE**，收到通知后刷新受影响的列表与待领取数。持久化变更在事务提交后通知。初次打开、切换范围或断线重连时，订阅后重新查询 [M2 事件和 Run](m2-agent-loop-state.md)，包括尚无 Run 的事件。全局通知只需携带定位信息，详情按需读取。无需另建事件日志或额外连接。等待原因和当前 Worker 来自调度器当下的可用信息，Worker 编号仅在本机运行期间展示。

### 2. 刷新 / 切会话无缝续接：半截快照 + `after_seq`（方案 1）
对于流式文本，SQLite 在步骤完成后保存正文。M5 在内存中为每个活跃 `Run` 维护极轻量的**当前步运行态缓冲**（该步落盘或 Run 结束后立刻释放）：
* **缓冲内容**：当前正在生成的半截流式快照（当前步已拼出的文本/Thinking/活跃工具状态）+ 严格递增的事件流水号 **`event_seq`** + 当前步近期事件的内存环形切片。
* **两步无缝接力**（用户按 F5 刷新或切走再切回时）：
  1. **HTTP 拉快照**：前端请求会话快照接口，后端一次性返回「SQLite 完整历史 + 内存当前步半截草稿 + `current_seq`」；
  2. **SSE 按 `after_seq` 追赶**：前端携带 `after_seq = current_seq` 建连/订阅，M5 先将内存切片中 `seq > after_seq` 的空档增量瞬间补发，再无缝切入实时推流——**既不丢字，也不重字**。

### 3. 慢消费者保护（防拖垮内核）
* Event Bus 为每个 SSE 订阅者分配独立的**有界缓冲通道**，采用**非阻塞投递**（`select { case ch <- evt: default: ... }`）。
* 即使某个浏览器标签页休眠或网络卡死消费不过来，也**绝不阻塞 Agent Loop 或 Worker 池**；通道打满时主动断开该慢连接（或下发重同步信号），由前端通过上述“HTTP 快照 + `after_seq`”自动追平。

---

## 三、并发调度、事件驱动、优雅关闭与 `timers` 定时表

### 1. 统一入口管线与事件驱动调度
需要唤醒会话的外部与内部触发源统一调用 `Enqueue(event)`。事件写入 M2 的 `event_inbox` 表后，唤醒 M5 调度器。

```text
Web 控制台发消息 (HTTP POST) ──┐
CLI 提交任务 ──────────────────┤
未来 IM Adapter (Webhook / WS) ┼──▶ [ event_inbox ] ──(notifyCh 非阻塞拍醒)──▶ M5 Scheduler ──▶ M2 Run
M5 Timers 定时扫描器 ──────────┤      (去重 + 落盘)
子任务结束回传 ────────────────┘
```

* **有界 Goroutine Worker 池**支持配置最大并发执行数（如默认 `max_concurrent_runs = 4`），并发测试可按负载调整。
* **零空转唤醒**：写入 `event_inbox` 后向容量为 1 的 `notifyCh`（`chan struct{}`）做非阻塞发送，毫秒级唤醒调度循环；另配低频兜底 ticker（如每 5s 扫一次）防极端漏唤醒。
* **严格兑现 M2 并发铁律**：
  * 跨会话并行（上限受 Worker 池约束，不限制总会话数）；
  * 同会话串行。已有 `queued` 或 `running` 的 Run 时，先处理该 Run，后续事件留在 Inbox。暂停时停止领取。领取事务及连发合并规则见 [M2](m2-agent-loop-state.md)。
  * 每次 `Run` 绑定独立 `context.WithCancel` 与单调递增 `runs.epoch` 租约。

### 2. 优雅关闭（Graceful Shutdown：`SIGINT` / `SIGTERM`）
收到停机信号时按 4 步有序收尾，杜绝数据库损坏与孤儿进程残留：
1. **停入口**：停止 HTTP 服务器接收新请求，调度器停止从 `event_inbox` 领新任务；
2. **收活跃任务与子进程**：取消所有活跃 `Run` 的 `ctx`，按进程组干净回收正在运行的 `bash` 子进程，并留短宽限期（如默认 5–10 秒）等待步级收尾落盘；
3. **停外部挂载**：依次关闭本地 MCP 子进程池与所有 SSE 连接；
4. **关数据库**：干净关闭 SQLite WAL 连接，确保数据完整性。

### 3. V1 极简 `timers` 定时表（选项 A · 后端落地，前端暂不画管理页）
为让 M3 的 **零代码自动 Dreaming 记忆整理** 与定时自动化在 V1 即可端到端跑通，M5 在 SQLite 中单独维护 1 张极简 **`timers`** 表，与 `event_inbox` 物理分离：

* **`timers` 表核心字段草案**：
  * `id`、`session_id`（目标会话或维护会话）、`kind`（`once` 一次性 | `cron` 周期）、`expr`（触发时间点或标准 Cron 表达式）、`payload_json`（待投递指令/参数）、`tool_profile`（如 `dream` / `full`）、`next_fire_at`、`last_fired_at`、`enabled`（bool）、`created_at`。
* **极简扫描循环**：M5 维护一个轻量 Go 定时扫描器（如每 10–30s 查一次 `enabled = 1 AND next_fire_at <= now`），到点后仅向 M2 `event_inbox` 投递一条带确定性幂等键（`timer:<id>:<fire_slot>`）的就绪事件，并推进 `next_fire_at`（`once` 类置为禁用）——**定时器绝不直接执行 Agent 逻辑**。
* **V1 交互范围**：前端 V1 **暂不开发**定时任务管理页面（避免表单/Cron 编辑器工作量），通过配置文件与极简 CLI（如 `eri timer list/add/rm`）管理；后端契约完备，后续加前端面板零改造。

---

## 四、核心 Go 接口草案

```go
type ExecSpec struct {
    WorkDir string
    Command string
    Env     []string
    Timeout time.Duration
}

// Executor 屏蔽宿主机与容器/沙箱执行差异（V1 默认 HostExecutor）
type Executor interface {
    Run(ctx context.Context, spec ExecSpec) (*ExecResult, error)
}

// WorkspaceIsolator 按需管理工作区隔离（普通目录直通 / Git Worktree 按需派生）
type WorkspaceIsolator interface {
    Prepare(ctx context.Context, workspacePath string, sessionID string, isolate bool) (workDir string, err error)
    Cleanup(ctx context.Context, sessionID string) error
}

// EventBus 负责活跃步缓冲、单 SSE 广播与慢消费者隔离
type EventBus interface {
    Publish(evt StreamEvent)
    Snapshot(sessionID string) (*SessionLiveSnapshot, error)
    Subscribe(ctx context.Context, afterSeq map[string]int64) (<-chan StreamEvent, error)
}
```

---

## 五、模块契约与推迟至实现期的低层细节

* **↔ M2（Agent Loop）**：M5 消费 `event_inbox` 驱动 M2 `Run` 执行，负责并发度、取消信号与同会话串行领活；M2 每产生增量或步状态变化即调用 M5 `EventBus.Publish`。
* **→ M3（Context & Skill）**：M5 `timers` 按计划向 `event_inbox` 投递事件，零侵入驱动 M3 的定时 `dream/SKILL.md` 记忆整理。
* **← M4（Tooling & MCP）**：M4 `bash` 工具委托 M5 `Executor` 执行命令；优雅关闭时 M5 联动回收 M4 MCP 子进程。
* **→ M6（Telemetry）** 上报 Worker 队列等待耗时、并发度、SSE 推送延迟、慢消费断连次数与定时触发事件，供日常排查和并发测试使用。

**推迟至编码期细化的低层实现项**：
* `HostExecutor` 在 macOS/Linux（`Setpgid` 进程组）与 Windows（Job Object）下的子进程树强杀细节；
* SSE 心跳保活间隔（keep-alive comment）与前端 `EventSource` 重连退避参数；
* `timers` 的 Cron 表达式解析库选型与系统休眠/离线错过触发窗口（misfire）时的补触发上限策略（防止电脑合盖三天后瞬间连发 72 次）。
