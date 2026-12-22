# Eri 运行控制、Inbox 事件与 Runs / Actions 查询 API 契约

本文定义运行控制面写入口（提交用户消息、队列暂停/恢复、终结边界插话 `Steer`、会话/Run 精确中止 `Abort`）、`event_inbox` 事件撤回、立即切入与归属反查、`UNKNOWN` 崩溃中断动作人工核对，以及 `Run` / `Action` 历史查询接口。所有端点均挂载在 `/api/*` 下，严格遵循 [Eri HTTP / SSE API 通用契约](./README.md) 中的跨站写防护（`403 forbidden`）、`Content-Type: application/json` 校验（`415 unsupported_media_type`）、`1 MiB` 请求体上限（`413 request_too_large`）、严格 JSON 对象解码（拒绝顶层 `null`、未知字段与尾随 token）、统一错误信封、游标分页与前置 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` 水位线头规范（架构基线见 Issue `#5 §2.2 / §2.3 M2 & M5 / §3.2 #2 & #7`）。

---

## 1. 端点总览

| 方法与路径 | 用途 | 成功状态码 | 关联领域事件 |
| :--- | :--- | :---: | :--- |
| `POST /api/sessions/{session_id}/messages` | 幂等投递用户消息入 `event_inbox` | `202 Accepted` | `inbox.updated`（入队/后续认领）；`run.started`（认领拉起 Run） |
| `GET /api/inbox/{event_id}` | 只读反查单条 `event_inbox` 事件归属与状态 | `200 OK` | — |
| `POST /api/inbox/{event_id}/cancel` | 撤回待处理事件 | `200 OK` | `inbox.updated`（废弃） |
| `POST /api/inbox/{event_id}/expedite` | 保留待处理插话并立即打断当前 Run，或唤醒队列 | `200 OK` | `inbox.updated`（解绑、认领），异步 `run.finished` / `run.started` |
| `POST /api/sessions/{session_id}/pause` | 队列暂停接单（不影响已在途 Run） | `200 OK` | `session.updated` (`action: "paused"`) |
| `POST /api/sessions/{session_id}/resume` | 队列恢复接单并唤醒 Worker 池 | `200 OK` | `session.updated` (`action: "resumed"`) |
| `POST /api/sessions/{session_id}/steer` | 终结边界插话（合并活跃 Run / 排入下轮） | `202 Accepted` | `inbox.updated`（入队/消费/废弃）；可能续跑或触发下轮 Run |
| `POST /api/sessions/{session_id}/abort` | 主动取消指定会话当前活跃 Run | `200 OK` | 异步收敛时触发 `run.finished` (`status: "aborted"`) |
| `POST /api/runs/{run_id}/abort` | 按精确 `run_id` 主动取消活跃 Run | `200 OK` | 异步收敛时触发 `run.finished` (`status: "aborted"`) |
| `GET /api/sessions/{session_id}/runs` | 按 `created_at DESC, id DESC` SQL 游标分页列出 Runs | `200 OK` | — |
| `GET /api/runs/{run_id}` | 查询单个 Run 详情与用量摘要 | `200 OK` | — |
| `GET /api/runs/{run_id}/actions` | 查询 Run 下按 `(step_no, action_index)` 排序的 Actions | `200 OK` | — |
| `POST /api/actions/{action_id}/resolve` | 人工核对崩溃中断遗留的 `UNKNOWN` 动作（确认接受或丢弃拦截） | `200 OK` | `action.updated` |

---

## 2. 核心 DTO 结构（全 `snake_case`）

### 2.1 `SendMessageResponse`（`POST /api/sessions/{session_id}/messages`）

```json
{
  "event_id": "evt_019b1234567890abcdef1234",
  "idempotency_key": "msg-key-1",
  "session_id": "ses_019b1234567890abcdef1234",
  "status": "pending",
  "run_id": "",
  "deduplicated": false
}
```

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `event_id` | `string` | `event_inbox` 主键（`evt_<24hex>`），可用于断线后调用 `GET /api/inbox/{event_id}` 反查归属。 |
| `idempotency_key` | `string` | 本次投递使用的幂等键（未传时由服务端自动生成 `idem_<24hex>`）。 |
| `session_id` | `string` | 所属会话 ID。 |
| `status` | `string` | 事件生命周期状态：`"pending"` \| `"claimed"` \| `"discarded"`。 |
| `run_id` | `string` | 认领该事件的 Run ID；尚处于 `"pending"` 且未绑定 Run 时为 `""`，已认领或重复重试命中已结束 Run 时非空。 |
| `deduplicated` | `boolean` | 首次写入返回 `false`；同会话同类型重复键重试返回 `true`（不重复入队或拉起新 Run）。 |

### 2.2 `SteerResponse`（`POST /api/sessions/{session_id}/steer`）

```json
{
  "disposition": "merged_active_run",
  "event_id": "evt_019b1234567890abcdef5678",
  "idempotency_key": "steer-key-1",
  "session_id": "ses_019b1234567890abcdef1234",
  "run_id": "run_019b1234567890abcdef1234",
  "duplicate": false,
  "event_status": "pending"
}
```

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `disposition` | `string` | 路由结果：<br>• `"merged_active_run"`：已并入当前活跃 Run（或重试命中已被此前 Run 认领的事件）；<br>• `"queued_next_run"`：当前无活跃可合并 Run，已入 `event_inbox` 排队等待或合并触发下轮 Run；<br>• `"discarded"`：同键重试命中了已撤回或因所属 Run 失败/中止而废弃的 `steer` 事件，不会自动拉起新 Run。 |
| `event_id` | `string` | `event_inbox` 主键（`evt_<24hex>`）。 |
| `idempotency_key` | `string` | 本次插话使用的幂等键。 |
| `session_id` | `string` | 所属会话 ID。 |
| `run_id` | `string` | 关联 Run ID（`merged_active_run` 时非空，未绑定时为 `""`，包括排队期间撤回的事件）。 |
| `duplicate` | `boolean` | 首次写入返回 `false`；同键重复重试返回 `true`。 |
| `event_status` | `string` | `event_inbox` 持久化状态：`"pending"` \| `"claimed"` \| `"discarded"`。配合 `disposition` 与 `duplicate`，超时重试方能准确区分「刚合并进活跃队列（`pending`）」「已被推理步骤消费（`claimed`）」与「已撤回或因原 Run 中止/失败被废弃（`discarded`）」。 |

### 2.3 `InboxEvent`（`GET /api/inbox/{event_id}`）

```json
{
  "event_id": "evt_019b1234567890abcdef1234",
  "idempotency_key": "msg-key-1",
  "session_id": "ses_019b1234567890abcdef1234",
  "type": "user_message",
  "status": "claimed",
  "run_id": "run_019b1234567890abcdef1234",
  "created_at": "2026-12-12T10:00:00.000000000Z",
  "claimed_at": "2026-12-12T10:00:00.050000000Z",
  "discarded_at": null
}
```

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `event_id` | `string` | 事件主键（`evt_<24hex>`）。 |
| `idempotency_key` | `string` | 唯一幂等键。 |
| `session_id` | `string` | 事件所属会话 ID。 |
| `type` | `string` | 事件类型（如 `"user_message"`、`"steer"`、定时器事件类型等）。 |
| `status` | `string` | 当前状态：`"pending"` \| `"claimed"` \| `"discarded"`。 |
| `run_id` | `string` | 认领或关联废弃的 Run ID；未绑定时为 `""`。 |
| `created_at` | `string` | 入队时间（RFC 3339 UTC）。 |
| `claimed_at` | `string \| null` | 被 Run 认领的时间（RFC 3339 UTC）；未认领时为 `null`。 |
| `discarded_at` | `string \| null` | 主动撤回或因所属 Run 中止/失败而废弃的时间（RFC 3339 UTC）；未废弃时为 `null`。 |

### 2.4 `Run` 响应对象

```json
{
  "id": "run_019b1234567890abcdef1234",
  "session_id": "ses_019b1234567890abcdef1234",
  "parent_run_id": "",
  "tool_profile": "full",
  "status": "completed",
  "current_step": 2,
  "epoch": 1,
  "stop_reason": "stop",
  "error_message": "",
  "usage_total": {
    "tokens": {
      "uncached_input_tokens": 1200,
      "cache_read_tokens": 0,
      "cache_write_tokens": 0,
      "output_tokens": 300,
      "reasoning_tokens": 0
    },
    "cost": {
      "cost_usd": null,
      "status": "unknown"
    },
    "known_cost_usd": 0,
    "unknown_cost_count": 1,
    "main_cache_read_tokens": 0,
    "main_cache_input_tokens": 0,
    "main_cache_hit_rate": null,
    "call_count": 1
  },
  "metadata": {},
  "started_at": "2026-12-12T10:00:00.050000000Z",
  "created_at": "2026-12-12T10:00:00.040000000Z",
  "updated_at": "2026-12-12T10:00:02.100000000Z",
  "finished_at": "2026-12-12T10:00:02.100000000Z"
}
```

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `id` | `string` | Run 唯一 ID（`run_<24hex>`）。 |
| `session_id` | `string` | 所属会话 ID。 |
| `parent_run_id` | `string` | 父 Run ID（无父 Run 时为 `""`）。 |
| `tool_profile` | `string` | 工具可见档位（`"full"` \| `"dream"` \| `"readonly"`）。 |
| `status` | `string` | 5 态生命周期：`"queued"` \| `"running"` \| `"completed"` \| `"aborted"` \| `"failed"`。 |
| `current_step` | `integer` | 当前推进步骤序号（`>= 0`）。 |
| `epoch` | `integer` | 单调递增租约代际（`>= 0`）。 |
| `stop_reason` | `string` | 终止原因（`""` \| `"stop"` \| `"toolUse"` \| `"length"` \| `"aborted"` \| `"error"`）。 |
| `error_message` | `string` | 失败或中止原因摘要，无错误时为 `""`；当两级压缩无净收益或仍超模型硬上限触发熔断时，固定以 `context_exhausted:` 为前缀（终止本次 Run 且不锁死会话，引导 `/handoff`、`/fork` 或切大窗模型）。 |
| `usage_total` | `object` | 5 桶汇总用量与三态计费：<br>• 遵循 Issue `#5 §3.2 #6`：任一调用缺少用量或单价时，`cost.status = "unknown"` 且 `cost.cost_usd = null`（绝不按 `0` 混算），`known_cost_usd` 保留已知小计；<br>• 已有用量但费用状态缺失时，保留 token、调用次数与已知小计，费用按未知处理。全零初始汇总返回精确零费用。<br>• 无主循环缓存拆分上报时，`main_cache_hit_rate` 固定为 `null`。 |
| `metadata` | `object` | 扩展 JSON 对象，默认 `{}`，永不为 `null`。 |
| `started_at` | `string \| null` | 开始运行时间（RFC 3339 UTC），未启动时为 `null`。 |
| `created_at` | `string` | 创建时间（RFC 3339 UTC）。 |
| `updated_at` | `string` | 最近更新时间（RFC 3339 UTC）。 |
| `finished_at` | `string \| null` | 终结时间（RFC 3339 UTC），未终结时为 `null`。 |

### 2.5 `Action` 响应对象

```json
{
  "id": "act_019b1234567890abcdef1234",
  "run_id": "run_019b1234567890abcdef1234",
  "session_id": "ses_019b1234567890abcdef1234",
  "message_id": "msg_019b1234567890abcdef1234",
  "step_no": 1,
  "action_index": 0,
  "tool_use_id": "call_1",
  "tool_name": "bash",
  "resolved_target": "make test",
  "args_json": {"cmd": "make test"},
  "side_effect": true,
  "state": "UNKNOWN",
  "result_summary": "",
  "error_message": "run interrupted by unexpected process termination before completion",
  "result_content": "",
  "result_is_error": false,
  "result_media": null,
  "result_metadata": {},
  "blob_path": "",
  "edit_diff_ref": "",
  "started_at": "2026-12-12T10:00:01.000000000Z",
  "finished_at": "2026-12-12T10:00:02.000000000Z",
  "created_at": "2026-12-12T10:00:00.900000000Z",
  "updated_at": "2026-12-12T10:00:02.000000000Z"
}
```

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `id` | `string` | Action 唯一 ID（`act_<24hex>`）。 |
| `run_id` / `session_id` / `message_id` | `string` | 不可变执行快照关联标识。 |
| `step_no` / `action_index` | `integer` | 所属推理步号与步内 0-based 调用顺序。 |
| `tool_use_id` / `tool_name` / `resolved_target` | `string` | 不可变工具调用 ID、工具名与解析后的目标（如路径或 `server/tool`）。 |
| `args_json` | `object` | 不可变参数 JSON 对象（默认 `{}`）。 |
| `side_effect` | `boolean` | 不可变副作用标记；`true` 表示含副作用，`false` 表示严格只读。 |
| `state` | `string` | 5 态执行状态：`"pending"` \| `"running"` \| `"ACCEPTED"` \| `"BLOCKED"` \| `"UNKNOWN"`。 |
| `result_summary` / `error_message` | `string` | 摘要与错误信息（无内容时为 `""`）。 |
| `result_content` / `result_is_error` | `string` / `boolean` | 内联输出正文（超限落盘后清空并写入 `blob_path`）及是否为错误结果。 |
| `result_media` | `object \| null` | 多模态输出载荷（无媒体时为 `null`）。 |
| `result_metadata` | `object` | 工具附加键值元数据（无数据时为 `{}`，永不为 `null`）。 |
| `blob_path` / `edit_diff_ref` | `string` | 大输出外部化文件路径与编辑 Diff 归档引用。 |
| `started_at` / `finished_at` / `created_at` / `updated_at` | `string \| null` | 时间戳（RFC 3339 UTC；`started_at` / `finished_at` 未发生时为 `null`）。 |

> **`UNKNOWN` 只读展示与显式人工核对语义（Issue `#5 §3.2 #2`）**：当进程在 `side_effect = true` 的 Action 处于 `running` 期间发生强杀或崩溃，重启恢复**严禁自动重跑**，而是将该 Action 标为 `UNKNOWN` 并将所属 Run 置为 `failed`。`GET /api/runs/{run_id}/actions` 对 `UNKNOWN` 状态提供只读展示（保留完整不可变参数快照、目标与中断原因），绝不在查询阶段修改任何状态；人工在工作台核对磁盘/外部副作用实际结果后，再通过 [`POST /api/actions/{action_id}/resolve`](#39-post-apiactionsaction_idresolve--unknown-动作人工核对) 显式落库为 `ACCEPTED` 或 `BLOCKED`。

---

## 3. 端点详述

### 3.1 `POST /api/sessions/{session_id}/messages` — 提交用户消息入队

调用 `Runtime.SendUserMessage` 将用户消息幂等写入 `event_inbox`（若会话未暂停，将唤醒调度器 Worker 认领并拉起或合并进 Run；历史消息读取接口见 [sessions.md §3.6](./sessions.md#36-get-apisessionssession_idmessages--历史消息游标分页)）。

#### 请求体（JSON Object）

| 字段 | 必填 | 类型 | 校验规则 |
| :--- | :---: | :--- | :--- |
| `idempotency_key` | 否 | `string` | 省略或 `""` 时服务端生成唯一键 `idem_<24hex>`；传入 `null`、纯空白或含控制字符返回 `400 invalid_input`。 |
| `text` | 条件必填 | `string` | 纯文本用户输入（去首尾空白后必须非空；不可传 `null`）。**与 `blocks` 严格互斥**。 |
| `blocks` | 条件必填 | `array` | 结构化用户输入块数组（必须非空；不可传 `null`）。**与 `text` 严格互斥**。 |
| `thinking_level` | 否 | `string` | 可选单轮思考强度覆盖（`""` \| `"off"` \| `"low"` \| `"medium"` \| `"high"` \| `"xhigh"` \| `"max"` \| `"ultra"`；传 `null` 或非法值返回 `400 invalid_input`）。省略或 `""` 时回退到会话级 `thinking_level`，再回退到模型 `default_thinking`；多条消息合批认领时取最后一条非空值；执行时经 `ClampThinkingLevel` 按目标模型能力安全降级（非推理模型自动为 `"off"`，未映射档位向下钳位）。 |

#### `text` 与 `blocks` 互斥规则与外部块安全白名单
1. **`text` 与 `blocks` 二选一**：同一请求中同时出现 `text` 与 `blocks` 字段（即使其中一个为空串 `""` 或空数组 `[]`），或两者均未提供，一律返回 `400 invalid_input`。
2. **外部提交块类型严格白名单**：`blocks` 数组元素**仅允许**用户输入块类型 `"text"` 与 `"media"`，**严禁**伪造内部推理或工具块（如 `"tool_use"`、`"tool_result"`、`"thinking"`、`"redacted_thinking"` 或未知类型 / `null` 元素）：
   * `type: "text"`：必须包含非空白 `text` 字符串，且禁止附带 `signature`、`redacted_data`、`tool_use_id`、`tool_name`、`tool_input`、`thought_signature`、`tool_output`、`is_error`、`media` 等非文本字段；
   * `type: "media"`：必须包含非空 `media` 对象且至少提供非空白 `url` 或非空 `data`（若提供 `mime`/`url`，不可为 `null`、空串或纯空白），且禁止附带 `text` 及任何上述内部字段；
   * 块及其 `media` 对象拒绝未知字段。禁用字段即使显式传入零值或 `null` 也会被拒绝。违反上述任一规则返回 `400 invalid_input`（`details.field = "blocks"`）。

#### 幂等、跨重启/结束后重试与冲突语义
* **媒体入队**：`202` 表示事件已接收，不保证模型能处理图片。建议为内联数据提供正确的 `mime`，缺少时部分适配器会跳过该图片。
* **同键同会话同类型重试**返回 **`202 Accepted`**，携带 `deduplicated: true` 和当前状态。已认领的消息保留 `status: "claimed"` 和准确的 `run_id`，即使关联 Run 已结束也不会重复触发新 Run。
* **跨会话或跨类型复用键**：同一 `idempotency_key` 若已被其他 `session_id` 占用，或已被同会话下的不同事件类型（如 `steer`）占用，服务端返回 **`409 conflict`**。
* **目标会话不存在**：返回 `404 not_found`。
* **撤回后重试**沿用原幂等键会返回 `deduplicated: true` 和 `status: "discarded"`。重新发送编辑后的草稿应使用新键。

#### 示例

```http
POST /api/sessions/ses_019b1234567890abcdef1234/messages HTTP/1.1
Content-Type: application/json

{
  "idempotency_key": "web-msg-01",
  "text": "请检查 store 测试覆盖率"
}
```

```http
HTTP/1.1 202 Accepted
Content-Type: application/json; charset=utf-8
X-Eri-Event-Instance: eb_9f3a1c2d4e5f6a7b
X-Eri-Snapshot-Seq: 10

{
  "event_id": "evt_019b1234567890abcdef1234",
  "idempotency_key": "web-msg-01",
  "session_id": "ses_019b1234567890abcdef1234",
  "status": "pending",
  "run_id": "",
  "deduplicated": false
}
```

---

### 3.2 `GET /api/inbox/{event_id}` — 只读反查 Inbox 事件归属

客户端在发送消息或 `Steer` 后若发生网络断线、错过 SSE 中的 `inbox.updated` 认领帧或 `resync_required`，应通过 `POST` 响应记录的 `event_id` 调用本接口精确反查事件归属与最新状态（`pending` / `claimed` / `discarded`、`run_id` 与时间戳），**绝不靠“猜会话最新 Run”恢复归属**。

* **路径参数**：`event_id` 不能为空、含空白或控制字符（非法返回 `400 invalid_input`）。
* **成功响应 (`200 OK`)**：返回 `InboxEvent` 对象（见第 2.3 节）。
* **失败响应**：`event_id` 不存在返回 `404 not_found`。

#### 3.2.1 `POST /api/inbox/{event_id}/cancel` — 撤回

请求体必须为 JSON 空对象 `{}`。允许撤回活跃 Run 等待并入的插话，也允许撤回排队中或暂停期间的 `user_message` 和 `steer`。撤回后保持原事件 ID 和幂等键。响应的 `event` 与第 2.3 节结构相同，不含消息正文。

* 首次从 `pending` 改为 `discarded` 时返回 `canceled: true`，从内存队列移除该条并广播一次 `inbox.updated`。
* 已 `discarded` 时返回 `canceled: false`，保留原废弃时间。已 `claimed` 时返回 `409 invalid_transition`。事件不存在时返回 `404 not_found`。

```http
POST /api/inbox/evt_019b1234567890abcdef5678/cancel HTTP/1.1
Content-Type: application/json

{}
```

```http
HTTP/1.1 200 OK
Content-Type: application/json; charset=utf-8

{
  "canceled": true,
  "event": {
    "event_id": "evt_019b1234567890abcdef5678",
    "idempotency_key": "steer-key-1",
    "session_id": "ses_019b1234567890abcdef1234",
    "type": "steer",
    "status": "discarded",
    "run_id": "run_019b1234567890abcdef1234",
    "created_at": "2026-12-12T10:00:01Z",
    "claimed_at": null,
    "discarded_at": "2026-12-12T10:00:02Z"
  }
}
```

#### 3.2.2 `POST /api/inbox/{event_id}/expedite` — 立即打断并切入

请求体必须为 JSON 空对象 `{}`。沿用原事件，客户端无需另发 `abort` 或重新提交消息。响应的 `event` 是事务提交时的第 2.3 节快照。后续归属可通过 `inbox.updated` 或 GET 反查。

| `disposition` | `aborted_run_id` | 行为 |
| --- | --- | --- |
| `expedited` | 本次请求打断的 Run ID | 原子解绑旧 Run 的所有待处理插话，逐条广播 `pending` 更新并取消旧 Run。旧 Run 异步落盘 `aborted` 后，Worker 按原 FIFO 和批次上限认领，可能分多轮处理。 |
| `already_claimed` | `""` | 步骤边界或 Worker 已认领，返回 `claimed` 事件，保留当前 Run。 |
| `queued` | `""` | 无可打断的 Run，或之前已请求切入但目标仍在排队。保持 `pending`、清空目标绑定并唤醒 Worker，重试不会打断后续 Run。 |

* 事件不存在返回 `404 not_found`。
* 事件已废弃，或仍待处理且绑定的 Run 已开始中止或失败清理时，返回 `409 invalid_transition`。此时保留原绑定，由原 Run 的终结事务废弃插话。
* 其余事件所属队列暂停时返回 `409 conflict`。会话已归档时，待处理事件也返回 `409 conflict`，保留队列和当前 Run，解除归档后可重试。

```http
POST /api/inbox/evt_019b1234567890abcdef5679/expedite HTTP/1.1
Content-Type: application/json

{}
```

```http
HTTP/1.1 200 OK
Content-Type: application/json; charset=utf-8

{
  "disposition": "expedited",
  "aborted_run_id": "run_019b1234567890abcdef1234",
  "event": {
    "event_id": "evt_019b1234567890abcdef5679",
    "idempotency_key": "steer-key-2",
    "session_id": "ses_019b1234567890abcdef1234",
    "type": "steer",
    "status": "pending",
    "run_id": "",
    "created_at": "2026-12-12T10:00:03Z",
    "claimed_at": null,
    "discarded_at": null
  }
}
```

---

### 3.3 `POST /api/sessions/{session_id}/pause` & `POST /api/sessions/{session_id}/resume` — 队列暂停与恢复接单

分别调用 `Runtime.PauseSession` 与 `Runtime.ResumeSession`，控制该会话是否允许调度器认领新的 `event_inbox` 积压事件。

> **语义边界**：`pause` 与 `resume` 仅表示**「队列暂停 / 恢复接单」**。调用 `pause` **不会中断或影响已在途运行的 Run**，仅阻止在途 Run 结束后继续从未认领队列中拉起新 Run；`resume` 将清除 `paused` 标记并立即唤醒 Worker 池合并认领队列中等待的事件。

* **请求体**：支持无请求体或空 JSON 对象 `{}`；传入顶层 `null`、非 JSON 对象或未知字段返回 `400 invalid_input`。
* **幂等与并发**：重复 `pause` 或 `resume` 幂等返回当前 `Session`（不递增 `version`）；若并发修改冲突返回 `409 conflict`；会话不存在返回 `404 not_found`。
* **成功响应 (`200 OK`)**：返回最新 `Session` DTO（结构同 [sessions.md §2.1](./sessions.md#21-session-响应对象)，并在状态实际变更时广播 `session.updated`）。

---

### 3.4 `POST /api/sessions/{session_id}/steer` — 终结边界插话

调用 `Runtime.Steer` 幂等提交 `type = "steer"` 事件并原子路由，保证在 Run `stop` / `BeforeRunEnd` 终结边界达到「恰好处理一次」（Issue `#5 §3.2 #7`）。

* **请求体**：与 `POST /api/sessions/{session_id}/messages` 完全一致（支持 `idempotency_key`、`text` 或 `blocks` 及可选 `thinking_level`，`text`/`blocks` 同传互斥且仅允许 `"text"` / `"media"` 块；并入活跃 Run 的 `steer` 若携带非空 `thinking_level`，会更新该 Run 后续推理步骤的目标思考强度；跨会话或与 `user_message` 跨类型复用键返回 `409 conflict`；会话不存在返回 `404 not_found`）。
* **成功响应 (`202 Accepted`)**：返回 `SteerResponse`（见第 2.2 节），完整暴露三种 `disposition` 与 `event_status`：
  * **`merged_active_run`**：当前有活跃 Run 未进入终结提交，插话已并入该 Run 队列将在本步/下步入口消费（首次 `duplicate: false, event_status: "pending"`；已被消费后重试 `duplicate: true, event_status: "claimed"`）；
  * **`queued_next_run`**：当前无活跃可合并 Run，已落盘 `event_inbox` 等待或拉起下一次 Run（`event_status: "pending"`）；
  * **`discarded`**：同键重试命中了已撤回或因原 Run `aborted` / `failed` 而废弃的插话记录（`duplicate: true, event_status: "discarded"`，`run_id` 未绑定时为空串，不会再次触发新 Run）。

---

### 3.5 `POST /api/sessions/{session_id}/abort` & `POST /api/runs/{run_id}/abort` — 精确取消活跃 Run

* **`POST /api/sessions/{session_id}/abort`**：
  * 先校验 `session_id` 存在（不存在返回 `404 not_found`），请求体为空或 `{}`；
  * 当调度器已认领 Run 但尚未注册活跃槽位时，两个取消入口都会等待本次交接完成后再匹配。调用 `Runtime.AbortSession` 取消该会话当前活跃 Run（若会话空闲或 Run 已进入终结提交阶段，`aborted` 返回 `false`）；
  * 成功响应 (`200 OK`)：
    ```json
    {
      "session_id": "ses_019b1234567890abcdef1234",
      "aborted": true
    }
    ```
* **`POST /api/runs/{run_id}/abort`**：
  * 先校验 `run_id` 存在（不存在返回 **`404 not_found`**），请求体为空或 `{}`；
  * 调用 `Runtime.AbortRun` 精确匹配内存中活跃槽位的 `run_id` 触发取消——若该 Run 已结束而同会话已有新的后续 Run 正在运行，本接口返回 `aborted: false`，**绝不误杀同会话的新 Run**；
  * 成功响应 (`200 OK`)：
    ```json
    {
      "run_id": "run_019b1234567890abcdef1234",
      "session_id": "ses_019b1234567890abcdef1234",
      "aborted": true
    }
    ```

---

### 3.6 `GET /api/sessions/{session_id}/runs` — Runs SQL 游标分页

先校验 `session_id` 存在（不存在返回 `404 not_found`），再通过 SQLite keyset 分页按 **`created_at DESC, id DESC`** 稳定顺序返回该会话下的 Run 列表（最新创建的 Run 置顶）；空结果返回 `{"items":[],"next_marker":"","has_more":false}`。

* **查询参数**：
  * `marker`（可选 `string`）：上页 `next_marker` 返回的稳定 `run.id`（独占游标）。若非空且在当前会话下不存在，返回 `400 invalid_input`（`details.field = "marker"`）。
  * `limit`（可选 `integer`）：单页条数，默认 `50`，允许范围 `1..200`。
* **成功响应 (`200 OK`)**：返回 `PageResponse[Run]`（`items` 为 `Run` 对象数组，永不为 `null`）。

---

### 3.7 `GET /api/runs/{run_id}` — 查询单个 Run 详情

* **路径参数**：`run_id` 非空且不含空白/控制字符（非法返回 `400 invalid_input`）。
* **成功响应 (`200 OK`)**：返回单个 `Run` DTO（见第 2.4 节）。
* **失败响应**：`run_id` 不存在返回 `404 not_found`。

---

### 3.8 `GET /api/runs/{run_id}/actions` — 查询 Run 的 Actions 快照与状态

先校验 `run_id` 存在（不存在返回 `404 not_found`），再按 **`(step_no ASC, action_index ASC)`** 稳定顺序返回该 Run 下的全部 Action 记录（含不可变执行快照、状态及结果引用）。

* **成功响应 (`200 OK`)**：
  ```json
  {
    "run_id": "run_019b1234567890abcdef1234",
    "actions": []
  }
  ```
  `actions` 数组永不为 `null`（空结果时为 `[]`）。当某条记录的 `state` 为 `"UNKNOWN"` 时，表示崩溃前执行中的副作用调用状态未决且未自动重跑，供只读核对并通过 `POST /api/actions/{action_id}/resolve` 显式确认。

---

### 3.9 `POST /api/actions/{action_id}/resolve` — `UNKNOWN` 动作人工核对

调用 `Runtime.ResolveUnknownAction` 对崩溃恢复遗留的 `state = "UNKNOWN"` 副作用动作进行原子人工核对（Issue `#5 §3.2 #2`），绝不自动重跑原工具，落库后同步通过 `EventBus` 广播 `action.updated` 事件。

#### 路径参数
* `action_id`（必填 `string`）：目标 Action 主键（非空且不含空白或控制字符；非法返回 `400 invalid_input`）。

#### 请求体（JSON Object）

| 字段 | 必填 | 类型 | 校验规则 |
| :--- | :---: | :--- | :--- |
| `decision` | 是 | `string` | 仅接受严格枚举值 `"accepted"` 或 `"discarded"`；缺失、`null`、空白或任何其他值一律返回 `400 invalid_input`（`details.field = "decision"`）。 |
| `note` | 否 | `string` | 可选人工核对备注（忽略首尾空白；传 `null` 或含 NUL `\u0000` 字节返回 `400 invalid_input`，`details.field = "note"`）。 |

> 严格拒绝空请求体、顶层 `null`、未声明的未知字段以及尾随 token（统一返回 `400 invalid_input`）。

#### 状态转移与落库语义
* **`decision = "accepted"`**（`UNKNOWN → ACCEPTED`）：确认中断前的副作用已生效或可接受。`result_is_error = false`，`result_summary` 写入去空白后的 `note`（未传或纯空白时使用默认 `"manually confirmed as accepted"`），`error_message = ""`；若 `blob_path == ""`，同步更新 `result_content`。
* **`decision = "discarded"`**（`UNKNOWN → BLOCKED`）：拒绝/跳过该未决副作用动作。`result_is_error = true`，`error_message` 写入去空白后的 `note`（未传或纯空白时使用默认 `"manually discarded after crash"`），`result_summary = ""`；若 `blob_path == ""`，同步更新 `result_content`。
* **核对元数据（`result_metadata`）**：原子写入 `"resolution_decision"`（`"accepted"` / `"discarded"`）、`"resolved_at"`（RFC 3339 UTC），以及非空备注时的 `"resolution_note"`；同步刷新 `finished_at` 与 `updated_at`。
* **非 `UNKNOWN` 保护**：若目标 Action 当前处于 `pending`、`running`、`ACCEPTED` 或 `BLOCKED`（含重复核对同一条已完成核对的记录），原子拒绝并返回 **`409 invalid_transition`**；`action_id` 不存在返回 **`404 not_found`**。

#### 示例

```http
POST /api/actions/act_019b1234567890abcdef1234/resolve HTTP/1.1
Content-Type: application/json

{
  "decision": "accepted",
  "note": "verified generated file on disk"
}
```

```http
HTTP/1.1 200 OK
Content-Type: application/json; charset=utf-8
X-Eri-Event-Instance: eb_9f3a1c2d4e5f6a7b
X-Eri-Snapshot-Seq: 24

{
  "id": "act_019b1234567890abcdef1234",
  "run_id": "run_019b1234567890abcdef1234",
  "session_id": "ses_019b1234567890abcdef1234",
  "message_id": "msg_019b1234567890abcdef1234",
  "step_no": 1,
  "action_index": 0,
  "tool_use_id": "call_1",
  "tool_name": "write",
  "resolved_target": "output.txt",
  "args_json": {"path": "output.txt", "content": "ok"},
  "side_effect": true,
  "state": "ACCEPTED",
  "result_summary": "verified generated file on disk",
  "error_message": "",
  "result_content": "verified generated file on disk",
  "result_is_error": false,
  "result_media": null,
  "result_metadata": {
    "resolution_decision": "accepted",
    "resolution_note": "verified generated file on disk",
    "resolved_at": "2026-12-19T12:00:00.000000000Z"
  },
  "blob_path": "",
  "edit_diff_ref": "",
  "started_at": "2026-12-19T11:59:01.000000000Z",
  "finished_at": "2026-12-19T12:00:00.000000000Z",
  "created_at": "2026-12-19T11:59:00.900000000Z",
  "updated_at": "2026-12-19T12:00:00.000000000Z"
}
```

---

## 4. 错误码映射汇总

| HTTP 状态 | `error.code` | 典型触发原因 |
| :---: | :--- | :--- |
| `400` | `invalid_input` | 畸形 JSON、未知字段、尾随 token、空体/顶层 `null`、`text` 与 `blocks` 同传或均空、`blocks` 含非 `text`/`media` 块或夹带伪造内部字段、非法 `thinking_level`、非法 `decision`/`note`、非法路径参数、非法 `limit` 或无效/跨会话 `marker` |
| `403` | `forbidden` | 非安全写入请求未通过跨站来源校验 |
| `404` | `not_found` | `session_id`、`event_id`、`run_id` 或 `action_id` 不存在（含 `POST /api/runs/{run_id}/abort`、`GET /api/runs/{run_id}/actions` 与 `POST /api/actions/{action_id}/resolve`） |
| `405` | `method_not_allowed` | 路径存在但 HTTP Method 不受支持（附带 `Allow` 响应头） |
| `409` | `conflict` | 幂等键跨会话或跨类型冲突，`pause`/`resume` 并发乐观锁冲突，队列暂停时请求 `expedite` 或对已归档会话的待处理事件请求 `expedite` |
| `409` | `invalid_transition` | `cancel` 的目标已认领、`expedite` 的目标已废弃或仍绑定在中止/失败清理中的 Run 上且尚未认领，或 `POST /api/actions/{action_id}/resolve` 的目标不是 `UNKNOWN` 状态（含重复核对） |
| `413` | `request_too_large` | 请求体超过 `1 MiB` |
| `415` | `unsupported_media_type` | 非安全写入请求携带非 `application/json` 的 `Content-Type` |
| `503` | `runtime_closed` | Runtime 或 SQLite Store 已关闭 |
