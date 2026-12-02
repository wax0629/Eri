# M5：Scheduler & Isolation（并发调度、事件总线与环境隔离）

> **状态**：对齐中（v0.1 · Round 1 已确认，**Round 2 Event Bus / SSE 与 Round 3 Worker 池 / 优雅退出 / Timers 待下次对齐**）  
> **更新日期**：2026-12-02  
> **关联文档**：[01-core-modules-draft.md](../01-core-modules-draft.md) | [02-interaction-and-scope.md](../02-interaction-and-scope.md) | [m2-agent-loop-state.md](m2-agent-loop-state.md) | [m4-tooling-mcp-policy.md](m4-tooling-mcp-policy.md)

---

## 一、执行环境与工作区隔离（Round 1 · 已确认）

### 1. 命令执行抽象（`Executor` 接口）
* M4 `bash` 工具底层命令执行统一收口在 M5 的 `Executor` 接口之后。
* **V1 默认实现**：`HostExecutor`（宿主机直接执行，对齐 M4 Pi 式极简默认体验）。
* **后续安全模式演进位**：预留 `DockerExecutor`（或 OS 沙箱执行器）实现同一接口，未来开启安全模式隔离 `bash` 越界时，M2 与 M4 签名零改动。

### 2. Git Worktree 按需工作区隔离（`WorkspaceIsolator`）
针对“通用底座不绑死 Git，但同一 Git 仓库多会话并行改代码容易互相覆盖”的现实需求，采用按需隔离策略：
* **普通非 Git 目录 / 未开启隔离的会话**：直接共用原工作区目录，不做无谓拷贝。
* **Git 仓库工作区**：新建会话时支持按需勾选/指定启用独立 Worktree 分支，由 M5 自动管理 `git worktree add`，实现同仓库多会话并行修改互不污染。
* **Worktree 存放路径（对齐 Codex 做法）**：
  * 默认集中存放在 `$ERI_HOME/worktrees/`（`$ERI_HOME` 默认为 `~/.eri`），避免污染原项目仓库与 `.gitignore`；
  * 允许用户通过 `--home` / `$ERI_HOME` 环境变量或配置项 `worktree_root` 自行挪至其他盘符（如 Windows D 盘避免 C 盘膨胀）；
  * 会话删除或归档时支持 `git worktree remove` + `git worktree prune` 清理回收。

---

## 二、Event Bus 与 SSE 推流（Round 2 · 待下次对齐）

> 已明确浏览器 HTTP/1.1 同域名 6 连接上限约束：单个 Web 标签页统一只维护 **1 条全局 SSE 长连接**（同时承接全局状态总览事件与当前聚焦会话增量流）。

**待下次拍板**：会话流式吐字途中切走再切回或按 F5 刷新时，采用哪种续接策略：
* **方案 1（建议）**：SQLite 存已完成步 + M5 内存为活跃 `Run` 缓存当前步半截流式快照与递增 `event_seq`，刷新/切回先 HTTP 拉快照再按 `after_seq` 续接（不丢字、不重字）。
* **方案 2（极简）**：Event Bus 仅做纯实时广播不缓存半截内容，刷新会丢当前步前半段，等该步跑完落盘再整体显示。

---

## 三、Worker 池、优雅关闭与 `timers` 定时表（Round 3 · 待下次对齐）

* Goroutine Worker 池并发上限配置与 M2「跨会话并行、同会话严格串行、`epoch` 租约」对接细节；
* `SIGINT` / `SIGTERM` 优雅关闭流程（停止接新活、取消/收尾活跃子进程、干净关闭 SQLite WAL）；
* `timers` 定时表（支撑未来一次性 `follow_up`、周期 `cron` 与 M3 零代码 Dreaming）在 V1 的落地深度。
