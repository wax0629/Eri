# Git Status, Diff & Managed Worktree HTTP API 契约

本文定义只读 Git 状态/单文件 Diff 查询与会话托管 Git Worktree 生命周期管理的 HTTP 接口契约（架构基线见 Issue `#5 §2.3 M4 & M5 / §3.2 #3`）。通用 HTTP 头、跨站写防护、严格 JSON 解析（`1 MiB` 上限与拒绝未知字段）、统一错误信封、生命周期门控与 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` 快照水位线头均遵循 [README.md](./README.md)；工作目录绑定语义与 `WorkspaceBinding` DTO 见 [workspace.md](./workspace.md)。

> **只读定位与零 CGO**：Eri 不内置重型 Git 客户端（不做暂存/提交/推送流，见 `#5 §1.3`）。Git 状态与 Diff 接口严格只读，通过本机 `git` CLI 与有界缓冲区实现（零 CGO）。
>
> **不变量 `#3`（相对路径基准绝不回退）**：当会话已绑定专用目录/托管 Worktree 或项目绑定目录在本机磁盘缺失时，所有 Git 状态与 Diff 接口一律返回 `422 dedicated_workspace_missing` 或 `422 workspace_missing`，绝不静默回退至项目默认目录、草稿目录或进程当前目录。
>
> **托管 Worktree 隔离边界**：托管 Worktree 统一创建于 `<ERI_HOME>/worktrees/<session_id>/<slug>` 并原子绑定为该会话的专用目录（`source: "session", dedicated: true`）。`DELETE /api/sessions/{session_id}/worktree` 仅允许删除位于该会话托管根目录下的真实 linked worktree，绝不误删项目主仓库或用户手动绑定的外部目录。
>
> **能力挂载与向后兼容**：标准 `eri serve` 默认装配 `server.WithGit(gs)`。当嵌入式宿主未注入 `WithGit` 时，以下路由不会挂载，对应请求统一走 `/api/*` 兜底返回 JSON `404 not_found`。

---

## 1. 端点总览

| 方法与路径 | 说明 | 成功状态码 |
| :--- | :--- | :---: |
| `GET /api/projects/{project_id}/git/status` | 查询项目默认目录（或通过 `?session_id=` 指定同项目会话生效目录）的只读 Git 状态 | `200 OK` |
| `GET /api/sessions/{session_id}/git/status` | 查询会话生效工作目录（专用 Worktree > 项目目录 > 草稿目录）的只读 Git 状态 | `200 OK` |
| `GET /api/projects/{project_id}/git/diff` | 查询项目目录（或可选 `?session_id=` 会话目录）下单个文件的只读 Diff 与前后文本 | `200 OK` |
| `GET /api/sessions/{session_id}/git/diff` | 查询会话生效工作目录下单个文件的只读 Diff 与前后文本 | `200 OK` |
| `POST /api/sessions/{session_id}/worktree` | 基于会话所属项目 Git 仓库创建托管 Worktree 并绑定为会话专用目录 | `201 Created` |
| `DELETE /api/sessions/{session_id}/worktree` | 移除会话的托管 Git Worktree（可选 `?force=true`）并解绑会话专用目录 | `204 No Content` |

---

## 2. 核心 DTO（全 `snake_case`）

### 2.1 `GitStatus` 与 `GitStatusEntry`

```json
{
  "session_id": "sess_019453c2a1b2c3d4e5f60708",
  "is_git_repo": true,
  "root_path": "/path/to/eri-home/worktrees/sess_0194.../feat-fix-calc",
  "repo_root": "/path/to/eri-home/worktrees/sess_0194.../feat-fix-calc",
  "branch": "feat/fix-calc",
  "head_sha": "a1b2c3d4e5f60708091011121314151617181920",
  "detached": false,
  "is_worktree": true,
  "managed_worktree": true,
  "ahead": 0,
  "behind": 0,
  "clean": false,
  "entries": [
    {
      "path": "calc.go",
      "code": " M",
      "staged": false,
      "unstaged": true,
      "untracked": false
    }
  ]
}
```

| 字段 | 类型 | 约束与说明 |
| :--- | :--- | :--- |
| `project_id` | `string` | 项目级端点返回目标 `project_id`；会话级端点省略。 |
| `session_id` | `string` | 会话级端点固定返回目标 `session_id`；项目级端点传入可选 `?session_id=` 时回显，未传时省略。 |
| `is_git_repo` | `boolean` | 解析出的工作目录是否位于可用 Git 仓库内；非 Git 目录（含自动草稿目录 `scratch`）返回 `200 OK` 且 `is_git_repo: false, entries: []`。 |
| `root_path` | `string` | 本次生效的工作目录规范绝对路径。 |
| `repo_root` | `string` | Git 仓库工作树根目录（非 Git 目录省略）。 |
| `branch` | `string` | 当前分支名；游离 HEAD 或无分支时省略。 |
| `head_sha` | `string` | 当前 `HEAD` 完整提交哈希；无提交或非 Git 目录省略。 |
| `detached` | `boolean` | 是否处于游离 `HEAD` 状态。 |
| `is_worktree` | `boolean` | 当前工作目录是否为 Git linked worktree。 |
| `managed_worktree` | `boolean` | 是否为 Eri 在 `<ERI_HOME>/worktrees/<session_id>/` 下托管并绑定的会话专用 Worktree。 |
| `ahead` | `int` | 领先上游跟踪分支的提交数（无上游跟踪时为 `0`）。 |
| `behind` | `int` | 落后上游跟踪分支的提交数（无上游跟踪时为 `0`）。 |
| `clean` | `boolean` | `entries` 为空时为 `true`（非 Git 目录为 `false`）。 |
| `entries` | `array` | 变更条目列表（**永不为 `null`**，无变更时为 `[]`）。 |
| `entries[].path` | `string` | 相对当前生效工作目录的正斜杠路径，可直接传给 `/git/diff?path=`。 |
| `entries[].old_path` | `string` | 重命名/复制条目的原路径（可选）。 |
| `entries[].code` | `string` | 两字符 Git 状态码（如 `"M "`、`" M"`、`"MM"`、`"??"`、`"A "`、`"D "`）。 |
| `entries[].staged` | `boolean` | 是否存在暂存区变更。 |
| `entries[].unstaged` | `boolean` | 是否存在工作树未暂存变更。 |
| `entries[].untracked` | `boolean` | 是否为未跟踪新文件。 |

### 2.2 `GitDiff`

```json
{
  "session_id": "sess_019453c2a1b2c3d4e5f60708",
  "path": "calc.go",
  "staged": false,
  "patch": "--- a/calc.go\n+++ b/calc.go\n@@ -1,3 +1,3 @@\n package calc\n-func Add(a, b int) int { return a - b }\n+func Add(a, b int) int { return a + b }\n",
  "old_content": "package calc\nfunc Add(a, b int) int { return a - b }\n",
  "new_content": "package calc\nfunc Add(a, b int) int { return a + b }\n",
  "is_binary": false,
  "is_new_file": false,
  "is_deleted": false,
  "added_lines": 1,
  "removed_lines": 1,
  "truncated": false
}
```

| 字段 | 类型 | 约束与说明 |
| :--- | :--- | :--- |
| `project_id` | `string` | 项目级端点返回目标 `project_id`；会话级端点省略。 |
| `session_id` | `string` | 会话级端点固定返回目标 `session_id`；项目级端点传入可选 `?session_id=` 时回显，未传时省略。 |
| `path` | `string` | 规范化后的相对文件路径。 |
| `old_path` | `string` | 重命名场景下的原相对路径（可选）。 |
| `staged` | `boolean` | 本次查询是否为暂存区 Diff（`HEAD` vs index）；`false` 为工作树 Diff（index vs working tree，或未跟踪新文件）。 |
| `patch` | `string` | 标准 Unified Diff 文本（二进制或无变更时为 `""`）。 |
| `old_content` | `string` | 变更前的有界文本快照（供前端 Split/Unified Diff 渲染）。 |
| `new_content` | `string` | 变更后的有界文本快照。 |
| `is_binary` | `boolean` | 检测到二进制文件时为 `true`（`patch`/`old_content`/`new_content` 为 `""`）。 |
| `is_new_file` | `boolean` | 新增或未跟踪文件为 `true`。 |
| `is_deleted` | `boolean` | 删除文件为 `true`。 |
| `added_lines` | `int` | 新增行数。 |
| `removed_lines` | `int` | 删除行数。 |
| `truncated` | `boolean` | 当文件正文或补丁超过单文件 Diff 字节预算（默认 `1 MiB`）被按 UTF-8 边界截断时为 `true`。 |

### 2.3 `WorktreeInfo`

```json
{
  "session_id": "sess_019453c2a1b2c3d4e5f60708",
  "project_id": "prj_019453c2a1b2c3d4e5f60708",
  "repo_root": "/abs/path/to/repo",
  "path": "/path/to/eri-home/worktrees/sess_0194.../feat-fix-calc",
  "branch": "feat/fix-calc",
  "base_ref": "HEAD",
  "head_sha": "a1b2c3d4e5f60708091011121314151617181920",
  "binding": {
    "scope": "session",
    "scope_id": "sess_019453c2a1b2c3d4e5f60708",
    "session_id": "sess_019453c2a1b2c3d4e5f60708",
    "root_path": "/path/to/eri-home/worktrees/sess_0194.../feat-fix-calc",
    "created_at": "2026-12-17T10:00:00Z",
    "updated_at": "2026-12-17T10:00:00Z"
  }
}
```

---

## 3. 接口细则

### 3.1 `GET /api/projects/{project_id}/git/status` 与 `GET /api/sessions/{session_id}/git/status`

* **查询参数**：
  * `session_id`（仅项目级端点可选 `string`）：按同项目指定会话解析工作目录；若 `session_id` 不属于该 `project_id` 返回 `400 invalid_input`；会话级端点禁止传入 `?session_id=`（否则 `400 invalid_input`）。
* **成功响应 (`200 OK`)**：返回 `GitStatus`。非 Git 目录（含自动草稿目录）正常返回 `200 OK` 与 `is_git_repo: false`。
* **典型错误**：
  * `400 invalid_input`：路径/查询参数非法、`session_id` 跨项目不匹配，或会话级端点重复传 `?session_id=`；
  * `404 not_found`：项目或会话不存在；
  * `422 workspace_unbound` / `422 workspace_missing` / `422 dedicated_workspace_missing`：工作区未绑定或目录缺失（严格遵守不变量 `#3`）；
  * `503 git_unavailable` / `503 runtime_closed`：本机无可用 `git` 或 Runtime 已关闭。

### 3.2 `GET /api/projects/{project_id}/git/diff` 与 `GET /api/sessions/{session_id}/git/diff`

* **查询参数**：
  * `path`（**必填** `string`）：工作区相对文件路径（不允许为空、`.`、绝对路径或 `..` 穿越）。
  * `staged`（可选 `bool`，`"true"` / `"false"`，默认 `false`）：是否查询暂存区 Diff。
  * `session_id`（仅项目级端点可选 `string`）：同 `git/status`；会话级端点禁止传 `?session_id=`。
* **成功响应 (`200 OK`)**：返回 `GitDiff`。
* **典型错误**：
  * `400 invalid_input`：缺少 `path`、参数非法、`path` 指向普通目录；
  * `403 forbidden`（`details.reason = "path_escape"`）：`path` 尝试逃逸工作区根目录；
  * `404 not_found`：项目/会话不存在，或目标文件在当前索引与工作树中均不存在；
  * `422 not_git_repo`：解析的工作目录不是 Git 仓库；
  * `422 workspace_unbound` / `422 workspace_missing` / `422 dedicated_workspace_missing`；
  * `503 git_unavailable` / `503 runtime_closed`。

### 3.3 `POST /api/sessions/{session_id}/worktree` — 创建并绑定会话托管 Worktree

* **请求体（可选；允许空体或 `{}`）**：
  * `branch`（可选 `string`，不可为 `null`）：新分支名；省略或为空时由服务端自动生成唯一分支名（`eri/<session-short>-<rand>`）。
  * `base_ref`（可选 `string`，不可为 `null`）：基准提交引用（如 `main`、commit SHA）；省略或为空时默认取项目仓库当前 `HEAD`。
* **成功响应 (`201 Created`)**：返回 `WorktreeInfo`，同时在 `local_dir_bindings` 中将该 Worktree 绑定为会话专用目录。若写库失败，服务端自动回滚已创建的 Worktree 目录与分支。
* **典型错误**：
  * `400 invalid_input`：字段类型非法、`null`、未知字段、非法分支/引用名或 `base_ref` 无法解析为有效提交；
  * `404 not_found`：会话不存在；
  * `409 conflict`：该会话已存在专用工作区绑定（`workspace.ErrSessionHasDedicatedWorkspace`）；
  * `409 worktree_exists`：目标分支或托管 Worktree 目录已存在；
  * `422 workspace_unbound` / `422 workspace_missing`：会话未关联项目或所属项目未绑定/缺失目录；
  * `422 not_git_repo`：项目绑定目录不是 Git 仓库或尚无任何有效提交；
  * `503 git_unavailable` / `503 runtime_closed`。

### 3.4 `DELETE /api/sessions/{session_id}/worktree` — 清理并解绑托管 Worktree

* **查询参数**：
  * `force`（可选 `bool`，`"true"` / `"false"`，默认 `false`）：存在未提交或未跟踪改动时，必须显式传 `?force=true` 才强制清理。
* **成功响应 (`204 No Content`)**：移除托管 Worktree 并解绑会话专用目录（若托管目录已在外部被删除，自动对主仓库执行 `git worktree prune` 并完成解绑）。
* **典型错误**：
  * `400 invalid_input`：`session_id` 或 `force` 参数非法；
  * `404 not_found`：会话不存在；
  * `409 worktree_dirty`：Worktree 存在未提交或未跟踪改动且未传 `force=true`；
  * `422 worktree_not_managed`：会话未绑定专用目录，或绑定的并非位于 `<ERI_HOME>/worktrees/<session_id>/` 下的托管 Worktree；
  * `503 git_unavailable` / `503 runtime_closed`。

---

## 4. 错误码映射与脱敏说明

本模块全部错误均遵循 [README.md §2](./README.md#2-统一错误信封与稳定错误码) 安全脱敏底线，`error.message` 绝不泄露宿主机路径或原始 `git` stderr 细节：

| HTTP 状态 | `error.code` | 对应哨兵错误 / 触发场景 |
| :---: | :--- | :--- |
| `400` | `invalid_input` | 参数/JSON 校验失败、`ErrInvalidInput`、`ErrInvalidConfig`、`ErrIsDirectory` |
| `403` | `forbidden` | `ErrPathEscape`（`details.reason = "path_escape"`），或跨站写防护拦截 |
| `404` | `not_found` | `store.ErrNotFound`、`ErrFileNotFound`，或服务端未挂载 `WithGit` |
| `405` | `method_not_allowed` | 不支持的 HTTP Method（附带 `Allow` 头） |
| `409` | `conflict` | `ErrSessionHasDedicatedWorkspace` |
| `409` | `worktree_dirty` | `ErrWorktreeDirty` |
| `409` | `worktree_exists` | `ErrWorktreeExists` |
| `422` | `not_git_repo` | `ErrNotGitRepo` |
| `422` | `worktree_not_managed` | `ErrWorktreeNotManaged` |
| `422` | `workspace_unbound` | `ErrWorkspaceUnbound` |
| `422` | `dedicated_workspace_missing` | `ErrDedicatedWorkspaceMissing`（不变量 `#3`） |
| `422` | `workspace_missing` | `ErrWorkspaceMissing` |
| `503` | `git_unavailable` | `ErrGitUnavailable` |
| `503` | `runtime_closed` | `core.ErrRuntimeClosed` / `store.ErrClosed` |
