# Eri Telemetry 设置 API 契约

本文定义实际发包详细采集开关（`#7 U6`）的 RESTful 查询与持久化更新接口；遵循 [Eri HTTP / SSE API 通用契约](./README.md) 中的跨站写防护（`403 forbidden`）、`Content-Type: application/json` 校验（`415 unsupported_media_type`）、`1 MiB` 上限（`413 request_too_large`）、严格 JSON 解码（拒绝空体、顶层 `null`、未知字段与尾随 token）及前置 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` 水位线头规范。

> **模块挂载与范围**：标准 `eri serve` 默认通过 `server.WithTelemetry(rec)` 装配 `pkg/modules/telemetry`（`GET /api/capabilities` 的 `modules` 包含 `"pkg/modules/telemetry"`）。未注入 `WithTelemetry` 时以下路由不挂载，走 `/api/*` 兜底返回 JSON `404 not_found`。Inspector 只读查询接口（calls / manifest / reconstruct）留待 `#192` 按前端真实字段另行暴露。

---

## 1. 端点总览

| 方法与路径 | 用途 | 成功状态码 |
| :--- | :--- | :---: |
| `GET /api/telemetry/settings` | 查询当前详细发包采集开关状态（默认 `true`） | `200 OK` |
| `PATCH /api/telemetry/settings` | 持久化开启或关闭详细发包采集开关 | `200 OK` |

---

## 2. 端点详述

### 2.1 `GET /api/telemetry/settings` — 查询采集开关

读取 `telemetry_settings` 表中持久化的 `detail_capture_enabled` 状态（未显式配置时默认返回 `true`）。

```json
{
  "detail_capture_enabled": true
}
```

### 2.2 `PATCH /api/telemetry/settings` — 更新采集开关

#### 请求体（JSON 对象）

| 字段 | 必填 | 类型 | 说明 |
| :--- | :---: | :--- | :--- |
| `detail_capture_enabled` | 是 | `boolean` | 缺失、`null`、非布尔值或含未知字段返回 `400 invalid_input` |

#### 持久化与生效语义
* 更新持久化落盘至 `state.db` 的 `telemetry_settings` 表，跨重启保持生效。
* 设为 `false` 后，立即停止向 `telemetry_wire_calls`、`telemetry_manifest_blocks` 与 `telemetry_content_chunks` 写入新的发包快照与内容块；已录快照保持可读，且不影响正常对话执行、消息历史、`usage`/计费统计与 Run 控制面。
* 成功返回 `200 OK` 与更新后的 `{"detail_capture_enabled": <bool>}`。

---

## 3. 错误码映射汇总

| HTTP 状态 | `error.code` | 典型触发原因 |
| :---: | :--- | :--- |
| `400` | `invalid_input` | 空体、畸形 JSON、顶层 `null`、未知字段、缺失或非布尔 `detail_capture_enabled` |
| `403` | `forbidden` | 非安全写请求未通过跨站来源校验 |
| `404` | `not_found` | 未注入 `server.WithTelemetry` |
| `405` | `method_not_allowed` | 路径匹配但 HTTP 方法不支持（附带 `Allow` 响应头） |
| `413` | `request_too_large` | 请求体超过 `1 MiB` |
| `415` | `unsupported_media_type` | 非安全写请求携带非 `application/json` 的 `Content-Type` |
| `503` | `runtime_closed` | Runtime、Telemetry Recorder 或 SQLite Store 已关闭 |
