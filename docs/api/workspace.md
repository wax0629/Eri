# Workspace & Files HTTP API 契约

本文定义本机工作区目录绑定、一次信任与撤销信任、会话专用目录绑定（守住 Issue `#5 §3.2 #3`），以及受信任工作区只读文件浏览（供前端 `Files` 面板与工具结果核对消费）的 HTTP 接口契约。通用 HTTP 头、跨站写防护、严格 JSON 解析（`1 MiB` 上限与拒绝未知字段）、统一错误信封、生命周期门控与 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` 快照水位线头均遵循 [README.md](./README.md)。

> **本机隔离边界**：目录绑定与信任状态仅持久化在本机 `state.db` 的 `local_dir_bindings` 表，绝不写入跨设备漫游的 `Project.metadata` / `Session.metadata`。
>
> **能力声明与向后兼容**：标准 `eri serve` 默认装配 `pkg/modules/workspace`，`GET /api/capabilities` 的 `modules` 包含 `"pkg/modules/workspace"`。当嵌入式宿主仅使用 `server.New(rt)` 而未注入 `server.WithWorkspace(mgr)` 时，以下路由不会挂载，对应请求统一走 `/api/*` 兜底返回 JSON `404 not_found`（同样附带水位线头与 `IsClosed()` 门控）。

---

## 1. 端点总览

| 方法与路径 | 说明 | 成功状态码 |
| :--- | :--- | :---: |
| `GET /api/projects/{project_id}/workspace` | 查询项目默认本机工作区绑定、目录就绪状态与信任状态 | `200 OK` |
| `PUT /api/projects/{project_id}/workspace` | 绑定或重绑项目默认本机目录（支持可选 `trusted` 原子一次信任） | `200 OK` |
| `DELETE /api/projects/{project_id}/workspace` | 解绑项目默认本机目录 | `204 No Content` |
| `POST /api/projects/{project_id}/workspace/trust` | 显式授予项目已绑定目录一次信任 | `200 OK` |
| `POST /api/projects/{project_id}/workspace/revoke-trust` | 立即撤销项目目录信任（即时阻断后续文件 API 与工具调用） | `200 OK` |
| `GET /api/sessions/{session_id}/workspace` | 查询会话生效的工作区状态（优先专用绑定，无专用绑定时回显关联项目绑定或空态） | `200 OK` |
| `PUT /api/sessions/{session_id}/workspace` | 绑定或重绑会话专用本机目录 / Worktree（支持可选 `trusted`） | `200 OK` |
| `DELETE /api/sessions/{session_id}/workspace` | 解绑会话专用目录（不影响所属项目默认绑定） | `204 No Content` |
| `GET /api/projects/{project_id}/files` | 列出已信任工作区的稳定排序目录树（仅对已信任目录开放） | `200 OK` |
| `GET /api/projects/{project_id}/files/content` | 分段只读查看已信任工作区内的文件内容、行数与 SHA-256 版本指纹 | `200 OK` |

---

## 2. 核心 DTO（全 `snake_case`）

### 2.1 `WorkspaceStatus` 与 `WorkspaceBinding`

```json
{
  "project_id": "prj_019453c2a1b2c3d4e5f60708",
  "bound": true,
  "source": "project",
  "root_path": "/abs/path/to/repo",
  "trusted": true,
  "dir_ready": true,
  "dedicated": false,
  "blocking_reason": "",
  "binding": {
    "scope": "project",
    "scope_id": "prj_019453c2a1b2c3d4e5f60708",
    "project_id": "prj_019453c2a1b2c3d4e5f60708",
    "root_path": "/abs/path/to/repo",
    "trusted": true,
    "trusted_at": "2026-12-14T10:00:00Z",
    "revoked_at": null,
    "created_at": "2026-12-14T10:00:00Z",
    "updated_at": "2026-12-14T10:00:00Z"
  }
}
```

| 字段 | 类型 | 约束与说明 |
| :--- | :--- | :--- |
| `project_id` | `string` | 项目级端点固定返回目标 `project_id`；会话级端点省略。 |
| `session_id` | `string` | 会话级端点固定返回目标 `session_id`；项目级端点省略。 |
| `bound` | `boolean` | 是否存在生效的本机目录绑定。 |
| `source` | `string` | 生效绑定来源：`"project"`、`"session"`，或未绑定时为 `""`。 |
| `root_path` | `string` | 生效绑定的规范化本机绝对路径；未绑定时为 `""`。 |
| `trusted` | `boolean` | 生效绑定当前是否处于已信任状态。 |
| `dir_ready` | `boolean` | 生效绑定目录当前在本机磁盘上是否存在且可经 `os.OpenRoot` 访问。 |
| `dedicated` | `boolean` | 是否由会话专用目录/Worktree 绑定生效（`source == "session"` 时为 `true`）。 |
| `blocking_reason` | `string` | 当前阻断原因码：`""`（完全可用）、`"workspace_unbound"`、`"workspace_untrusted"`、`"workspace_missing"` 或 `"dedicated_workspace_missing"`。 |
| `binding` | `object \| null` | 生效的 `WorkspaceBinding` 详情；未绑定时固定为 `null`。 |
| `binding.scope` | `string` | `"project"` 或 `"session"`。 |
| `binding.scope_id` | `string` | 对应 `project_id` 或 `session_id`。 |
| `binding.project_id` | `string` | 项目绑定时返回，非项目绑定省略。 |
| `binding.session_id` | `string` | 会话绑定时返回，非会话绑定省略。 |
| `binding.root_path` | `string` | 规范化本机绝对路径。 |
| `binding.trusted` | `boolean` | 当前信任状态。 |
| `binding.trusted_at` | `string \| null` | 最近一次授予信任时间（RFC 3339 UTC），从未信任时为 `null`。 |
| `binding.revoked_at` | `string \| null` | 最近一次撤销信任时间（RFC 3339 UTC），当前已信任或从未撤销时为 `null`。 |
| `binding.created_at` | `string` | 绑定记录创建时间（RFC 3339 UTC）。 |
| `binding.updated_at` | `string` | 绑定记录最近更新时间（RFC 3339 UTC）。 |

### 2.2 `WorkspaceFiles` 与 `WorkspaceDirEntry`

```json
{
  "project_id": "prj_019453c2a1b2c3d4e5f60708",
  "root_path": "/abs/path/to/repo",
  "rel_path": ".",
  "resolved_target": "workspace:.",
  "entries": [
    {
      "name": "src",
      "rel_path": "src",
      "resolved_target": "workspace:src",
      "is_dir": true,
      "is_symlink": false,
      "size_bytes": 0,
      "mod_time": "2026-12-14T10:00:00Z"
    },
    {
      "name": "README.md",
      "rel_path": "README.md",
      "resolved_target": "workspace:README.md",
      "is_dir": false,
      "is_symlink": false,
      "size_bytes": 128,
      "mod_time": "2026-12-14T10:00:00Z"
    }
  ],
  "truncated": false
}
```

| 字段 | 类型 | 约束与说明 |
| :--- | :--- | :--- |
| `project_id` | `string` | 目标项目 ID。 |
| `session_id` | `string` | 传入可选 `session_id` 时回显，未传时省略。 |
| `root_path` | `string` | 本次生效的已信任工作区根目录绝对路径。 |
| `rel_path` | `string` | 规范化后的查询目录相对路径（根目录固定为 `"."`）。 |
| `resolved_target` | `string` | 规范目标标识（`workspace:<rel_path>`）。 |
| `entries` | `array` | 稳定排序目录条目（**永不为 `null`**，空目录为 `[]`）：每层目录优先于文件，同组按 `name` 字典序升序；默认忽略 `.git`，并自动过滤越界或损坏符号链接。 |
| `entries[].name` | `string` | 条目基名。 |
| `entries[].rel_path` | `string` | 相对工作区根的正斜杠路径，可直接传给 `?path=`。 |
| `entries[].resolved_target` | `string` | 规范目标标识（`workspace:<rel_path>`）。 |
| `entries[].is_dir` | `boolean` | 是否目录（目录 `size_bytes` 固定为 `0`）。 |
| `entries[].is_symlink` | `boolean` | 是否为指向工作区内部的符号链接（递归列目录不跟踪符号链接目录）。 |
| `entries[].size_bytes` | `int64` | 文件字节数（目录为 `0`）。 |
| `entries[].mod_time` | `string` | 最后修改时间（RFC 3339 UTC）。 |
| `truncated` | `boolean` | 当结果达到 `max_entries` 上限时为 `true`。 |

### 2.3 `WorkspaceFileContent`

```json
{
  "project_id": "prj_019453c2a1b2c3d4e5f60708",
  "rel_path": "src/main.go",
  "resolved_target": "workspace:src/main.go",
  "content": "package main\n\nfunc main() {}\n",
  "version": "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
  "total_lines": 3,
  "start_line": 1,
  "end_line": 3,
  "next_offset": 0,
  "size_bytes": 29,
  "is_binary": false,
  "truncated": false
}
```

| 字段 | 类型 | 约束与说明 |
| :--- | :--- | :--- |
| `project_id` | `string` | 目标项目 ID。 |
| `session_id` | `string` | 传入可选 `session_id` 时回显，未传时省略。 |
| `rel_path` | `string` | 规范化后的相对文件路径。 |
| `resolved_target` | `string` | 规范目标标识（`workspace:<rel_path>`）。 |
| `content` | `string` | 请求行区间内的文本内容（保留原换行符）；二进制文件、空文件或 `offset > total_lines` 时为 `""`。 |
| `version` | `string` | 完整磁盘文件的 SHA-256 版本指纹（`sha256:<64 位小写十六进制>`），可用于核对并发修改。 |
| `total_lines` | `int` | 文本文件总行数（空文件或二进制文件为 `0`）。 |
| `start_line` | `int` | 本次返回起始行号（1-based；无返回内容时为 `0`）。 |
| `end_line` | `int` | 本次返回结束行号（1-based；无返回内容时为 `0`）。 |
| `next_offset` | `int` | 仍有后续行时的下一页 `offset`（`end_line + 1`）；未截断或已在末行时为 `0`。 |
| `size_bytes` | `int64` | 完整磁盘文件字节数。 |
| `is_binary` | `boolean` | 嗅探到 NUL 字节或非法 UTF-8 时为 `true`（`content` 为 `""`，仍返回 `version` 与 `size_bytes`）。 |
| `truncated` | `boolean` | 命中行数上限（`limit`）或单次响应字节预算（默认 `256 KiB`）时为 `true`。 |

---

## 3. 接口细则

### 3.1 `GET /api/projects/{project_id}/workspace` — 查询项目工作区状态

* **路径参数**：`project_id` 不可为空或含空白/控制字符（否则 `400 invalid_input`）。
* **成功响应 (`200 OK`)**：返回 `WorkspaceStatus`（项目存在但尚未绑定时返回 `bound: false, blocking_reason: "workspace_unbound", binding: null`，不返回 404）。
* **失败响应**：项目不存在返回 `404 not_found`。

---

### 3.2 `PUT /api/projects/{project_id}/workspace` — 绑定或重绑项目默认目录

* **请求体（JSON Object）**：
  * `root_path`（`string`，**必填**）：本机已存在的绝对目录路径；为空、纯空白、`null`、相对路径或非目录返回 `400 invalid_input`；路径不存在返回 `422 workspace_missing`。
  * `trusted`（`boolean`，可选）：
    * 传 `true`：原子完成目录绑定与一次信任；
    * 传 `false`：显式置为未信任（若重绑至同一路径且原本已信任，则记录撤销时间 `revoked_at`）；
    * 省略：新建绑定或切换到新路径时默认 `trusted: false`；重绑至**同一规范路径**时保留既有信任状态；
    * 传 `null` 或非布尔值返回 `400 invalid_input`。
* **请求示例**：
  ```json
  {
    "root_path": "/Users/alice/projects/demo",
    "trusted": true
  }
  ```
* **成功响应 (`200 OK`)**：返回更新后的 `WorkspaceStatus`。
* **典型错误**：
  * `400 invalid_input`：`project_id` 非法、请求体/字段非法、相对路径或目标不是目录；
  * `404 not_found`：项目不存在；
  * `422 workspace_missing`：`root_path` 在本机磁盘上不存在或不可访问。

---

### 3.3 `POST /api/projects/{project_id}/workspace/trust` — 显式一次信任项目目录

* **请求体**：可选空请求体或 `{}`（拒绝未知字段、非对象或畸形 JSON，返回 `400 invalid_input`）。
* **前置检查**：绑定记录必须存在且绑定的本机目录当前在磁盘上可访问。
* **成功响应 (`200 OK`)**：返回更新后的 `WorkspaceStatus`（`trusted: true`，`trusted_at` 刷新，`revoked_at: null`）。对已信任且目录就绪的绑定重复调用幂等返回 `200 OK`。
* **典型错误**：
  * `404 not_found`：项目不存在或项目尚未绑定目录（`workspace.ErrBindingNotFound`）；
  * `422 workspace_missing`：已绑定的目录在磁盘上已消失或不可访问。

---

### 3.4 `POST /api/projects/{project_id}/workspace/revoke-trust` — 撤销项目目录信任

* **请求体**：可选空请求体或 `{}`。
* **即时生效语义**：无论绑定目录当前是否仍在磁盘上，均立即将 `trusted` 置为 `false` 并记录 `revoked_at`。后续 `/files*` 请求与 Agent `read`/`write`/`edit` 工具调用立即被拦截（文件 API 返回 `403 workspace_untrusted`，工具 Action 落盘 `BLOCKED`）。
* **成功响应 (`200 OK`)**：返回更新后的 `WorkspaceStatus`（`trusted: false, blocking_reason: "workspace_untrusted"`）。
* **失败响应**：项目不存在或未绑定目录返回 `404 not_found`。

---

### 3.5 `DELETE /api/projects/{project_id}/workspace` — 解绑项目默认目录

* **成功响应 (`204 No Content`)**：移除项目默认目录绑定记录（不删除本机目录，也不影响项目下各会话的专用目录绑定）。
* **失败响应**：项目不存在或未绑定目录返回 `404 not_found`。

---

### 3.6 `GET /api/sessions/{session_id}/workspace` — 查询会话生效工作区状态

严格遵循 **Issue `#5 §3.2 #3`（专用目录绝不回退）**：
1. 若该会话存在专用目录/Worktree 绑定，**仅检查该专用绑定**（`source: "session", dedicated: true`）；即使该目录在本机缺失或未信任，也绝不回退到项目默认目录或进程当前目录，而是如实返回 `dir_ready: false, blocking_reason: "dedicated_workspace_missing"`（或 `"workspace_untrusted"`）；
2. 若该会话无专用绑定且关联了 `project_id`，且该项目已绑定默认目录，则返回项目绑定状态（`source: "project", dedicated: false`）；
3. 若均未绑定，则返回 `bound: false, blocking_reason: "workspace_unbound", binding: null`。

* **成功响应 (`200 OK`)**：返回 `WorkspaceStatus`（包含 `session_id`）。
* **失败响应**：会话不存在返回 `404 not_found`。

---

### 3.7 `PUT /api/sessions/{session_id}/workspace` — 绑定或重绑会话专用目录

* **请求体**：与 `PUT /api/projects/{project_id}/workspace` 相同（`root_path` 必填，`trusted` 可选布尔值；可通过传同一 `root_path` 搭配 `trusted: true / false` 原子切换会话专用目录的信任状态）。
* **成功响应 (`200 OK`)**：返回更新后的会话 `WorkspaceStatus`（`source: "session", dedicated: true`）。
* **典型错误**：
  * `400 invalid_input`：`session_id` 非法、请求体/字段非法、相对路径或目标非目录；
  * `404 not_found`：会话不存在；
  * `422 workspace_missing`：`root_path` 在本机不存在或不可访问。

---

### 3.8 `DELETE /api/sessions/{session_id}/workspace` — 解绑会话专用目录

* **成功响应 (`204 No Content`)**：仅移除该会话的专用目录绑定，不影响所属项目的默认目录绑定。
* **失败响应**：会话不存在或该会话无专用绑定返回 `404 not_found`。

---

### 3.9 `GET /api/projects/{project_id}/files` — 已信任工作区只读文件树

仅对**已信任且本机目录就绪**的工作区开放只读访问；全程通过 `os.OpenRoot` 与逐跳符号链接检查防止路径穿越。

* **查询参数**：
  * `session_id`（可选 `string`）：按指定会话解析工作区（要求 `session_id` 必须归属路径中的 `project_id`，否则 `400 invalid_input`；若该会话有专用绑定则优先并禁止回退）。
  * `path`（可选 `string`，默认 `""` / `"."`）：相对工作区根目录的子目录路径；传绝对路径、`..` 穿越或越界符号链接返回 `403 forbidden`（`details.reason = "path_escape"`）。
  * `recursive`（可选 `bool`，`"true"` / `"false"`，默认 `false`）：是否递归遍历真实子目录（永不递归符号链接目录）。
  * `max_depth`（可选 `int`，`>= 1`）：`recursive=true` 时的最大递归深度；不传表示不限深度。
  * `max_entries`（可选 `int`，范围 `1..5000`，默认 `1000`）：返回条目上限；超过时 `truncated: true`。
  * 任何查询参数重复传入或越界/类型非法均返回 `400 invalid_input`。
* **成功响应 (`200 OK`)**：返回 `WorkspaceFiles`。
* **典型错误**：
  * `400 invalid_input`：参数非法、目标 `path` 是文件而非目录、`session_id` 不属于该 `project_id`；
  * `403 workspace_untrusted`：工作区未信任或信任已撤销；
  * `403 forbidden`（`details.reason = "path_escape"`）：`path` 或符号链接尝试逃逸工作区根目录；
  * `404 not_found`：项目/会话不存在，或目标子目录不存在；
  * `422 workspace_unbound`：项目/会话尚未绑定本机目录；
  * `422 workspace_missing` / `422 dedicated_workspace_missing`：绑定目录或会话专用目录在本机磁盘缺失/不可访问。

---

### 3.10 `GET /api/projects/{project_id}/files/content` — 已信任工作区只读文件内容

仅对**已信任且本机目录就绪**的工作区开放只读文件内容查询；在规范路径读锁下读取磁盘文件并计算全文件 SHA-256 版本指纹，单文件读取硬上限为 `10 MiB`，单次响应文本字节预算默认 `256 KiB`。

* **查询参数**：
  * `path`（**必填** `string`）：工作区相对文件路径（不允许为空、`.`、绝对路径或 `..` 穿越；支持含空格文件名）。
  * `session_id`（可选 `string`）：同 `GET /files`，必须归属该 `project_id` 并遵守不变量 `#3`。
  * `offset`（可选 `int`，`>= 1`，默认 `1`）：1-based 起始行号。
  * `limit`（可选 `int`，范围 `1..2000`，默认 `500`）：本次最多返回行数。
* **成功响应 (`200 OK`)**：返回 `WorkspaceFileContent`（二进制文件返回 `200 OK`、`is_binary: true`、`content: ""` 与 `version`/`size_bytes`）。
* **典型错误**：
  * `400 invalid_input`：缺少 `path`、参数非法、`path` 指向目录、`session_id` 不属于该 `project_id`；
  * `403 workspace_untrusted`：工作区未信任或信任已撤销；
  * `403 forbidden`（`details.reason = "path_escape"`）：`path` 或符号链接逃逸工作区根目录；
  * `404 not_found`：项目/会话不存在，或目标文件不存在；
  * `422 workspace_unbound` / `422 workspace_missing` / `422 dedicated_workspace_missing`：工作区未绑定或目录缺失；
  * `422 file_too_large`：目标文件大小超过读取上限（`10 MiB`）。

---

## 4. 错误码映射与脱敏说明

本模块所有错误均走 [README.md §2](./README.md#2-统一错误信封与稳定错误码) 统一信封，服务端绝不在 `error.message` 中回显宿主机绝对路径或底层文件系统错误明细：

| HTTP 状态 | `error.code` | 对应 `workspace` 哨兵错误 / 触发场景 |
| :---: | :--- | :--- |
| `400` | `invalid_input` | 参数/JSON 校验失败、`ErrInvalidInput`、`ErrInvalidConfig`、`ErrIsDirectory`、`ErrNotDirectory`、`ErrBinaryFile` |
| `403` | `workspace_untrusted` | `ErrWorkspaceUntrusted`（未信任或已撤销信任） |
| `403` | `forbidden` | `ErrPathEscape`（附带 `details.reason = "path_escape"`），或跨站写防护拦截 |
| `404` | `not_found` | `ErrBindingNotFound`、`ErrFileNotFound`、`store.ErrNotFound`，或服务端未挂载 `WithWorkspace` |
| `405` | `method_not_allowed` | 对上述路径使用不支持的 HTTP 方法（附带 `Allow` 头） |
| `409` | `conflict` | `ErrVersionConflict`、`ErrEditTargetNotFound`、`ErrEditTargetAmbiguous` |
| `413` | `request_too_large` | JSON 请求体超过 `1 MiB` |
| `415` | `unsupported_media_type` | 非安全请求携带非 `application/json` 的 `Content-Type` |
| `422` | `workspace_unbound` | `ErrWorkspaceUnbound`（未绑定本机目录） |
| `422` | `dedicated_workspace_missing` | `ErrDedicatedWorkspaceMissing`（会话专用目录缺失，严禁回退；优先于 `ErrWorkspaceMissing` 匹配） |
| `422` | `workspace_missing` | `ErrWorkspaceMissing`（绑定目录在磁盘缺失或不可访问） |
| `422` | `file_too_large` | `ErrFileTooLarge`（文件超过读写大小上限；优先于 `ErrInvalidInput` 匹配） |
| `503` | `runtime_closed` | Runtime 或底层 SQLite Store 已关闭 |
