# Eri 全局单连接 SSE 事件流契约（`GET /api/events`）

本文档定义 Eri 单连接全局 Server-Sent Events（SSE）端点 `GET /api/events` 的线协议、游标续接、三类 `resync_required` 控制帧及前端重连闭环（架构基线见 Issue `#5 §2.3 M5 / §3.2`，通用 HTTP/SSE 约定见 [docs/api/README.md](README.md)，游标决议见 Issue `#89`）。

---

## 1. 端点与建连参数

```http
GET /api/events
```

* Web 工作台每个页面仅维护 **1 条**全局 SSE 长连接；同时支持 `HEAD /api/events`（仅返回 `200 OK` 与 SSE 响应头后立即结束）。
* 其他 HTTP Method（如 `POST /api/events`）由统一信封中间件拦截，返回 `405 method_not_allowed` 与 `Allow: GET, HEAD`。
* 所有响应（含 `200` 流响应与 `400` / `405` / `503` 错误信封）均由 `/api/*` 中间件前置原子采样 `EventBus.SnapshotCursor()` 并附带 `X-Eri-Event-Instance` 与 `X-Eri-Snapshot-Seq` 响应头。

### 1.1 请求头与查询参数

| 来源 | 参数名 | 类型 | 说明 |
| :--- | :--- | :--- | :--- |
| Header | `Last-Event-ID` | `string` | 复合游标 `<instance_id>:<seq>`（如 `eb_9f3a1c2d4e5f6a7b:42`），由浏览器 `EventSource` 断线重连自动携带。 |
| Query | `after_seq` | `uint64` | 客户端已消费的最后全局事件序号（非负无符号整数）。 |
| Query | `instance_id` | `string` | 与 `after_seq` 配对的服务端 `EventBus` 实例标识（来自前置 HTTP 快照的 `X-Eri-Event-Instance`）。 |
| Query | `session_id` | `string` | 可选会话过滤 ID；设置后仅下发 `session_id` 匹配的领域事件（游标有效性仍按全局 `seq` 与 `instance_id` 判定）。 |

### 1.2 游标解析与 `Last-Event-ID` 优先级铁律

1. **`Last-Event-ID` 严格优先**：当请求头中存在非空 `Last-Event-ID` 时，服务端**严格以 `Last-Event-ID` 为准**，忽略 URL 中可能残留的旧 `after_seq` / `instance_id` 查询参数（保留 `session_id` 过滤参数）。
2. **纯实时模式**：未携带 `Last-Event-ID` 且未传（或传空）`after_seq` 时，订阅建连时刻之后的实时新事件（不回放历史缓冲）。
3. **实例号严格校验**：一旦携带了游标（来自 `Last-Event-ID` 或 `after_seq`），若 `instance_id` 缺失或与当前服务端 `EventBus.InstanceID()` 不匹配，服务端不会拒绝 HTTP 建连，而是升级 SSE 后立即下发 `resync_required (server_restarted)` 并干净关闭连接。

### 1.3 建连前置错误响应（不升级 SSE）

以下情况在升级 `text/event-stream` 之前拦截，直接返回标准 JSON 错误信封（`Content-Type: application/json; charset=utf-8`）：

| HTTP 状态 | `error.code` | 触发条件 |
| :---: | :--- | :--- |
| `400` | `invalid_input` | `Last-Event-ID` 不符合 `<instance_id>:<seq>` 格式；`after_seq` 非法/负值/重复；`instance_id` 含空白/冒号/重复；`session_id` 含空白或重复；查询串转义畸形 |
| `405` | `method_not_allowed` | 使用了 `GET`/`HEAD` 以外的 HTTP 方法 |
| `503` | `runtime_closed` | `Runtime` 或 `EventBus` 已关闭 / 正在停机 |

---

## 2. 响应头与 SSE 线协议格式

### 2.1 成功建连响应头

```http
HTTP/1.1 200 OK
Content-Type: text/event-stream; charset=utf-8
Cache-Control: no-cache, no-transform
Connection: keep-alive
X-Accel-Buffering: no
X-Eri-Event-Instance: eb_9f3a1c2d4e5f6a7b
X-Eri-Snapshot-Seq: 42
```

* **写超时策略与即时握手**：服务端在空闲等待期间通过 `http.NewResponseController(w).SetWriteDeadline(time.Time{})` 豁免服务器级写超时，避免长连接被误杀；在每次单帧写出与 `Flush` 时施加 **`10s`** 单帧写超时保护（写完立即清零），防止慢速或僵死客户端无限阻塞；写响应头后立即下发并 flush 初始注释帧 `: connected\n\n`，确保浏览器 `EventSource` 立即触发 `onopen`。
* **心跳保活**：默认每 `15s` 空闲期下发 `: keepalive\n\n` 并 flush；每次成功下发领域事件后会重置心跳计时。

### 2.2 线格式规范

#### 常规领域事件帧（`type != "resync_required"` 且 `seq > 0`）

每条事件必须携带复合游标 `id: <instance_id>:<seq>`，便于 `EventSource` 跨断线向服务端证明所属重启实例与消费位置：

```text
id: eb_9f3a1c2d4e5f6a7b:43
event: message.appended
data: {"instance_id":"eb_9f3a1c2d4e5f6a7b","seq":43,"type":"message.appended","timestamp":"2026-12-11T04:00:00Z","session_id":"ses_01abc","run_id":"run_01xyz","step_no":1,"data":{"message_id":"msg_01","metadata":{}}}

```

#### 带外重同步控制帧（`type == "resync_required"` 且 `seq == 0`）

* **绝不输出 `id:` 行**（避免浏览器 `EventSource` 将内部 `Last-Event-ID` 覆盖为 `0` 或错误游标）；
* 写出并立即 `Flush()` 后，服务端**干净关闭本次 HTTP 响应流**。

```text
event: resync_required
data: {"instance_id":"eb_new9876543210ab","seq":0,"type":"resync_required","timestamp":"2026-12-11T04:05:00Z","resync":{"reason":"server_restarted","requested_after_seq":43,"latest_seq":5,"oldest_buffered_seq":1,"expected_instance_id":"eb_9f3a1c2d4e5f6a7b","current_instance_id":"eb_new9876543210ab"}}

```

---

## 3. 事件信封与全部 9 种 `EventType`

每条帧的 `data:` 均为单行紧凑 JSON，与 `pkg/core/events.go` 中的 `core.Event` 1:1 对齐：

| 字段 | 类型 | 必填 | 说明 |
| :--- | :--- | :---: | :--- |
| `instance_id` | `string` | 是 | 当前服务端 `EventBus` 启动实例标识（`eb_...`）。 |
| `seq` | `uint64` | 是 | 领域事件从 `1` 起严格单调递增；`resync_required` 固定为 `0`。 |
| `type` | `string` | 是 | 9 种固定事件类型之一（见下表）。 |
| `timestamp` | `string` | 是 | RFC 3339 UTC 时间戳。 |
| `session_id` | `string` | 否 | 关联会话 ID（非会话事件或全局控制帧可省略）。 |
| `run_id` | `string` | 否 | 关联 Run ID。 |
| `step_no` | `int` | 否 | 1-based 步骤号；非步骤事件（`0`）省略。 |
| `stream` | `object` | 否 | 仅 `run.stream` 携带，对应 `model.StreamEvent`。 |
| `resync` | `object` | 否 | 仅 `resync_required` 携带，对应 `core.ResyncPayload`。 |
| `data` | `any` | 否 | 领域事件附加结构化 JSON 载荷（如无内容则省略）。 |

### 3.1 支持的 9 种 `EventType`

| `type` | 典型携带字段 | 语义说明 |
| :--- | :--- | :--- |
| `session.updated` | `session_id`, `data` | 会话元数据或生命周期变更（创建、标题、模型、思考强度、暂停/恢复、Fork 等）。 |
| `inbox.updated` | `session_id`, `run_id`, `data` | `event_inbox` 入队、认领或丢弃状态变化。 |
| `run.started` | `session_id`, `run_id`, `data` | Run 已被调度器认领并开始执行。 |
| `run.step.started` | `session_id`, `run_id`, `step_no`, `data` | Run 内新推理/工具执行步骤开始（`step_no >= 1`，含钳位后的生效 `thinking_level`）。 |
| `run.stream` | `session_id`, `run_id`, `step_no`, `stream` | 模型增量流式片段（`stream.type` 支持 `text_delta`、`thinking_delta`、`thinking_signature`、`redacted_thinking`、`tool_use_start`、`tool_use_delta`、`tool_use_end`、`usage`、`done`、`error`）。 |
| `message.appended` | `session_id`, `run_id`, `step_no`, `data` | 规范化 IR 消息已事务落盘到会话历史（`assistant` 消息含生效 `thinking_level`；`data.metadata` 与 `GET /api/sessions/{session_id}/messages` 及 SQLite `messages.metadata_json` 保持一致，默认 `{}`；升级后新落库的内核合成 `role = "user"` 消息携带 `{"synthetic": true, "source": "completion_check" \| "loop_hook" \| "length_continue" \| "handoff"}`，真人输入与 Steer 绝不设置 `synthetic: true` 或上述内部 `source`，旧版本既有不可变历史消息仍保持 `{}`）。 |
| `action.updated` | `session_id`, `run_id`, `step_no`, `data` | 工具动作状态变更（`pending` / `running` / `ACCEPTED` / `BLOCKED` / `UNKNOWN`）。 |
| `run.finished` | `session_id`, `run_id`, `step_no`, `data` | Run 达到终态（`completed` / `aborted` / `failed`）。 |
| `resync_required` | `seq=0`, `resync`, 可选 `session_id` | 带外重同步控制帧，指示客户端重拉 HTTP 快照并重新建连。 |

---

## 4. `resync_required` 三类原因与 `ResyncPayload`

`resync` 对象字段如下（对应 `core.ResyncPayload`）：

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `reason` | `string` | `"cursor_evicted"` \| `"server_restarted"` \| `"slow_consumer"` |
| `requested_after_seq` | `uint64` | 客户端请求的起始游标序号（实时订阅无游标时为 `0`）。 |
| `latest_seq` | `uint64` | 服务端当前已分配的最新全局序号。 |
| `oldest_buffered_seq` | `uint64` | 内存环形缓冲中最旧事件的序号（缓冲为空时为 `0`）。 |
| `expected_instance_id` | `string` | 客户端请求携带的 `instance_id`（未携带或 `slow_consumer` 时省略）。 |
| `current_instance_id` | `string` | 服务端当前活跃 `EventBus` 的 `instance_id`。 |

### 4.1 三种 `reason` 触发条件与示例

1. **`cursor_evicted`**：请求的 `requested_after_seq + 1 < oldest_buffered_seq`（或 `requested_after_seq < latest_seq` 且环形缓冲为空）。默认环形缓冲保留最近 `4096` 条事件。
   ```text
   event: resync_required
   data: {"instance_id":"eb_9f3a1c2d4e5f6a7b","seq":0,"type":"resync_required","timestamp":"2026-12-11T04:05:00Z","resync":{"reason":"cursor_evicted","requested_after_seq":1,"latest_seq":5000,"oldest_buffered_seq":905,"expected_instance_id":"eb_9f3a1c2d4e5f6a7b","current_instance_id":"eb_9f3a1c2d4e5f6a7b"}}

   ```
2. **`server_restarted`**：客户端携带了游标但 `instance_id` 缺失或与当前服务端不匹配，或同一实例下 `requested_after_seq > latest_seq`。
   ```text
   event: resync_required
   data: {"instance_id":"eb_new9876543210ab","seq":0,"type":"resync_required","timestamp":"2026-12-11T04:05:00Z","resync":{"reason":"server_restarted","requested_after_seq":42,"latest_seq":10,"oldest_buffered_seq":1,"expected_instance_id":"eb_old1234567890ab","current_instance_id":"eb_new9876543210ab"}}

   ```
3. **`slow_consumer`**：单个 SSE 订阅者的有界实时派发队列（默认容量 `256`）发生溢出；为保护全局 `EventBus` 与其他客户端零阻塞，丢弃滞后事件并向该慢连接下发控制帧后断流。
   ```text
   event: resync_required
   data: {"instance_id":"eb_9f3a1c2d4e5f6a7b","seq":0,"type":"resync_required","timestamp":"2026-12-11T04:05:00Z","resync":{"reason":"slow_consumer","requested_after_seq":0,"latest_seq":300,"oldest_buffered_seq":1,"current_instance_id":"eb_9f3a1c2d4e5f6a7b"}}

   ```

---

## 5. 前端推荐接续与重同步闭环（含 P0 半句文本边界）

1. **首次加载（HTTP 快照 + 记录水位线）**：
   前端拉取 HTTP 快照接口（如项目/会话列表与当前会话消息），从响应头原子读取 `X-Eri-Event-Instance`（记为 `I`）与 `X-Eri-Snapshot-Seq`（记为 `S`）。
2. **建连全局 SSE**：
   使用 `new EventSource("/api/events?after_seq=" + S + "&instance_id=" + encodeURIComponent(I))`（需要过滤单会话时可附加 `&session_id=...`）。
   即使拉快照至建连期间发生并发写入，服务端也会从环形缓冲无损补发 `S+1` 起的所有增量事件；客户端按实体 ID / `seq` 幂等合并即可。
3. **常规短断线自动续接**：
   `EventSource` 在网络抖动后自动重连时会沿用原 URL，但同时在 HTTP 请求头附带更近的 `Last-Event-ID: <I>:<last_seq>`。服务端严格优先读取 `Last-Event-ID`，从 `last_seq + 1` 无损补发 `run.stream` 与其他事件。
4. **收到 `resync_required` 后的兜底恢复**：
   客户端监听自定义 `resync_required` 事件；收到后立即调用 `es.close()`（阻止浏览器用旧 URL 死循环重连），清理基于旧实例的未落盘流式草稿状态，重新执行第 1 步拉取最新 HTTP 快照与 `(I', S')`，再以新游标重建 `EventSource`。
5. **P0 半句流式文本边界（#89 决议 4B）**：
   P0 阶段服务端不在内存中额外维护未落盘半句流式文本切片镜像：HTTP 快照只返回 SQLite 已落盘消息与最新 Run 状态。
   * 短断线由内存环形缓冲无损补发 `run.stream`，保持逐 token 平滑衔接；
   * 仅在极端重启/溢出触发 `resync_required` 时，界面先展示已落盘消息与 `running` 状态，等待当前推理步完成并收到 `message.appended` / `run.finished` 后自动收敛。
