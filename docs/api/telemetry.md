# Eri Telemetry 与 Inspector 只读 API 契约

本文定义实际发包详细采集开关（`#7 U6`）与 Slice 3C Inspector 只读查询接口（用量五桶汇总、实际发包列表、四层分块清单与按需单块/整包脱敏原文还原）；遵循 [Eri HTTP / SSE API 通用契约](./README.md) 中的跨站写防护（`403 forbidden`）、`Content-Type: application/json` 校验（`415 unsupported_media_type`）、`1 MiB` 上限（`413 request_too_large`）、严格 JSON 解码及前置 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` 水位线头规范。

> **模块挂载与范围**：标准 `eri serve` 默认通过 `server.WithTelemetry(rec)` 装配 `pkg/modules/telemetry`（`GET /api/capabilities` 的 `modules` 包含 `"pkg/modules/telemetry"`）。未注入 `WithTelemetry` 时以下全部路由不挂载，走 `/api/*` 兜底返回 JSON `404 not_found`。

---

## 1. 端点总览

| 方法与路径 | 用途 | 成功状态码 |
| :--- | :--- | :---: |
| `GET /api/telemetry/settings` | 查询当前详细发包采集开关状态（默认 `true`） | `200 OK` |
| `PATCH /api/telemetry/settings` | 持久化开启或关闭详细发包采集开关 | `200 OK` |
| `GET /api/telemetry/usage` | 按会话/项目/全局与时间窗口聚合 5 桶 Token、三态费用与去重存储概况 | `200 OK` |
| `GET /api/telemetry/calls` | 按 `capture_seq` 倒序游标分页列出实际发包快照摘要 | `200 OK` |
| `GET /api/telemetry/calls/{call_id}` | 获取单次发包元数据与四层 `ContextManifest` 分块清单（不内联原文） | `200 OK` |
| `GET /api/telemetry/calls/{call_id}/raw` | 按需还原单个内容块原文（传 `chunk_hash`）或完整脱敏 HTTP 请求 | `200 OK` |

---

## 2. 端点详述

### 2.1 `GET /api/telemetry/settings` — 查询采集开关

读取 `telemetry_settings` 表中持久化的 `detail_capture_enabled` 状态（未显式配置时默认返回 `true`）：`{"detail_capture_enabled": true}`。

### 2.2 `PATCH /api/telemetry/settings` — 更新采集开关

请求体为 JSON 对象，必填布尔字段 `detail_capture_enabled`（缺失、`null`、非布尔或未知字段返回 `400 invalid_input`）。更新持久化至 `telemetry_settings` 表并跨重启生效；设为 `false` 后立即停止新发包写入，已录快照仍可读且不影响正常对话与计费。成功返回 `200 OK` 与 `{"detail_capture_enabled": <bool>}`。

### 2.3 `GET /api/telemetry/usage` — 五桶用量与费用多维汇总

只读聚合 SQLite `messages`（`role = 'assistant'`）及存在且记录了用量/费用的 `context_compactions` 记录，严格遵守 `#5 §3.2 #6` 计费不变量。

| 查询参数 | 必填 | 取值 | 说明 |
| :--- | :---: | :--- | :--- |
| `scope` | 否 | `session \| project \| global` | 省略时：传 `session_id` 默认 `session`，传 `project_id` 默认 `project`，否则默认 `global` |
| `session_id` | 条件必填 | `string` | `scope=session` 时必填；与 `project_id` 或 `scope=global` 互斥（冲突 `400`；不存在 `404`） |
| `project_id` | 条件必填 | `string` | `scope=project` 时必填；与 `session_id` 或 `scope=global` 互斥（冲突 `400`；不存在 `404`） |
| `window` | 否 | `today \| 7d \| all` | 默认 `all`；`today` 自当前 UTC 自然日 `00:00:00Z` 起，`7d` 为最近 `7×24h` |

响应字段：`{scope, session_id?, project_id?, window, total_calls, usage: {uncached_input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, has_cache_breakdown}, known_cost_usd, exact_cost_calls, estimated_cost_calls, unknown_cost_calls, by_purpose: [{purpose, calls, usage, known_cost_usd, exact_cost_calls, estimated_cost_calls, unknown_cost_calls}], by_model: [{provider, model, calls, usage, known_cost_usd, exact_cost_calls, estimated_cost_calls, unknown_cost_calls}], storage: <telemetry.StorageStats>}`。

* `cost_status == "unknown"` 或 `cost_usd == null` 仅计入 `unknown_cost_calls`，绝不当 `0` 混入 `known_cost_usd`。
* `usage.has_cache_breakdown` 仅在分组内存在至少一条真实缓存拆分上报时为 `true`；`by_purpose` 与 `by_model` 永不为 `null`。

### 2.4 `GET /api/telemetry/calls` — 实际发包快照列表

按 `capture_seq DESC` 游标分页列出 `WireCallRecord` 并附带 `detail_capture_enabled`。

| 查询参数 | 必填 | 类型 | 说明 |
| :--- | :---: | :--- | :--- |
| `session_id` / `run_id` | 否 | `string` | 按会话或 Run ID 精确过滤 |
| `step_no` | 否 | `integer >= 0` | 按步骤号精确过滤 |
| `purpose` / `provider` / `model` | 否 | `string` | 按用途、Provider 或模型过滤 |
| `before_capture_seq` | 否 | `integer > 0` | 倒序游标，返回 `capture_seq < before_capture_seq` 的更早记录 |
| `limit` | 否 | `integer (1..200)` | 每页条数，默认 `50`，最大 `200` |

响应体：`{"detail_capture_enabled": true, "items": [...], "has_more": false, "next_before_capture_seq": 42}`（无更多页时省略 `next_before_capture_seq`；`items` 永不为 `null`）。

### 2.5 `GET /api/telemetry/calls/{call_id}` — 单次发包与四层分块清单

返回指定 `call_id` 的 `{"call": <WireCallRecord>, "manifest": <ContextManifest>}`（包含四层分块清单、`request_diff` 与 `redaction_notes`，不内联大块原文）。不存在返回 `404 not_found`。

### 2.6 `GET /api/telemetry/calls/{call_id}/raw` — 单块或整包脱敏原文按需还原

可选查询参数 `chunk_hash`（64 位小写 hex）：

* **单块模式（传 `chunk_hash`）**：先校验 64 位小写 hex 格式（非法 `400 invalid_input`），再核验 `{call_id}` 存在且其 `manifest.blocks` 包含该 `content_hash`（不存在或跨 call 均返回 `404 not_found`），返回 `{"mode": "chunk", "call_id", "chunk_hash", "content_type", "byte_size", "estimated_tokens", "body_text"}`。
* **整包模式（未传 `chunk_hash`）**：调用 `ReconstructWireCall` 字节级重建完整脱敏请求，返回 `{"mode": "request", "call_id", "method", "url", "headers", "body_format", "body_sha256", "body_bytes", "body_text", "redaction_notes"}`。

---

## 3. 错误码映射汇总

| HTTP 状态 | `error.code` | 典型触发原因 |
| :---: | :--- | :--- |
| `400` | `invalid_input` | 非法 `scope`/`window`/互斥参数、`step_no < 0`、`before_capture_seq <= 0`、`limit` 越界、非法 `chunk_hash` 或 `PATCH` 请求体字段错误 |
| `403` | `forbidden` | 非安全写请求未通过跨站来源校验 |
| `404` | `not_found` | 未注入 `server.WithTelemetry`、目标 `session_id`/`project_id`/`call_id` 不存在，或 `chunk_hash` 不属于该 `call_id` |
| `405` | `method_not_allowed` | 路径匹配但 HTTP 方法不支持（附带 `Allow` 响应头） |
| `413` | `request_too_large` | 请求体超过 `1 MiB` |
| `415` | `unsupported_media_type` | 非安全写请求携带非 `application/json` 的 `Content-Type` |
| `503` | `runtime_closed` | Runtime、Telemetry Recorder 或 SQLite Store 已关闭 |
