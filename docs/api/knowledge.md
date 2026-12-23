# Knowledge（白盒分层记忆与四源 Skill）HTTP API 契约

本文定义白盒 Markdown 记忆文件读写删与四源生效 Skill / `AGENTS.md` 只读查询的 HTTP 接口契约（对应 Issue `#168 Q6` 与 `#5 §2.3 M3/M4 / §3.2 #3 #5 #8`）。跨站写防护、严格 JSON 解析（`1 MiB` 上限与拒绝未知字段）、统一错误信封、生命周期门控与 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` 快照水位线头均遵循 [README.md](./README.md)。

> **按需挂载与缓存锁定**：标准 `eri serve` 默认装配 `pkg/modules/knowledge`（`GET /api/capabilities` 的 `modules` 包含 `"pkg/modules/knowledge"`）；未注入 `server.WithKnowledge(mod)` 时下列路由不挂载，统一兜底返回 `404 not_found`。经由 HTTP 修改/删除记忆不重拼当前会话 Layer 1（守 Prompt Cache，新会话立即继承）；仅在绑定/切换/解绑工作目录或 `/compact` / Tier 2 压缩后刷新下一次请求的 Layer 1。

## 1. 端点总览

| 方法与路径 | 说明 | 成功状态码 |
| :--- | :--- | :---: |
| `GET /api/memory` | 列出作用域下全部白盒 `.md` 记忆元信息（稳定字典序） | `200 OK` |
| `GET /api/memory/file` | 读取单份记忆正文与 `sha256` 版本指纹 | `200 OK` |
| `PUT /api/memory/file` | 创建或更新单份记忆（双层密钥硬拦截 + 乐观锁 + 可选冲突草稿） | `200 OK` |
| `DELETE /api/memory/file` | 彻底删除指定记忆文件（真删遗忘，必传 `expected_version`） | `204 No Content` |
| `GET /api/skills` | 只读查看四源去重生效 Skill 清单与工作目录根 `AGENTS.md` 状态 | `200 OK` |

## 2. 记忆端点

路径严格限定于 `<HomeDir>/memory/global/` 与 `<HomeDir>/memory/projects/<project_id>/` 下的相对 `.md` 文件，拒绝隐藏段、`.`/`..`、绝对路径、符号链接及非 `.md` 后缀（`400 invalid_input`）。`scope=project` 时必填存在的 `project_id`（不存在返回 `404 not_found`）；`scope=global` 时禁止传入非空 `project_id`（`400 invalid_input`）。

### 2.1 `GET /api/memory`
* **查询参数**：`scope=global|project`（必填）；`project_id`（`scope=project` 必填）。
* **响应 (`200 OK`)**：`{scope, project_id?, items: [{path, version, size_bytes, lines, updated_at, is_index}]}`；`items` 永不为 `null`，`is_index` 仅当 `path == "MEMORY.md"` 时为 `true`。

### 2.2 `GET /api/memory/file`
* **查询参数**：`scope`、`project_id`（`scope=project` 必填）、`path`（必填相对 `.md` 路径）。
* **响应 (`200 OK`)**：`{scope, project_id?, path, content, version, size_bytes, lines, updated_at}`；不存在返回 `404 not_found`。

### 2.3 `PUT /api/memory/file`
* **请求体（严格 JSON，拒绝未知字段与显式 `null`）**：`{scope, project_id?, path, content, expected_version?, create_only?, save_conflict_draft?}`。`content` 必填（允许 `""`）；`create_only` 与 `expected_version` 不可同时设置。
* **响应 (`200 OK`)**：`{scope, project_id?, path, created, version, bytes_written}`。
* **错误语义**：
  * `409 conflict`：已有文件缺/错 `expected_version` 或目标不存在却传了 `expected_version`（`details: {current_version, current_content, conflict_draft_path?}`；仅当 `save_conflict_draft: true` 时在同目录另存 `<stem>.conflict-<short_id>.md`）；或 `create_only: true` 且目标已存在。
  * `422 secret_detected`：正文命中高置信度密钥正则或已配置 Provider 真实明文密钥（`details: {rule}`，绝不回显明文；**密钥检查严格优先于冲突草稿落盘**）。
  * `400 invalid_input` / `404 not_found` / `413 request_too_large`。

### 2.4 `DELETE /api/memory/file`
* **查询参数**：`scope`、`project_id`（`scope=project` 必填）、`path`（必填）、`expected_version`（**必填**非空 `sha256:...`）。
* **响应**：`204 No Content`（真删磁盘文件，不建墓碑黑名单）；缺 `expected_version` 返回 `400 invalid_input`，版本冲突返回 `409 conflict`，不存在返回 `404 not_found`。

## 3. Skill 与 `AGENTS.md` 端点

### 3.1 `GET /api/skills`
按 `workspace > personal > pack（pack-id 字典序） > builtin` 静默覆盖去重并返回真实磁盘路径（绝无 `skill://`）。仅当目标 `session_id` 或 `project_id` 存在显式绑定且磁盘就绪（`Bound && DirReady`，不含 `scratch`、缺失专用目录绝不回退）时扫描工作区 `.agents/skills/*/SKILL.md` 与根 `AGENTS.md`。

* **查询参数**：可选 `session_id` 或 `project_id`（二选一，同时传入返回 `400 invalid_input`；不存在返回 `404 not_found`）。
* **响应 (`200 OK`)**：`items` 永不为 `null`（包含 `archived: true` 项；`archived: true` 不进入模型 L0 索引）：
  ```json
  {
    "items": [{"name": "go-testing", "description": "...", "source": "workspace", "path": "/abs/ws/.agents/skills/go-testing/SKILL.md", "archived": false}],
    "agents_md": {"path": "/abs/ws/AGENTS.md", "loaded": true, "truncated": false, "lines": 42, "total_lines": 42}
  }
  ```
