# Workspace & Files HTTP API 契约

本文定义本机工作区目录绑定、会话专用目录绑定（守住 Issue `#5 §3.2 #3` 及 `#148`/`#149`）、未绑定会话自动草稿目录，以及工作区只读文件浏览（供前端 `Files` 面板与工具结果核对消费）的 HTTP 接口契约。通用 HTTP 头、跨站写防护、严格 JSON 解析（`1 MiB` 上限与拒绝未知字段）、统一错误信封、生命周期门控与 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` 快照水位线头均遵循 [README.md](./README.md)。

> **本机隔离边界**：目录绑定仅持久化在本机 `state.db` 的 `local_dir_bindings` 表；自动草稿目录仅创建于本机 `<ERI_HOME>/scratch/<session_id>/`。两者均绝不写入跨设备漫游的 `Project.metadata` / `Session.metadata`。
>
> **对齐 pi 的工作目录语义（`#148` / `#149`）**：
> - 会话工作目录（cwd）按 **会话专用目录 (`session`) > 项目默认目录 (`project`) > 自动草稿目录 (`scratch`)** 解析；
> - 本机目录绑定即直接可用（2E 自动加载已绑定目录的 `AGENTS.md` 与项目 Skill，解绑即停用）；
> - `read`/`write`/`edit` 工具接受工作目录相对路径（允许 `..`）、绝对路径与 `~`/`~/...`，不设工作区栅栏；前端 `Files` 面板使用的只读 `/files*` HTTP 接口仍通过 `os.OpenRoot` 将查询约束在目标根目录内。
>
> **能力声明与向后兼容**：标准 `eri serve` 默认装配 `pkg/modules/workspace`（含文件、`ProcessManager`、`GitService`）与 `pkg/modules/web`，`GET /api/capabilities` 的 `modules` 包含 `"core"`、`"pkg/modules/web"` 与 `"pkg/modules/workspace"`。当嵌入式宿主仅使用 `server.New(rt)` 而未注入 `server.WithWorkspace(mgr)` 时，以下路由不会挂载，对应请求统一走 `/api/*` 兜底返回 JSON `404 not_found`（同样附带水位线头与 `IsClosed()` 门控）。
>
> **相关模块契约**：只读 Git 状态/Diff 与会话托管 Worktree（自动创建并绑定至 `source: "session", dedicated: true`）见 [git.md](./git.md)；后台命令任务管理与会话归档进程组回收见 [tasks.md](./tasks.md)。

---

## 1. 端点总览

| 方法与路径 | 说明 | 成功状态码 |
| :--- | :--- | :---: |
| `GET /api/projects/{project_id}/workspace` | 查询项目默认本机工作区绑定与目录就绪状态 | `200 OK` |
| `PUT /api/projects/{project_id}/workspace` | 绑定或重绑项目默认本机目录 | `200 OK` |
| `DELETE /api/projects/{project_id}/workspace` | 解绑项目默认本机目录 | `204 No Content` |
| `GET /api/sessions/{session_id}/workspace` | 查询会话生效工作目录状态（专用绑定 > 项目绑定 > 自动草稿目录 `scratch`） | `200 OK` |
| `PUT /api/sessions/{session_id}/workspace` | 绑定或重绑会话专用本机目录 / Worktree | `200 OK` |
| `DELETE /api/sessions/{session_id}/workspace` | 解绑会话专用目录（不影响所属项目默认绑定） | `204 No Content` |
| `GET /api/projects/{project_id}/files` | 列出项目工作区（或带 `session_id` 时的会话草稿/专用目录）的稳定排序目录树 | `200 OK` |
| `GET /api/projects/{project_id}/files/content` | 分段只读查看项目工作区内的文件内容、行数与 SHA-256 版本指纹 | `200 OK` |
| `GET /api/sessions/{session_id}/files` | 列出指定会话生效工作目录（专用目录 > 项目目录 > 草稿目录，支持 `project_id == ""` 无项目会话）的稳定排序目录树 | `200 OK` |
| `GET /api/sessions/{session_id}/files/content` | 分段只读查看指定会话生效工作目录内的文件内容、行数与 SHA-256 版本指纹 | `200 OK` |
| `GET /api/fs/dirs` | 只读列举本机子目录、Git 仓库标记与快捷目录入口（支持 `~` 展开与前缀补全） | `200 OK` |
| `POST /api/fs/dirs` | 在已存在的本机父目录下就地创建单层空子目录（仅 `os.Mkdir`，严禁递归） | `201 Created` |

---

## 2. 核心 DTO（全 `snake_case`）

### 2.1 `WorkspaceStatus` 与 `WorkspaceBinding`

```json
{
  "project_id": "prj_019453c2a1b2c3d4e5f60708",
  "bound": true,
  "source": "project",
  "root_path": "/abs/path/to/repo",
  "dir_ready": true,
  "dedicated": false,
  "blocking_reason": "",
  "binding": {
    "scope": "project",
    "scope_id": "prj_019453c2a1b2c3d4e5f60708",
    "project_id": "prj_019453c2a1b2c3d4e5f60708",
    "root_path": "/abs/path/to/repo",
    "created_at": "2026-12-14T10:00:00Z",
    "updated_at": "2026-12-14T10:00:00Z"
  }
}
```

| 字段 | 类型 | 约束与说明 |
| :--- | :--- | :--- |
| `project_id` | `string` | 项目级端点固定返回目标 `project_id`；会话级端点省略。 |
| `session_id` | `string` | 会话级端点固定返回目标 `session_id`；项目级端点省略。 |
| `bound` | `boolean` | 是否存在显式持久化的本机目录绑定（自动草稿目录为 `false`）。 |
| `source` | `string` | 生效工作目录来源：`"project"`、`"session"`、`"scratch"`（自动草稿目录），或未绑定且未启用草稿目录时为 `""`。 |
| `root_path` | `string` | 生效目录的规范化本机绝对路径（`source == "scratch"` 时为 `<ERI_HOME>/scratch/<session_id>`）；无目录时为 `""`。 |
| `dir_ready` | `boolean` | 生效目录当前在本机磁盘上是否存在且可经 `os.OpenRoot` 访问（草稿目录首次使用前为 `false`，首次工具访问或浏览时自动创建）。 |
| `dedicated` | `boolean` | 是否由会话专用目录/Worktree 绑定生效（`source == "session"` 时为 `true`）。 |
| `blocking_reason` | `string` | 当前工作目录阻断原因码：`""`（可用，含就绪绑定目录与草稿目录）、`"workspace_unbound"`（项目级未绑定，或未启用草稿目录的会话未绑定）、`"workspace_missing"` 或 `"dedicated_workspace_missing"`。 |
| `binding` | `object \| null` | 生效的 `WorkspaceBinding` 详情；未绑定或 `source == "scratch"` 时固定为 `null`。 |
| `binding.scope` | `string` | `"project"` 或 `"session"`。 |
| `binding.scope_id` | `string` | 对应 `project_id` 或 `session_id`。 |
| `binding.project_id` | `string` | 项目绑定时返回，非项目绑定省略。 |
| `binding.session_id` | `string` | 会话绑定时返回，非会话绑定省略。 |
| `binding.root_path` | `string` | 规范化本机绝对路径。 |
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
| `project_id` | `string` | 项目级端点返回目标 `project_id`；会话级端点（`/api/sessions/{session_id}/files`）省略。 |
| `session_id` | `string` | 会话级端点固定返回目标 `session_id`；项目级端点传入可选 `session_id` 时回显，未传时省略。 |
| `root_path` | `string` | 本次生效的工作区根目录绝对路径（项目目录、会话专用目录或会话草稿目录）。 |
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
| `project_id` | `string` | 项目级端点返回目标 `project_id`；会话级端点（`/api/sessions/{session_id}/files/content`）省略。 |
| `session_id` | `string` | 会话级端点固定返回目标 `session_id`；项目级端点传入可选 `session_id` 时回显，未传时省略。 |
| `rel_path` | `string` | 规范化后的相对文件路径。 |
| `resolved_target` | `string` | 规范目标标识（`workspace:<rel_path>`）。 |
| `content` | `string` | 请求行区间内的文本内容（保留原换行符）；二进制文件、空文件或 `offset > total_lines` 时为 `""`。 |
| `version` | `string` | 完整磁盘文件的 SHA-256 版本指纹（`sha256:<64 位小写十六进制>`），可用于核对并发修改。 |
| `total_lines` | `int` | 文本文件总行数（或存在超过单次字节预算的超长单行软折行时的总逻辑块数；空文件或二进制文件为 `0`）。 |
| `start_line` | `int` | 本次返回起始行号（1-based；无返回内容时为 `0`）。 |
| `end_line` | `int` | 本次返回结束行号（1-based；无返回内容时为 `0`）。 |
| `next_offset` | `int` | 仍有后续行/块时的下一页 `offset`（`end_line + 1`）；未截断或已在末页时为 `0`。 |
| `size_bytes` | `int64` | 完整磁盘文件字节数。 |
| `is_binary` | `boolean` | 嗅探到 NUL 字节或非法 UTF-8 时为 `true`（`content` 为 `""`，仍返回 `version` 与 `size_bytes`）。 |
| `truncated` | `boolean` | 命中行数上限（`limit`）或单次响应字节预算（默认 `256 KiB`）时为 `true`。 |
| `wrapped_long_lines` | `boolean` | 可选（为 `false` 时省略）。当文件包含超过单次字节预算的超长单行、服务端按 UTF-8 边界软折行编号以确保 `next_offset` 无损续读时为 `true`。 |

### 2.4 `HostDirsResponse`、`HostDirShortcut` 与 `HostDirEntry`

```json
{
  "path": "/Users/alice/projects",
  "parent_path": "/Users/alice",
  "home_path": "/Users/alice",
  "is_git_repo": false,
  "shortcuts": [
    { "label": "Home", "path": "/Users/alice", "kind": "home" },
    { "label": "Desktop", "path": "/Users/alice/Desktop", "kind": "desktop" },
    { "label": "projects", "path": "/Users/alice/projects", "kind": "recent_parent" }
  ],
  "entries": [
    {
      "name": "eri",
      "path": "/Users/alice/projects/eri",
      "is_git_repo": true,
      "is_symlink": false,
      "hidden": false
    }
  ],
  "truncated": false
}
```

| 字段 | 类型 | 约束与说明 |
| :--- | :--- | :--- |
| `path` | `string` | 当前浏览目录的规范本机绝对路径。 |
| `parent_path` | `string` | 上级目录绝对路径；当前目录为文件系统根目录（如 `/` 或 `C:\`）时固定为 `""`。 |
| `home_path` | `string` | 当前用户主目录绝对路径；无法解析时为 `""`。 |
| `is_git_repo` | `boolean` | 通过轻量 `os.Stat` 检测当前目录下是否存在 `.git` 目录或文件（支持普通仓库与 Git Worktree，严禁拉起 `git` 子进程）。 |
| `shortcuts` | `array` | 存在且按规范路径去重的快捷目录入口（**永不为 `null`**，空为 `[]`）：依次包含 `home`、`desktop`、`documents`、`downloads` 以及最多 3 个从已绑定项目目录聚合出的常用父目录（`kind: "recent_parent"`，按使用频次降序、最近更新时间降序、路径升序排列）。 |
| `shortcuts[].label` | `string` | 展示标签（标准入口为 `"Home"` / `"Desktop"` / `"Documents"` / `"Downloads"`，`recent_parent` 为目录基名）。 |
| `shortcuts[].path` | `string` | 快捷目录规范绝对路径。 |
| `shortcuts[].kind` | `string` | `"home"`、`"desktop"`、`"documents"`、`"downloads"` 或 `"recent_parent"`。 |
| `entries` | `array` | 仅包含子目录条目（**永不为 `null`**，空为 `[]`），绝不列普通文件或读取文件内容；损坏或无权访问的符号链接以及无法通过本接口无损往返的目录名（含换行符或非法 UTF-8 字节）静默跳过；按非隐藏在前、隐藏在后、同组小写字典序升序、同小写原名升序稳定排序。 |
| `entries[].name` | `string` | 子目录基名。 |
| `entries[].path` | `string` | 子目录规范绝对路径。 |
| `entries[].is_git_repo` | `boolean` | 该子目录下是否存在 `.git` 目录或文件（轻量 `os.Stat` 检测）。 |
| `entries[].is_symlink` | `boolean` | 该条目是否为指向目录的符号链接。 |
| `entries[].hidden` | `boolean` | 目录名是否以 `.` 开头。 |
| `truncated` | `boolean` | 匹配目录总数超过 `limit` 被截断时为 `true`。 |

### 2.5 `CreateHostDirResponse`

```json
{
  "name": "new-repo",
  "path": "/Users/alice/projects/new-repo",
  "parent_path": "/Users/alice/projects",
  "is_git_repo": false
}
```

| 字段 | 类型 | 约束与说明 |
| :--- | :--- | :--- |
| `name` | `string` | 新建单层目录基名。 |
| `path` | `string` | 新建目录的规范绝对路径。 |
| `parent_path` | `string` | 所属父目录的规范绝对路径。 |
| `is_git_repo` | `boolean` | 新建空目录固定为 `false`。 |

---

## 3. 接口细则

### 3.1 `GET /api/projects/{project_id}/workspace` — 查询项目工作区状态

* **路径参数**：`project_id` 不可为空或含空白/控制字符（否则 `400 invalid_input`）。
* **成功响应 (`200 OK`)**：返回 `WorkspaceStatus`（项目存在但尚未绑定时返回 `bound: false, blocking_reason: "workspace_unbound", binding: null`，不返回 404；项目已绑定且目录就绪时，`blocking_reason` 为 `""`）。
* **失败响应**：项目不存在返回 `404 not_found`。

---

### 3.2 `PUT /api/projects/{project_id}/workspace` — 绑定或重绑项目默认目录

* **请求体（JSON Object）**：
  * `root_path`（`string`，**必填**）：本机已存在的绝对目录路径；为空、纯空白、`null`、相对路径或非目录返回 `400 invalid_input`；路径不存在返回 `422 workspace_missing`。严格 JSON 解析拒绝未声明字段（返回 `400 invalid_input`）。
* **请求示例**：
  ```json
  {
    "root_path": "/Users/alice/projects/demo"
  }
  ```
* **成功响应 (`200 OK`)**：返回更新后的 `WorkspaceStatus`。
* **典型错误**：
  * `400 invalid_input`：`project_id` 非法、请求体/字段非法（含未知字段）、相对路径或目标不是目录；
  * `404 not_found`：项目不存在；
  * `422 workspace_missing`：`root_path` 在本机磁盘上不存在或不可访问。

---

### 3.3 `DELETE /api/projects/{project_id}/workspace` — 解绑项目默认目录

* **成功响应 (`204 No Content`)**：移除项目默认目录绑定记录（不删除本机目录，也不影响项目下各会话的专用目录绑定）。
* **失败响应**：项目不存在或未绑定目录返回 `404 not_found`。

---

### 3.4 `GET /api/sessions/{session_id}/workspace` — 查询会话生效工作目录状态

严格遵循 **Issue `#5 §3.2 #3`（经 `#148` 收窄为“相对路径基准绝不回退”）**：
1. 若该会话存在专用目录/Worktree 绑定，**仅检查该专用绑定**（`source: "session", dedicated: true`）；即使该目录在本机缺失，也绝不回退到项目默认目录、草稿目录或进程当前目录，而是如实返回 `dir_ready: false, blocking_reason: "dedicated_workspace_missing"`；
2. 若该会话无专用绑定且关联了 `project_id`，且该项目已绑定默认目录，则返回项目绑定状态（`source: "project", dedicated: false`）；
3. 若均未绑定：
   * 标准宿主启用 `WithScratchRoot(<ERI_HOME>/scratch)` 时，返回自动草稿目录状态（`bound: false, source: "scratch", root_path: "<ERI_HOME>/scratch/<session_id>", blocking_reason: "", binding: null`）；
   * 未启用草稿目录时，返回 `bound: false, blocking_reason: "workspace_unbound", binding: null`。

* **成功响应 (`200 OK`)**：返回 `WorkspaceStatus`（包含 `session_id`）。
* **失败响应**：会话不存在返回 `404 not_found`。

---

### 3.5 `PUT /api/sessions/{session_id}/workspace` — 绑定或重绑会话专用目录

* **请求体**：与 `PUT /api/projects/{project_id}/workspace` 相同（仅接受必填 `root_path`；严格 JSON 解析拒绝未知字段，返回 `400 invalid_input`）。
* **成功响应 (`200 OK`)**：返回更新后的会话 `WorkspaceStatus`（`source: "session", dedicated: true`）。
* **典型错误**：
  * `400 invalid_input`：`session_id` 非法、请求体/字段非法（含未知字段）、相对路径或目标非目录；
  * `404 not_found`：会话不存在；
  * `422 workspace_missing`：`root_path` 在本机不存在或不可访问。

---

### 3.6 `DELETE /api/sessions/{session_id}/workspace` — 解绑会话专用目录

* **成功响应 (`204 No Content`)**：仅移除该会话的专用目录绑定，不影响所属项目的默认目录绑定。
* **失败响应**：会话不存在或该会话无专用绑定返回 `404 not_found`。

---

### 3.7 `GET /api/projects/{project_id}/files` 与 `GET /api/sessions/{session_id}/files` — 工作区只读文件树

面向前端 `Files` 面板开放只读目录树浏览；全程通过 `os.OpenRoot` 与逐跳符号链接检查将查询约束在目标根目录内。

* **路径区分**：
  * `GET /api/projects/{project_id}/files`：按项目工作区浏览，可通过可选 `?session_id=` 指定同项目会话（若 `project_id` 不存在优先返回 `404 not_found`；若 `session_id` 不属于该 `project_id` 返回 `400 invalid_input`）。
  * `GET /api/sessions/{session_id}/files`：直接按会话生效工作目录浏览（专用目录 > 所属项目默认目录 > 自动草稿目录 `scratch`），支持无项目会话（`project_id == ""`）；禁止再传 `?session_id=` 查询参数（否则 `400 invalid_input`）。
* **查询参数**：
  * `session_id`（仅项目级端点可选 `string`）：按指定会话解析工作目录（要求 `session_id` 必须归属路径中的 `project_id`，否则 `400 invalid_input`；有专用绑定时优先并禁止回退；均未绑定且启用草稿目录时自动解析并浏览该会话的草稿目录）。
  * `path`（可选 `string`，默认 `""` / `"."`）：相对工作区根目录的子目录路径；传绝对路径、`..` 穿越或越界符号链接返回 `403 forbidden`（`details.reason = "path_escape"`）。
  * `recursive`（可选 `bool`，`"true"` / `"false"`，默认 `false`）：是否递归遍历真实子目录（永不递归符号链接目录）。
  * `max_depth`（可选 `int`，`>= 1`）：`recursive=true` 时的最大递归深度；不传表示不限深度。
  * `max_entries`（可选 `int`，范围 `1..5000`，默认 `1000`）：返回条目上限；超过时 `truncated: true`。
  * 任何查询参数重复传入或越界/类型非法均返回 `400 invalid_input`。
* **成功响应 (`200 OK`)**：返回 `WorkspaceFiles`。
* **典型错误**：
  * `400 invalid_input`：参数非法、目标 `path` 是文件而非目录、`session_id` 不属于该 `project_id`，或在会话级端点重复传 `?session_id=`；
  * `403 forbidden`（`details.reason = "path_escape"`）：`path` 或符号链接尝试逃逸工作区根目录；
  * `404 not_found`：项目/会话不存在，或目标子目录不存在；
  * `422 workspace_unbound`：未传 `session_id` 且项目未绑定本机目录（或未启用草稿目录的会话未绑定）；
  * `422 workspace_missing` / `422 dedicated_workspace_missing`：绑定目录或会话专用目录在本机磁盘缺失/不可访问。

---

### 3.8 `GET /api/projects/{project_id}/files/content` 与 `GET /api/sessions/{session_id}/files/content` — 工作区只读文件内容

面向前端只读查看工作区文件内容；在规范路径读锁下读取磁盘文件并计算全文件 SHA-256 版本指纹，单文件读取硬上限为 `10 MiB`，单次响应文本字节预算默认 `256 KiB`（单行超预算时自动按 UTF-8 边界软折行并置 `wrapped_long_lines: true`，确保按 `next_offset` 无损续读）。

* **查询参数**：
  * `path`（**必填** `string`）：工作区相对文件路径（不允许为空、`.`、绝对路径或 `..` 穿越；支持含空格文件名）。
  * `session_id`（仅项目级端点可选 `string`）：同 `GET /files`，必须归属该 `project_id`，支持自动草稿目录并遵守不变量 `#3`；会话级端点禁止传 `?session_id=`。
  * `offset`（可选 `int`，`>= 1`，默认 `1`）：1-based 起始行号（存在软折行时为逻辑块号）。
  * `limit`（可选 `int`，范围 `1..2000`，默认 `500`）：本次最多返回行数/块数。
* **成功响应 (`200 OK`)**：返回 `WorkspaceFileContent`（二进制文件返回 `200 OK`、`is_binary: true`、`content: ""` 与 `version`/`size_bytes`）。
* **典型错误**：
  * `400 invalid_input`：缺少 `path`、参数非法、`path` 指向目录、`session_id` 不属于该 `project_id`，或在会话级端点传 `?session_id=`；
  * `403 forbidden`（`details.reason = "path_escape"`）：`path` 或符号链接逃逸工作区根目录；
  * `404 not_found`：项目/会话不存在，或目标文件不存在；
  * `422 workspace_unbound` / `422 workspace_missing` / `422 dedicated_workspace_missing`：工作区未绑定或目录缺失；
  * `422 file_too_large`：目标文件大小超过读取上限（`10 MiB`）。

---

### 3.9 `GET /api/fs/dirs` — 只读列举本机子目录与快捷入口

面向本地 Web 工作台目录选择器与路径输入框补全，挂载在 `server.WithWorkspace` 门控下（未注入时走 `/api/*` 兜底返回 `404 not_found`）。仅列举子目录，绝不列普通文件、绝不读取文件内容、绝不拉起 `git` 子进程。

* **查询参数**：
  * `path`（可选 `string`）：目标绝对路径，支持 `~` 与 `~/...` 展开；省略或空串默认解析为当前用户主目录（`os.UserHomeDir()`，不可得时回退进程 cwd）。相对路径、含 NUL/换行符或非法 UTF-8 返回 `400 invalid_input`。
  * `show_hidden`（可选 `bool`，严格接受 `"true"` / `"false"`，默认 `false`）：是否包含以 `.` 开头的隐藏子目录。
  * `prefix`（可选 `string`）：目录名前缀过滤（不区分大小写），用于前端路径输入框实时联想补全；含 NUL 字节或非法 UTF-8 返回 `400 invalid_input`。
  * `limit`（可选 `int`，默认 `200`，范围 `1..500`）：返回子目录条目上限；超限时返回 `truncated: true`。
  * 任何查询参数重复传入或类型/范围非法一律返回 `400 invalid_input`。
* **成功响应 (`200 OK`)**：返回 `HostDirsResponse`（`shortcuts` 与 `entries` 永不为 `null`）。
* **典型错误**：
  * `400 invalid_input`：查询参数重复/非法、相对路径、路径含 NUL/换行符或非法 UTF-8，或目标路径指向非目录；
  * `403 forbidden`：目标目录无读取/遍历权限（`workspace.ErrPermissionDenied`）；
  * `404 not_found`：目标路径不存在，或服务端未注入 `WithWorkspace`。

---

### 3.10 `POST /api/fs/dirs` — 就地新建单层空子目录

在已存在的本机父目录下以 `0755` 权限创建单层空子目录（底层仅调用 `os.Mkdir`，严禁递归 `MkdirAll`），遵循全站跨站写防护、`Content-Type: application/json` 校验与 `1 MiB` 严格 JSON 解析。

* **请求体（JSON Object，拒绝未知字段）**：
  * `parent_path`（`string`，**必填**）：已存在的本机绝对父目录（支持 `~` / `~/...` 展开）；空/纯空白、相对路径、含 NUL/换行符、非法 UTF-8 或指向非目录返回 `400 invalid_input`；不存在返回 `404 not_found`；无权访问或位于只读文件系统返回 `403 forbidden`。
  * `name`（`string`，**必填**）：单层目录名；拒绝空/纯空白、`.`、`..`、`/`、`\`、任意控制字符/NUL、非法 UTF-8（含 JSON 孤立 UTF-16 代理转义）及超过 255 字节（不合规返回 `400 invalid_input`）。
* **请求示例**：
  ```json
  {
    "parent_path": "~/projects",
    "name": "new-repo"
  }
  ```
* **成功响应 (`201 Created`)**：返回 `CreateHostDirResponse`（`is_git_repo: false`）。
* **典型错误**：
  * `400 invalid_input`：JSON 非法/未知字段/尾随 token、`parent_path` 或 `name` 不合规，或 `parent_path` 非目录；
  * `403 forbidden`：跨站写防护拦截，或父目录无写/执行权限（`workspace.ErrPermissionDenied`）；
  * `404 not_found`：`parent_path` 不存在，或服务端未注入 `WithWorkspace`；
  * `409 conflict`：同名目录、文件或符号链接已存在（`workspace.ErrAlreadyExists`）；
  * `413 request_too_large`：请求体超过 `1 MiB`；
  * `415 unsupported_media_type`：携带非 `application/json` 的 `Content-Type`。

---

## 4. 错误码映射与脱敏说明

本模块所有错误均走 [README.md §2](./README.md#2-统一错误信封与稳定错误码) 统一信封，服务端绝不在 `error.message` 中回显宿主机绝对路径或底层文件系统错误明细：

| HTTP 状态 | `error.code` | 对应 `workspace` 哨兵错误 / 触发场景 |
| :---: | :--- | :--- |
| `400` | `invalid_input` | 参数/JSON 校验失败、`ErrInvalidInput`、`ErrInvalidConfig`、`ErrIsDirectory`、`ErrNotDirectory`、`ErrBinaryFile` |
| `403` | `forbidden` | `ErrPathEscape`（附带 `details.reason = "path_escape"`）、`ErrPermissionDenied`（宿主机目录无访问/创建权限），或跨站写防护拦截 |
| `404` | `not_found` | `ErrBindingNotFound`、`ErrFileNotFound`、`store.ErrNotFound`，或服务端未挂载 `WithWorkspace` |
| `405` | `method_not_allowed` | 对上述路径使用不支持的 HTTP 方法（附带 `Allow` 头） |
| `409` | `conflict` | `ErrVersionConflict`、`ErrAlreadyExists`、`ErrEditTargetNotFound`、`ErrEditTargetAmbiguous` |
| `413` | `request_too_large` | JSON 请求体超过 `1 MiB` |
| `415` | `unsupported_media_type` | 非安全请求携带非 `application/json` 的 `Content-Type` |
| `422` | `workspace_unbound` | `ErrWorkspaceUnbound`（未绑定本机目录且无草稿目录回退） |
| `422` | `dedicated_workspace_missing` | `ErrDedicatedWorkspaceMissing`（会话专用目录缺失，严禁回退；优先于 `ErrWorkspaceMissing` 匹配） |
| `422` | `workspace_missing` | `ErrWorkspaceMissing`（绑定目录在磁盘缺失或不可访问） |
| `422` | `file_too_large` | `ErrFileTooLarge`（文件超过读写大小上限；优先于 `ErrInvalidInput` 匹配） |
| `503` | `runtime_closed` | Runtime 或底层 SQLite Store 已关闭 |
