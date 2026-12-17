# Background Tasks HTTP API 契约

本文定义本机后台命令进程（由标准 `bash` 工具超时自动转后台或显式 `daemon: true` 启动）的列表查询、状态详情、增量输出读取、标准输入写入、主动停止与生命周期回收的 HTTP 接口契约（架构基线见 Issue `#5 §2.3 M5`）。通用 HTTP 头、跨站写防护、严格 JSON 解析（`1 MiB` 上限与拒绝未知字段）、统一错误信封、生命周期门控与 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` 快照水位线头均遵循 [README.md](./README.md)。

> **进程组生命周期与归属回收（`#5 §2.3 M5`）**：
> - **普通后台任务（`daemon: false`）**：超出 `foreground_timeout_ms` 自动转后台，可通过本组 API 或 `task` 工具持续观察与交互；当所属 Run 被 **Abort** 终止时，宿主自动调用 `ReapRunNonDaemons` 回收该 Run 名下所有未交付的非 daemon 进程组；
> - **常驻服务（`daemon: true`）**：可跨 Run 完成与 Run Abort 持续存活（例如本地开发/预览服务），切换会话或关闭浏览器页面不会终止进程；
> - **会话归档 / 删除回收**：当 `PATCH /api/sessions/{session_id}` 将会话归档（`archived: true`）成功落库后（或 `DELETE /api/sessions/{session_id}` 删除会话后），服务端按会话归属调用 `ReapSession` 回收该会话下**全部**运行中进程组（含 `daemon: true`）；
> - **服务停机回收**：`Runtime.Shutdown` Step 2 通过 `WithSubprocessReaper` 调用 `ProcessManager.Close` 优雅终止并强制清理全部残留进程组（含子孙进程与 `daemon: true`），严禁产生孤儿进程。
>
> **能力挂载与向后兼容**：标准 `eri serve` 默认装配 `server.WithProcesses(pm)`。当嵌入式宿主未注入 `WithProcesses` 时，以下路由不会挂载，对应请求统一走 `/api/*` 兜底返回 JSON `404 not_found`。

---

## 1. 端点总览

| 方法与路径 | 说明 | 成功状态码 |
| :--- | :--- | :---: |
| `GET /api/sessions/{session_id}/tasks` | 列出指定会话下的后台任务（默认仅运行中，传 `?include_finished=true` 包含已结束任务） | `200 OK` |
| `GET /api/tasks/{task_id}` | 查询单个后台任务的最新快照 | `200 OK` |
| `GET /api/tasks/{task_id}/output` | 按字节游标增量读取任务合并后的 stdout/stderr 输出（UTF-8 边界安全） | `200 OK` |
| `POST /api/tasks/{task_id}/input` | 向运行中任务的标准输入（stdin）写入文本数据 | `200 OK` |
| `POST /api/tasks/{task_id}/stop` | 优雅终止任务所属整个进程组并标记为 `stopped`（对已结束任务幂等） | `200 OK` |

---

## 2. 核心 DTO（全 `snake_case`）

### 2.1 `TaskSnapshot` 与 `SessionTasks`

```json
{
  "session_id": "sess_019453c2a1b2c3d4e5f60708",
  "tasks": [
    {
      "task_id": "tsk_019453c2a1b2c3d4e5f60708",
      "kind": "bash",
      "session_id": "sess_019453c2a1b2c3d4e5f60708",
      "run_id": "run_019453c2a1b2c3d4e5f60708",
      "action_id": "act_019453c2a1b2c3d4e5f60708",
      "command": "go test ./...",
      "cwd": "/abs/path/to/worktree",
      "status": "running",
      "daemon": false,
      "pid": 42190,
      "output_bytes": 1024,
      "duration_ms": 1520,
      "started_at": "2026-12-17T10:00:00Z"
    }
  ]
}
```

| 字段 | 类型 | 约束与说明 |
| :--- | :--- | :--- |
| `task_id` | `string` | 任务唯一标识（前缀 `tsk_`）。 |
| `kind` | `string` | 任务类型，当前为 `"bash"`。 |
| `session_id` | `string` | 归属会话 ID。 |
| `run_id` | `string` | 启动该任务的 Run ID（可选）。 |
| `action_id` | `string` | 启动该任务的 Action ID（可选）。 |
| `command` | `string` | 执行的原始命令字符串。 |
| `cwd` | `string` | 实际启动进程的工作目录绝对路径。 |
| `status` | `string` | 生命周期状态：`"running"`、`"exited"`、`"failed"`、`"stopped"` 或 `"timed_out"`。 |
| `daemon` | `boolean` | 是否为跨 Run 存活的常驻服务进程。 |
| `pid` | `int` | 进程组主进程 PID（可选）。 |
| `exit_code` | `int \| null` | 进程退出码；运行中或无法获取退出码时省略。 |
| `output_bytes` | `int64` | 累计捕获的逻辑输出总字节数（单调递增，不受环形缓冲淘汰回退影响）。 |
| `duration_ms` | `int64` | 运行耗时毫秒数（运行中实时计算，终态冻结）。 |
| `started_at` | `string` | 启动时间（RFC 3339 UTC）。 |
| `finished_at` | `string` | 结束时间（RFC 3339 UTC；运行中省略）。 |
| `error` | `string` | 失败/超时时的错误说明（可选）。 |

`SessionTasks` 响应中的 `tasks` 数组按创建顺序稳定排列，**永不为 `null`**（空集为 `[]`）。

### 2.2 `TaskOutput`

```json
{
  "task_id": "tsk_019453c2a1b2c3d4e5f60708",
  "status": "running",
  "output": "PASS\nok  \tdemo\t0.012s\n",
  "offset": 0,
  "next_offset": 21,
  "total_bytes": 21,
  "eof": false,
  "truncated": false
}
```

| 字段 | 类型 | 约束与说明 |
| :--- | :--- | :--- |
| `task_id` | `string` | 目标任务 ID。 |
| `status` | `string` | 读取时刻的任务状态。 |
| `output` | `string` | 本次返回的合并 stdout/stderr 文本切片（UTF-8 字符边界安全，不会截断多字节字符）。 |
| `offset` | `int64` | 本次实际返回切片的 0-based 起始逻辑字节偏移（若请求偏移早于环形缓冲淘汰水位，自动前进至当前可保留起点并置 `truncated: true`）。 |
| `next_offset` | `int64` | 下次增量拉取应传入的 `offset`（`offset + len(output)`）。 |
| `total_bytes` | `int64` | 任务迄今累计逻辑输出总字节数。 |
| `eof` | `boolean` | 任务已达终态且 `next_offset >= total_bytes` 时为 `true`。 |
| `truncated` | `boolean` | 存在尚未读取的后续缓冲数据，或请求偏移早于环形缓冲（默认 `4 MiB`）淘汰水位时为 `true`。 |

### 2.3 `TaskInputResponse`

```json
{
  "task_id": "tsk_019453c2a1b2c3d4e5f60708",
  "status": "running",
  "bytes_written": 6
}
```

---

## 3. 接口细则

### 3.1 `GET /api/sessions/{session_id}/tasks` — 列出指定会话任务

* **查询参数**：
  * `include_finished`（可选 `bool`，`"true"` / `"false"`，默认 `false`）：为 `false` 时仅返回 `status == "running"` 的活跃任务；为 `true` 时同时返回内存保留窗口内的已结束任务（默认保留最近 `256` 条）。
* **成功响应 (`200 OK`)**：返回 `SessionTasks`。
* **典型错误**：
  * `400 invalid_input`：`session_id` 或 `include_finished` 非法/重复；
  * `404 not_found`：会话不存在；
  * `503 runtime_closed`：Runtime 或 ProcessManager 已关闭。

### 3.2 `GET /api/tasks/{task_id}` — 查询单个任务快照

* **成功响应 (`200 OK`)**：返回 `TaskSnapshot`。
* **典型错误**：`400 invalid_input`、`404 not_found`（任务不存在或已淘汰）、`503 runtime_closed`。

### 3.3 `GET /api/tasks/{task_id}/output` — 增量读取任务输出

* **查询参数**：
  * `offset`（可选 `int64`，`>= 0`，默认 `0`）：0-based 逻辑字节偏移。
  * `limit_bytes`（可选 `int`，范围 `1..1048576`，默认使用 `ProcessManager` 默认值 `65536` 字节）：单次返回目标最大字节数（当目标上限小于下一个完整多字节 UTF-8 字符时，至少前进 1 个完整字符以保证游标前进）。
* **成功响应 (`200 OK`)**：返回 `TaskOutput`。
* **典型错误**：`400 invalid_input`（参数越界/非整数/重复）、`404 not_found`、`503 runtime_closed`。

### 3.4 `POST /api/tasks/{task_id}/input` — 向运行中任务写入 stdin

* **请求体（严格 JSON Object）**：
  ```json
  {
    "data": "yes",
    "append_newline": true
  }
  ```
  * `data`（`string`，**必填**，不可为 `null`）：待写入文本。
  * `append_newline`（可选 `boolean`，默认 `true`，不可为 `null`）：为 `true` 且 `data` 不以 `\n` 结尾时自动补齐 `\n`。当 `append_newline == false` 且 `data == ""` 时返回 `400 invalid_input`。
* **成功响应 (`200 OK`)**：返回 `TaskInputResponse`。
* **典型错误**：
  * `400 invalid_input`：字段缺失、`null`、未知字段、空写入；
  * `404 not_found`：任务不存在；
  * `409 task_not_running`：任务已结束或 stdin 管道已关闭；
  * `413 request_too_large` / `415 unsupported_media_type` / `403 forbidden`；
  * `503 runtime_closed`。

### 3.5 `POST /api/tasks/{task_id}/stop` — 停止后台任务

* **请求体**：允许空体或空对象 `{}`（拒绝未知字段与畸形 JSON）。
* **成功响应 (`200 OK`)**：返回停止后的 `TaskSnapshot`（对已处于终态的任务幂等返回其当前终态快照）。
* **典型错误**：`400 invalid_input`、`404 not_found`、`503 runtime_closed`。

---

## 4. 错误码映射与脱敏说明

本模块所有错误均走 [README.md §2](./README.md#2-统一错误信封与稳定错误码) 统一信封，`error.message` 绝不泄露宿主机路径或底层系统调用细节：

| HTTP 状态 | `error.code` | 对应哨兵错误 / 触发场景 |
| :---: | :--- | :--- |
| `400` | `invalid_input` | 参数/JSON 校验失败、`workspace.ErrCommandInvalid`、`workspace.ErrInvalidInput`、`workspace.ErrInvalidConfig` |
| `403` | `forbidden` | 非安全请求未通过跨站写防护 |
| `404` | `not_found` | `workspace.ErrTaskNotFound`、`store.ErrNotFound`，或服务端未挂载 `WithProcesses` |
| `405` | `method_not_allowed` | 不支持的 HTTP Method（附带 `Allow` 头） |
| `409` | `task_not_running` | `workspace.ErrTaskNotRunning` |
| `413` | `request_too_large` | JSON 请求体超过 `1 MiB` |
| `415` | `unsupported_media_type` | 非安全请求携带非 `application/json` 的 `Content-Type` |
| `503` | `runtime_closed` | `core.ErrRuntimeClosed`、`store.ErrClosed`、`workspace.ErrProcessManagerClosed` |
