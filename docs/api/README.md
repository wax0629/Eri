# Eri HTTP / SSE API 通用契约

本目录维护随代码版本同步演进的 Eri 对外 HTTP / SSE 接口契约（架构基线见 Issue `#5 §2.3 M5 / §3.2`，工程规范见 Issue `#6 §2.1`）。本文定义全站通用 HTTP 约定、错误信封、游标分页、快照水位线头、单连接 SSE 总纲以及基础探针与能力接口；各资源路由细则按模块展开于 [projects.md](./projects.md)、[workspace.md](./workspace.md)、[git.md](./git.md)、[tasks.md](./tasks.md)、[sessions.md](./sessions.md)、[runs.md](./runs.md)、[models.md](./models.md)、[telemetry.md](./telemetry.md)、[knowledge.md](./knowledge.md) 与 [events.md](./events.md)。

---

## 1. 通用 HTTP 约定

| 维度 | 契约约定 |
| :--- | :--- |
| **路径前缀** | 业务与运行时 API 统一挂载在 `/api/*`；进程存活探针位于 `/healthz`（不属于 `/api/*`）。 |
| **编码与头** | 所有 JSON 响应均返回 `Content-Type: application/json; charset=utf-8`；对 `/api/*` 非安全方法（非 `GET`/`HEAD`/`OPTIONS`），若携带非空 `Content-Type`，其媒体类型必须为 `application/json`（拒绝 `text/plain`、`application/x-www-form-urlencoded`、`multipart/form-data` 等浏览器简单请求类型，不符返回 `415 unsupported_media_type`）；未传 `Content-Type` 的无体写请求或本机 CLI 请求放行。 |
| **跨站写防护** | 所有 `/api/*` 非安全方法前置执行跨站校验并附带水位线头：带 `Sec-Fetch-Site` 时仅放行 `same-origin` 与 `none`（兼容 `task dev` Vite 代理），其余值返回 `403 forbidden`；无 `Sec-Fetch-Site` 时，无 `Origin`（本机 CLI / `curl` / Go 客户端）放行，带 `Origin` 则解析 `http`/`https` URL 并要求其 `host` 严格等于 `Host` 请求头（不匹配或畸形返回 `403 forbidden`）。 |
| **生命周期门控** | 所有 `/api/*` 请求在进入路由与业务 handler 前统一校验 `Runtime` 活性；当 `Runtime` 为空或已关闭（含注入外部 Store 场景）时统一返回 `503 runtime_closed`。 |
| **时间格式** | 所有时间戳字段统一使用 **RFC 3339 UTC** 字符串（如 `2026-12-10T14:00:00Z`）。 |
| **请求体上限** | JSON 请求体硬上限 **`1 MiB`（`1,048,576` 字节）**；超限统一返回 `413 request_too_large`。 |
| **严格 JSON 解析** | 拒绝空请求体、非 UTF-8 字节、畸形 JSON、未声明的未知字段（`DisallowUnknownFields`）以及单请求体内的尾随非空白 token，一律返回 `400 invalid_input`。 |
| **`/api` 路由兜底** | 未匹配路由的 `/api` 与 `/api/*` 请求统一返回 JSON `404 not_found`（不返回纯文本 404）；路径匹配但方法不支持时返回 JSON `405 method_not_allowed` 并附带标准 `Allow` 响应头。 |

---

## 2. 统一错误信封与稳定错误码

所有 `/api/*` 失败响应（含路由 404/405 与解码/校验失败）均返回如下 JSON 信封（`details` 为可选对象，无附加结构化字段时省略）：

```json
{
  "error": {
    "code": "not_found",
    "message": "human-readable summary",
    "details": {}
  }
}
```

### 2.1 稳定业务错误码映射表

| 错误码 (`error.code`) | HTTP 状态 | 典型触发场景与域错误映射 |
| :--- | :---: | :--- |
| `invalid_input` | `400` | 查询/路径参数非法、空/畸形 JSON、未知字段、尾随 token、非法或过期分页 `marker`/`limit`；`store.ErrInvalidMarker`（`details.field = "marker"`）、`store.ErrInvalidInput`、`model.ErrInvalidModelConfig`、`model.ErrInvalidCredential`、`model.ErrInvalidEnvPlaceholder`、`model.ErrDiscoveryInvalidInput`、`model.ErrProviderInvalidInput`、`core.ErrInvalidConfig`、`core.ErrModelRequired`、`core.ErrUnsupportedWireAPI`、`core.ErrInvalidEventType`、`core.ErrInvalidEventPayload`、`workspace.ErrIsDirectory`、`workspace.ErrNotDirectory`、`workspace.ErrBinaryFile`、`workspace.ErrCommandInvalid`（**优先于 `workspace.ErrInvalidInput` 匹配**）、`workspace.ErrInvalidInput`、`workspace.ErrInvalidConfig`、`context.ErrInvalidInput`、`context.ErrInvalidConfig`、`telemetry.ErrInvalidInput`、`telemetry.ErrInvalidConfig`、`knowledge.ErrInvalidPath`、`knowledge.ErrNoProject`、`knowledge.ErrInvalidInput`、`knowledge.ErrInvalidConfig` |
| `forbidden` | `403` | 非安全请求未通过跨站来源校验（`Sec-Fetch-Site` 非 `same-origin`/`none`，或缺少 `Sec-Fetch-Site` 时 `Origin` 非法/与请求 `Host` 不一致）；工作区/Git Diff 路径逃逸：`workspace.ErrPathEscape`（`details.reason = "path_escape"`）；或宿主机目录访问/创建权限不足：`workspace.ErrPermissionDenied` |
| `not_found` | `404` | `/api/*` 路径不存在（含未注入 `WithWorkspace` / `WithGit` / `WithProcesses` / `WithContext` / `WithTelemetry` / `WithKnowledge` 时对应模块端点），或实体不存在：`workspace.ErrBindingNotFound`、`workspace.ErrTaskNotFound`（**均优先于 `store.ErrNotFound` 匹配**）、`workspace.ErrFileNotFound`、`store.ErrNotFound`、`model.ErrProviderNotFound`、`model.ErrModelNotFound`、`model.ErrAuthNotFound`、`model.ErrDiscoveryNotFound`、`telemetry.ErrNotFound`、`knowledge.ErrNotFound` |
| `method_not_allowed` | `405` | 路径存在但 HTTP Method 不受支持（同时返回 `Allow` 响应头） |
| `conflict` | `409` | 唯一约束/乐观锁版本冲突、未收齐步骤 Fork、歧义模型名、发现期间配置变更、会话已有专用工作区、目录或文件已存在或工作区/记忆文件并发与编辑冲突：`store.ErrConflict`、`store.ErrIncompleteStep`、`model.ErrAmbiguousModel`、`model.ErrProviderModified`、`workspace.ErrSessionHasDedicatedWorkspace`、`workspace.ErrVersionConflict`、`workspace.ErrAlreadyExists`、`workspace.ErrEditTargetNotFound`、`workspace.ErrEditTargetAmbiguous`、`knowledge.ErrAlreadyExists`、`knowledge.ErrVersionConflict`（附 `details: {current_version, current_content, conflict_draft_path?}`）、`knowledge.ErrEditTargetNotFound`、`knowledge.ErrEditTargetAmbiguous` |
| `stale_epoch` | `409` | Run/Step 写入被单调租约 `epoch` 围栏拒绝：`store.ErrStaleEpoch`（**优先于 `store.ErrConflict` 匹配**） |
| `invalid_transition` | `409` | 非法 Run 或 Action 状态转移：`store.ErrInvalidTransition` |
| `worktree_dirty` | `409` | 托管 Git Worktree 存在未提交或未跟踪改动，未传 `?force=true` 拒绝删除：`workspace.ErrWorktreeDirty` |
| `worktree_exists` | `409` | 请求创建的托管 Worktree 分支或目录已存在：`workspace.ErrWorktreeExists` |
| `task_not_running` | `409` | 对已结束的后台任务执行仅限运行中的操作（如写入 stdin）：`workspace.ErrTaskNotRunning` |
| `request_too_large` | `413` | 请求体超过 `1 MiB` 限制（`details.max_bytes` 标明上限字节数） |
| `unsupported_media_type` | `415` | 非安全请求携带非空 `Content-Type` 且媒体类型不是 `application/json`（如 `text/plain`、`application/x-www-form-urlencoded`、`multipart/form-data`） |
| `auth_not_configured` | `422` | 本地 Provider 凭据为空、未配置 AuthStore 或引用的 `${ENV_VAR}` 未设置：`core.ErrAuthStoreRequired`、`model.ErrAuthNotConfigured`、`model.ErrMissingEnvVar` |
| `context_exhausted` | `422` | 两级压缩无净收益或压缩后仍超过模型硬输入上限，触发熔断（引导 `/handoff`、`/fork` 或切换大窗模型）：`core.ErrContextExhausted` |
| `secret_detected` | `422` | 记忆写入内容命中高置信度密钥正则或已配置 Provider 真实明文密钥（`details.rule` 仅返回规则名，绝不回显明文）：`knowledge.ErrSecretDetected` |
| `workspace_unbound` | `422` | 项目或会话尚未绑定本机工作区目录：`workspace.ErrWorkspaceUnbound` |
| `dedicated_workspace_missing` | `422` | 会话专用目录/Worktree 在本机磁盘缺失或不可访问（严禁回退至项目目录、草稿目录或 CWD，`#5 §3.2 #3` / `#148`）：`workspace.ErrDedicatedWorkspaceMissing`（**优先于 `workspace.ErrWorkspaceMissing` 匹配**） |
| `workspace_missing` | `422` | 已绑定的本机工作区目录在磁盘缺失或不可访问：`workspace.ErrWorkspaceMissing` |
| `file_too_large` | `422` | 工作区目标文件超过读写字节上限：`workspace.ErrFileTooLarge`（**优先于 `workspace.ErrInvalidInput` 匹配**） |
| `not_git_repo` | `422` | 工作区目录不是可用的 Git 仓库（或尚无有效提交无法创建 Worktree）：`workspace.ErrNotGitRepo` |
| `worktree_not_managed` | `422` | 会话无专用目录或当前目录不是位于 `<ERI_HOME>/worktrees/<session_id>/` 下的托管 Git Worktree：`workspace.ErrWorktreeNotManaged` |
| `rate_limited` | `429` | 上游模型供应商限流（HTTP 429）：`model.ErrDiscoveryRateLimited`、`model.ErrProviderRateLimited` |
| `upstream_error` | `502` | 上游供应商鉴权失败、非 2xx 错误、网络/超时/流中断、响应畸形或交接摘要被截断/空返回：`model.ErrDiscoveryAuth`、`model.ErrProviderAuth`（不与本地 `401` 混淆）、`model.ErrDiscoveryUpstream`、`model.ErrProviderUpstream`、`model.ErrProviderBadRequest`、`model.ErrProviderTimeout`、`model.ErrDiscoveryNetwork`、`model.ErrProviderNetwork`、`model.ErrDiscoveryInvalidResponse`、`model.ErrStreamIdleTimeout`、`model.ErrProviderStream`、`core.ErrStreamClosedBeforeDone`、`core.ErrStreamError`、`model.ErrProviderCanceled` |
| `git_unavailable` | `503` | 宿主机缺少或无法启动 `git` 可执行程序：`workspace.ErrGitUnavailable` |
| `runtime_closed` | `503` | Runtime、EventBus、ProcessManager、Telemetry Recorder 或 SQLite Store 已关闭/正在停机：`core.ErrRuntimeClosed`、`core.ErrEventBusClosed`、`store.ErrClosed`、`workspace.ErrProcessManagerClosed`、`telemetry.ErrRecorderClosed` |
| `internal_error` | `500` | 未分类内部错误，固定返回安全消息 `"internal server error"` |

### 2.2 映射优先级与安全脱敏底线
* **错误优先级**：`store.ErrStaleEpoch` 内部包装了 `store.ErrConflict`，服务端按 `stale_epoch` → `conflict` 顺序匹配；`store.ErrInvalidMarker` 内部包装了 `store.ErrInvalidInput`，优先补充 `details.field = "marker"` 后返回 `400 invalid_input`；本地凭据错误（`ErrAuthNotConfigured` / `ErrMissingEnvVar` / `ErrInvalidCredential`）优先于上游 `ErrDiscoveryAuth` 匹配，避免将本地未配置误报为上游 502；工作区与任务错误按 `workspace.ErrDedicatedWorkspaceMissing` → `workspace.ErrWorkspaceMissing`、`workspace.ErrBindingNotFound` / `workspace.ErrTaskNotFound` → `store.ErrNotFound`、`workspace.ErrFileTooLarge` / `workspace.ErrCommandInvalid` → `workspace.ErrInvalidInput` 顺序匹配。
* **零凭据与零内部细节泄露**：映射后的 `error.message` 均为受控安全文本，绝不回显明文 API Key / Token、原始 SQLite 约束文本、本机文件路径或堆栈帧。

---

## 3. 游标分页约定（`marker + limit`）

所有分页列表接口采用统一的键游标协议：

### 3.1 查询参数
* `marker`（可选字符串）：上一页响应中 `next_marker` 返回的稳定游标（**独占语义**：返回严格位于该游标之后的记录）。不传或传空串表示从首页开始；重复传入同名 `marker` 参数返回 `400 invalid_input`。
* `limit`（可选整数）：单页最大条数，默认 **`50`**，允许范围 **`1..200`**。非整数、`<= 0`、`> 200` 或重复传参一律返回 `400 invalid_input`。

### 3.2 响应格式与边界规则

```json
{
  "items": [],
  "next_marker": "",
  "has_more": false
}
```

* `items` **永不为 `null`**，空结果集固定序列化为 `[]`。
* 存在下一页时，`has_more` 为 `true`，`next_marker` 为本页最后一条记录的稳定游标；已到末页时，`has_more` 为 `false`，`next_marker` 为 `""`。
* **不存在或过期的 `marker`**：若 `marker` 在当前列表快照中找不到（例如拼写非法或对应条目已被删除），服务端明确返回 **`400 invalid_input`**（`details.field = "marker"`），调用方应清空 `marker` 从首页重新拉取。

---

## 4. 快照水位线响应头 `X-Eri-Event-Instance` 与 `X-Eri-Snapshot-Seq`

所有 `/api/*` 响应（含正常响应、错误响应与 SSE 建连响应头）均通过单次原子 `EventBus.SnapshotCursor()` 采样并附带一对水位线头：

```http
X-Eri-Event-Instance: eb_9f3a1c2d4e5f6a7b
X-Eri-Snapshot-Seq: 42
```

* **前置采样不变量**：HTTP 中间件在进入具体业务 handler、读取 SQLite 或内存注册表**之前**原子采样 `(instance_id, seq)`（尚无事件发布时 `X-Eri-Snapshot-Seq` 为 `"0"`，`X-Eri-Event-Instance` 为当前进程的启动实例 ID，独立于 Run 的 `epoch`）。
* **前端无损接续闭环**：
  1. 客户端先请求 HTTP 快照接口（如会话列表、消息历史），记录响应头中的 `X-Eri-Event-Instance`（记为 `I`）与 `X-Eri-Snapshot-Seq`（记为 `S`）；
  2. 客户端再携带 `after_seq=S&instance_id=I` 连接 `GET /api/events?after_seq=S&instance_id=I`；
  3. 在同一 `EventBus` 实例生命周期且环形缓冲未淘汰时，即使快照读库期间有并发写入产生序号 `S+1`，SSE 也会从 `S+1` 起完整补发；客户端按实体 ID / `seq` 幂等合并即可保证不漏事件、不重卡片；
  4. **跨重启 100% 服务端兜底**：一旦服务重启，新实例会生成全新的 `X-Eri-Event-Instance`；即使新实例的 `seq` 已经反超旧客户端的 `S`，服务端发现 `instance_id` 不匹配（或带 `after_seq` 却缺少 `instance_id`）也会无条件返回 `resync_required (server_restarted)` 强制重拉快照。

---

## 5. 单连接全局 SSE 总纲（`GET /api/events`）

Web 工作台每个页面仅维护 **1 条**全局 SSE 长连接（端点细节、心跳与示例见后续 `docs/api/events.md`）：

* **续接与过滤参数（`Last-Event-ID` 优先铁律）**：
  * 每条领域事件 SSE 帧的 `id:` 字段固定输出复合游标 `<instance_id>:<seq>`（如 `id: eb_9f3a1c2d4e5f6a7b:42`）；
  * 建连接受标准 `Last-Event-ID` 请求头（`<instance_id>:<seq>`）或查询参数 `after_seq` + `instance_id`（均省略时仅接收建连后的实时新事件）；
  * **优先级**：当浏览器 `EventSource` 自动重连同时携带旧 URL 的 `?after_seq=` 与更新的 `Last-Event-ID` 请求头时，服务端**严格以 `Last-Event-ID` 优先**；格式畸形返回 `400 invalid_input`，实例号缺失或不匹配返回 `resync_required (server_restarted)`。
  * `session_id`（可选查询参数）：仅下发匹配该会话的领域事件；游标有效性（是否淘汰/重启）始终对照全局事件序列号与实例标识判定。
* **标准事件信封**（与 `pkg/core/events.go` `Event` 严格 1:1 对齐）：
  ```json
  {
    "instance_id": "eb_9f3a1c2d4e5f6a7b",
    "seq": 12,
    "type": "message.appended",
    "timestamp": "2026-12-10T14:00:00Z",
    "session_id": "sess_01...",
    "run_id": "run_01...",
    "step_no": 1,
    "data": {}
  }
  ```
  * `instance_id`：当前服务端 `EventBus` 启动实例标识；
  * `seq`：领域事件从 `1` 起严格单调递增；带外控制帧 `resync_required` 固定为 `0`（不输出 SSE `id:`）；
  * `type`：支持 9 种类型：`session.updated`、`inbox.updated`、`run.started`、`run.step.started`、`run.stream`（携带 `stream`）、`message.appended`、`action.updated`、`run.finished`、`resync_required`（携带 `resync`）；
  * 可选字段：`session_id`、`run_id`、`step_no`（1-based，非步骤事件省略）、`stream`、`resync`、`data`。
* **`resync_required` 重同步协议与半句文本边界**：当请求的游标已被内存环形缓冲挤出（`cursor_evicted`）、`instance_id` 缺失/不匹配或 `after_seq > latest_seq`（`server_restarted`），或订阅者消费过慢触发有界队列保护（`slow_consumer`）时，服务端下发 `seq: 0` 的 `resync_required` 帧并关闭该流：
  ```json
  {
    "instance_id": "eb_new9876543210ab",
    "seq": 0,
    "type": "resync_required",
    "timestamp": "2026-12-10T14:00:05Z",
    "resync": {
      "reason": "server_restarted",
      "requested_after_seq": 2,
      "latest_seq": 3,
      "oldest_buffered_seq": 1,
      "expected_instance_id": "eb_old1234567890ab",
      "current_instance_id": "eb_new9876543210ab"
    }
  }
  ```
  客户端收到后必须重新执行「HTTP 快照 + 记录 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` + 重新建立 SSE」。P0 HTTP 快照只返回 SQLite 已落盘的确定消息与 Run 状态（不在服务端内存维护未落盘半句流式文本切片）；常规短断线走环形缓冲无损补发 `run.stream`，触发 `resync_required` 时前端展示已落盘消息与 `running` 状态并等待本步落盘收敛。

---

## 6. 基础探针与运行时能力端点

### 6.1 `GET /healthz`
进程存活与运行目录探针（位于 `/api/*` 之外，**不附带** `X-Eri-Snapshot-Seq`；与 `web/src/api/client.ts` `RuntimeHealth` 1:1 对齐）。

* **成功响应 (`200 OK`)**：
  ```json
  {
    "status": "ok",
    "home_dir": "/path/to/eri-home"
  }
  ```
  * `status` (`string`)：服务健康时固定为 `"ok"`。
  * `home_dir` (`string`)：当前 Runtime 解析生效的数据目录路径。

### 6.2 `GET /api/capabilities`
返回当前实例启用的后端 `Runtime Modules`、可用 `Pack` 清单及内置前端状态（附带 `X-Eri-Snapshot-Seq`；与 `web/src/api/client.ts` `RuntimeCapabilities` 1:1 对齐）。

* **成功响应 (`200 OK`)**：
  ```http
  HTTP/1.1 200 OK
  Content-Type: application/json; charset=utf-8
  X-Eri-Event-Instance: eb_9f3a1c2d4e5f6a7b
  X-Eri-Snapshot-Seq: 0
  ```
  ```json
  {
    "version": "0.0.0-dev",
    "webui_embedded": false,
    "modules": ["core", "pkg/modules/context", "pkg/modules/knowledge", "pkg/modules/reliability", "pkg/modules/telemetry", "pkg/modules/web", "pkg/modules/workspace"],
    "packs": []
  }
  ```
  * `version` (`string`)：运行时版本号。
  * `webui_embedded` (`boolean`)：是否以 `-tags embedweb` 打包内置 Web 工作台。
  * `modules` (`string[]`)：当前已装配的后端模块名列表（按字典序排列，至少包含 `"core"`；标准 `eri serve` 默认包含 `"core"`、`"pkg/modules/context"`、`"pkg/modules/knowledge"`、`"pkg/modules/reliability"`、`"pkg/modules/telemetry"`、`"pkg/modules/web"` 与 `"pkg/modules/workspace"`）。
  * `packs` (`string[]`)：当前已装配的扩展 Pack 列表（无扩展时为 `[]`，永不为 `null`）。
