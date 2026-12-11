# Projects HTTP API 契约

本文定义跨设备项目实体（`Project`）的 HTTP CRUD 接口契约。通用 HTTP 头、严格 JSON 解析（`1 MiB` 上限与拒绝未知字段）、统一错误信封、游标分页协议及 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` 快照水位线头均遵循 [README.md](./README.md)。

> `Project` 承载跨设备稳定的项目标识与仓库引用（`repo_ref`）；本机工作目录与 Worktree 绑定保留在本地状态库，不写入 `Project.metadata`。

---

## 1. 端点总览

| 方法与路径 | 说明 | 成功状态码 |
| :--- | :--- | :---: |
| `POST /api/projects` | 创建项目 | `201 Created` |
| `GET /api/projects` | 游标分页列出所有项目 | `200 OK` |
| `GET /api/projects/{project_id}` | 查询单个项目 | `200 OK` |
| `PATCH /api/projects/{project_id}` | 局部更新项目（不覆盖未传字段） | `200 OK` |
| `DELETE /api/projects/{project_id}` | 删除项目（关联会话保留并解绑 `project_id`） | `204 No Content` |

---

## 2. `Project` 资源 DTO（全 `snake_case`）

```json
{
  "id": "prj_019453c2a1b2c3d4e5f60708090a",
  "name": "Eri Core",
  "repo_ref": "wax0629/Eri",
  "metadata": {
    "lang": "go"
  },
  "created_at": "2026-12-11T04:00:00.123456Z",
  "updated_at": "2026-12-11T04:00:00.123456Z"
}
```

| 字段 | 类型 | 约束与说明 |
| :--- | :--- | :--- |
| `id` | `string` | 稳定项目 ID，格式固定为 `prj_<24 位小写十六进制>`。 |
| `name` | `string` | 项目名称，非空白字符串。 |
| `repo_ref` | `string` | 可选仓库引用标识；未设置或置空时固定返回 `""`（不为 `null`）。 |
| `metadata` | `object` | 扩展 JSON 对象；未设置或置空时固定返回 `{}`（不为 `null`）。 |
| `created_at` | `string` | 创建时间，RFC 3339 UTC 字符串。 |
| `updated_at` | `string` | 最近更新时间，RFC 3339 UTC 字符串。 |

---

## 3. 接口细则

### 3.1 `POST /api/projects` — 创建项目

* **请求体（JSON Object）**：
  * `name`（`string`，**必填**）：去首尾空白后不能为空；传入空串、纯空白、`null` 或非字符串返回 `400 invalid_input`。
  * `id`（`string`，可选）：省略或 `""` 时由服务端自动生成 `prj_<24 位小写十六进制>`；若显式传入非空值，必须严格符合 `prj_<24 位小写十六进制>` 格式（否则 `400 invalid_input`），传入 `null` 返回 `400 invalid_input`。
  * `repo_ref`（`string`，可选）：默认 `""`；传入 `null` 返回 `400 invalid_input`。
  * `metadata`（`object`，可选）：必须为 JSON 对象（默认 `{}`）；传入 `null`、数组或标量返回 `400 invalid_input`。
* **请求示例**：
  ```json
  {
    "name": "Eri Core",
    "repo_ref": "wax0629/Eri",
    "metadata": {
      "lang": "go"
    }
  }
  ```
* **成功响应 (`201 Created`)**：
  ```http
  HTTP/1.1 201 Created
  Content-Type: application/json; charset=utf-8
  X-Eri-Event-Instance: eb_9f3a1c2d4e5f6a7b
  X-Eri-Snapshot-Seq: 0
  ```
  ```json
  {
    "id": "prj_019453c2a1b2c3d4e5f60708090a",
    "name": "Eri Core",
    "repo_ref": "wax0629/Eri",
    "metadata": {
      "lang": "go"
    },
    "created_at": "2026-12-11T04:00:00.123456Z",
    "updated_at": "2026-12-11T04:00:00.123456Z"
  }
  ```
* **典型错误**：
  * `400 invalid_input`：请求体为空、顶层 `null`、畸形 JSON、包含未知字段、尾随 token、`name` 缺失/空白、`id` 非法或 `metadata` 非对象。
  * `409 conflict`：指定的 `id` 已存在。
  * `413 request_too_large`：请求体超过 `1 MiB`。

---

### 3.2 `GET /api/projects` — 游标分页列出项目

按 `created_at ASC, id ASC` 确定性顺序返回持久化项目列表，使用 `project.id` 作为独占键游标。

* **查询参数**：
  * `marker`（可选 `string`）：上一页返回的 `next_marker`（即某条项目的 `id`），返回严格位于该条之后的记录；重复传参或找不到对应记录返回 `400 invalid_input`（`details.field = "marker"`）。
  * `limit`（可选 `int`）：单页最大条数，默认 `50`，允许范围 `1..200`；越界、非整数或重复传参返回 `400 invalid_input`（`details.field = "limit"`）。
* **成功响应 (`200 OK`)**：
  ```json
  {
    "items": [
      {
        "id": "prj_019453c2a1b2c3d4e5f60708090a",
        "name": "Eri Core",
        "repo_ref": "wax0629/Eri",
        "metadata": {
          "lang": "go"
        },
        "created_at": "2026-12-11T04:00:00.123456Z",
        "updated_at": "2026-12-11T04:00:00.123456Z"
      }
    ],
    "next_marker": "prj_019453c2a1b2c3d4e5f60708090a",
    "has_more": true
  }
  ```
  * 空结果集返回 `{"items":[],"next_marker":"","has_more":false}`，`items` 永不为 `null`。

---

### 3.3 `GET /api/projects/{project_id}` — 查询单个项目

* **路径参数**：`project_id` 不能为空或纯空白（如 `%20` 返回 `400 invalid_input`）。
* **成功响应 (`200 OK`)**：返回单个 `Project` DTO。
* **失败响应**：项目不存在时返回 `404 not_found`。

---

### 3.4 `PATCH /api/projects/{project_id}` — 局部更新项目

显式区分「未传」与「置空」，仅更新请求体中显式出现的字段，**严禁静默覆盖未传字段**；同一 `project_id` 上的并发 `PATCH` 串行执行读-改-写，避免不同字段相互覆盖。

* **路径参数**：`project_id` 不能为空或纯空白。
* **请求体（JSON Object）**：至少包含 `name`、`repo_ref`、`metadata` 之一（空对象 `{}` 或顶层 `null` 返回 `400 invalid_input`）：

| 字段 | 未传 | 显式置空 | 传入 `null` |
| :--- | :--- | :--- | :--- |
| `name` | 保留原值 | `""` 或纯空白返回 `400 invalid_input` | 返回 `400 invalid_input` |
| `repo_ref` | 保留原值 | 传 `""` 清空为 `""` | 返回 `400 invalid_input` |
| `metadata` | 保留原值 | 传 `{}` 整体替换为 `{}` | 返回 `400 invalid_input` |

> 说明：`metadata` 采用整对象替换语义（传 `{...}` 即以新对象覆盖旧对象，未传则完整保留原 `metadata`）。

* **请求示例（仅清空 `repo_ref`，保留 `name` 与 `metadata`）**：
  ```json
  {
    "repo_ref": ""
  }
  ```
* **成功响应 (`200 OK`)**：返回更新后的完整 `Project` DTO（`updated_at` 刷新，`created_at` 保持不变）。
* **典型错误**：
  * `400 invalid_input`：非法路径参数、空体/顶层 `null`、空对象 `{}`、未知字段、无效字段值或显式 `null`。
  * `404 not_found`：目标项目不存在。

---

### 3.5 `DELETE /api/projects/{project_id}` — 删除项目

* **路径参数**：`project_id` 不能为空或纯空白。
* **外键级联语义**：删除项目不会级联删除关联的会话（`sessions.project_id` 定义为 `ON DELETE SET NULL`），关联会话保留并将 `project_id` 置空。
* **成功响应 (`204 No Content`)**：响应体为空，仍附带 `X-Eri-Event-Instance` 与 `X-Eri-Snapshot-Seq` 响应头。
* **失败响应**：项目不存在时返回 `404 not_found`。

---

## 4. 错误码映射补充

除 [README.md §2.1](./README.md#21-稳定业务错误码映射表) 中的通用规则外，Projects 接口常见错误如下：

| HTTP 状态 | `error.code` | 触发场景 |
| :---: | :--- | :--- |
| `400` | `invalid_input` | 请求体/JSON 校验失败、`project_id` 空白、非法 `id`/`name`/`repo_ref`/`metadata`、空 `PATCH {}`、非法 `limit`/`marker` |
| `404` | `not_found` | `GET`/`PATCH`/`DELETE` 目标项目不存在，或 `/api/projects/{project_id}/*` 未匹配子路径 |
| `405` | `method_not_allowed` | 对 `/api/projects` 或 `/api/projects/{project_id}` 使用未支持的 HTTP 方法（附带 `Allow` 头） |
| `409` | `conflict` | `POST /api/projects` 传入已存在的 `id` |
| `413` | `request_too_large` | 请求体超过 `1 MiB` |
| `503` | `runtime_closed` | Runtime 或底层 SQLite Store 已关闭 |
