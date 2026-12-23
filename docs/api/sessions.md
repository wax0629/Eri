# Eri Sessions API 契约

本文定义会话（Session）CRUD、乐观版本锁（`version`）切模型与归档、历史消息游标分页以及精确分叉（Fork）接口；所有端点均遵循 [Eri HTTP / SSE API 通用契约](./README.md) 中的严格 JSON 对象解码（`1 MiB` 上限、顶层 `null` / 未知字段返回 `400 invalid_input`）、统一错误信封、游标分页及前置 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` 水位线头规范。

> **部署与事件广播说明**：V1 默认面向本地单用户回环（`127.0.0.1`）工作台，路由层不单独提供多租户鉴权；若通过反向代理或非回环监听对外暴露，必须在入口网关层执行访问控制。写操作以 SQLite 事务落盘为准：若事务已提交但 `EventBus` 恰好已关闭导致 `session.updated` 广播跳过，服务端仍忠实返回成功状态与已提交对象，避免调用方重试产生重复会话。

---

## 1. 端点总览

| 方法与路径 | 用途 | 成功状态码 | 领域事件 |
| :--- | :--- | :---: | :--- |
| `POST /api/sessions` | 创建会话（支持默认模型回退） | `201 Created` | `session.updated` (`action: "created"`) |
| `GET /api/sessions` | 过滤与游标分页查询会话列表 | `200 OK` | — |
| `GET /api/sessions/{session_id}` | 查询单个会话详情 | `200 OK` | — |
| `PATCH /api/sessions/{session_id}` | 乐观锁局部更新会话 / 切换模型 / 归档 | `200 OK` | `session.updated` (`action: "updated"`) |
| `DELETE /api/sessions/{session_id}` | 永久删除会话（级联清理运行/消息，保留已分叉子会话） | `204 No Content` | `session.updated` (`action: "deleted"`) |
| `GET /api/sessions/{session_id}/messages` | 按 `seq ASC` 游标分页读取历史消息 | `200 OK` | — |
| `POST /api/sessions/{session_id}/fork` | 按 `(run_id, step_no)` 或 `up_to_seq` 精确分叉子会话 | `201 Created` | `session.updated` (`action: "forked"`) |
| `POST /api/sessions/{session_id}/compact` | 手动触发二级 6 段锚定上下文压缩（需注入 `WithContext`） | `200 OK` | — |
| `POST /api/sessions/{session_id}/handoff` | 生成交接摘要并创建独立续接子会话（需注入 `WithContext`） | `201 Created` | `session.updated` (`action: "created"`)、`message.appended` |

---

## 2. 核心 DTO 结构

### 2.1 `Session` 响应对象

```json
{
  "id": "ses_019b1234567890abcdef1234",
  "project_id": "prj_019b1234567890abcdef1234",
  "parent_session_id": "",
  "forked_up_to_seq": 0,
  "title": "重构存储层",
  "active_model": "anthropic/claude-sonnet-4-5",
  "thinking_level": "",
  "paused": false,
  "archived_at": null,
  "version": 1,
  "metadata": {},
  "created_at": "2026-12-11T04:00:00.123456789Z",
  "updated_at": "2026-12-11T04:00:00.123456789Z"
}
```

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `id` | `string` | 会话唯一 ID（格式 `ses_<24hex>`） |
| `project_id` | `string` | 所属项目 ID；未关联项目时为 `""` |
| `parent_session_id` | `string` | 分叉来源父会话 ID；根会话或父会话已删除时为 `""` |
| `forked_up_to_seq` | `integer` | 从父会话继承的包含式最大消息序号 `seq`；非分叉会话为 `0` |
| `title` | `string` | 会话标题，可为空字符串 `""` |
| `active_model` | `string` | 当前生效模型引用（规范格式 `<provider>/<model>`），未设置时为 `""` |
| `thinking_level` | `string` | 会话级默认思考强度（`""` \| `"off"` \| `"low"` \| `"medium"` \| `"high"` \| `"xhigh"` \| `"max"` \| `"ultra"`）；`""` 表示未指定，执行时自动回退到当前模型的 `default_thinking` |
| `paused` | `boolean` | 会话是否处于暂停调度状态（由运行控制面管理，`PATCH` 不修改该字段） |
| `archived_at` | `string \| null` | 归档时间的 RFC 3339 UTC 字符串；未归档时固定为 `null` |
| `version` | `integer` | 乐观并发版本号，创建时为 `1`，每次成功更新单调 `+1` |
| `metadata` | `object` | 扩展 JSON 对象，默认 `{}`，永不为 `null` |
| `created_at` | `string` | 创建时间（RFC 3339 UTC） |
| `updated_at` | `string` | 最近更新时间（RFC 3339 UTC） |

### 2.2 `Message` 响应对象

```json
{
  "id": "msg_019b1234567890abcdef1234",
  "session_id": "ses_019b1234567890abcdef1234",
  "seq": 2,
  "run_id": "run_019b1234567890abcdef1234",
  "step_no": 1,
  "role": "assistant",
  "content": [
    {"type": "thinking", "text": "plan", "signature": "sig_1"},
    {"type": "tool_use", "tool_use_id": "call_1", "tool_name": "read", "tool_input": {"path": "main.go"}}
  ],
  "provider": "anthropic",
  "wire_api": "anthropic-messages",
  "model": "claude-sonnet-4-5",
  "thinking_level": "medium",
  "stop_reason": "toolUse",
  "usage": {
    "uncached_input_tokens": 100,
    "cache_read_tokens": 50,
    "cache_write_tokens": 0,
    "output_tokens": 20,
    "reasoning_tokens": 5,
    "has_cache_breakdown": true
  },
  "cost": {
    "cost_usd": null,
    "status": "unknown"
  },
  "metadata": {},
  "created_at": "2026-12-11T04:00:01.000000000Z"
}
```

* **`cost.cost_usd == null` 不变量（Issue `#5 §3.2 #6`）**：当单次调用缺少用量或任一非零 token 桶缺少单价时，`cost.status` 为 `"unknown"` 且 `cost.cost_usd` **严格保持 `null`**，绝不按 `0` 混算；仅当 `status` 为 `"exact"` 或 `"estimated"` 时 `cost.cost_usd` 为非负有限浮点数。
* **溯源可选字段**：`run_id`、`provider`、`wire_api`、`model`、`thinking_level`、`stop_reason`、`error_message` 仅在值为空时省略（例如通过 `AppendMessage` 独立写入或被 `fork` 复制出的历史消息不包含 `run_id`；通过 `CommitRunStep` 提交的 `user` / `assistant` / `tool_result` 消息均会保留 `run_id`）；`usage` 在无用量记录时为 `null`；`content` 永不为 `null`（空数组为 `[]`）。
* **内部合成 `user` 消息来源标记（`metadata`）**：`metadata` 恒为 JSON 对象（默认 `{}`），与 SQLite `messages.metadata_json` 及 SSE `message.appended` 的 `data.metadata` 三端完全一致：
  * 系统为兼容 LLM 协议而自动合成落库的 `role = "user"` 消息固定携带 `"synthetic": true`（布尔值）与 `"source"` 枚举字符串：
    * `"completion_check"`：`CompletionChecker` 在 `BeforeRunEnd` 注入的同 Run 完成性复核提示；
    * `"loop_hook"`：未声明特定 `source` 的通用 `BeforeRunEnd` 钩子续跑提示；
    * `"length_continue"`：`StopReasonLength` 文本截断后的自动续写提示；
    * `"handoff"`：`POST /api/sessions/{session_id}/handoff` 写入新会话首条消息的跨会话交接摘要（同时携带 `"parent_session_id": "<原会话ID>"`）。
  * 真人用户输入与 `Steer` 插话绝不设置 `"synthetic": true`，也绝不使用上述内部 `source` 枚举值，供工作台前端区分气泡渲染/Fork 边界及上下文压缩摘要识别真实用户指令。
  * **历史兼容边界**：上述标记仅对升级到本契约后新落库的消息保证；受不可变消息历史约束（Issue `#5`），旧版本已落库的既有合成消息仍保持 `{}`（含经由 `Fork` 复制的历史行），因此历史消息缺少 `synthetic` 字段不能作为真人输入的绝对证明。

### 2.3 `session.updated` 领域事件载荷（`data`）

前端通过单连接 `GET /api/events` 接收 `type: "session.updated"` 事件以实时维护会话树与置顶排序：

* **`action: "created" | "updated" | "paused" | "resumed"`**（显式输出完整摘要字段，**不对可清空字段使用 `omitempty`**，保证取消归档 `archived_at: null`、解绑项目 `project_id: ""`、清空 `title` / `active_model` / `thinking_level` 时前端可直接浅合并或替换而不丢字段）：
  ```json
  {
    "action": "updated",
    "session_id": "ses_019b1234567890abcdef1234",
    "project_id": "",
    "parent_session_id": "ses_019b1234567890abcdef0000",
    "forked_up_to_seq": 3,
    "title": "",
    "active_model": "",
    "thinking_level": "",
    "paused": false,
    "archived_at": null,
    "version": 4,
    "updated_at": "2026-12-11T04:05:00.000000000Z"
  }
  ```
* **`action: "deleted"`**：仅包含 `{"action": "deleted", "session_id": "ses_..."}`。
* **`action: "forked"`**：由 `Runtime.ForkSession` 广播，包含 `action`、`session_id`、`parent_session_id`、`forked_up_to_seq`、`thinking_level`（以及非空时的 `project_id`、`title`、`active_model`、`source_run_id`、`source_step_no`）。

---

## 3. 端点详述

### 3.1 `POST /api/sessions` — 创建会话

#### 请求体（JSON 对象，至少传 `{}`；显式字段均不可传 `null`）

| 字段 | 必填 | 类型 | 说明与校验策略 |
| :--- | :---: | :--- | :--- |
| `project_id` | 否 | `string` | 所属项目 ID；不可传 `null` 或含空白字符；若指定了不存在的 `project_id`，SQLite 外键约束触发 `400 invalid_input` |
| `title` | 否 | `string` | 会话标题，默认 `""`（不可传 `null`） |
| `active_model` | 否 | `string` | 目标模型引用（`<provider>/<model>` 或唯一 `<model>`，不可传 `null`）；详见下方校验策略 |
| `thinking_level` | 否 | `string` | 会话级默认思考强度（`""` \| `"off"` \| `"low"` \| `"medium"` \| `"high"` \| `"xhigh"` \| `"max"` \| `"ultra"`）；不可传 `null` 或未知枚举值（否则 `400 invalid_input`）。执行时按目标模型能力自动钳位（非推理模型降级为 `"off"`，未映射或超出档位向下钳位到最近可用档位） |
| `metadata` | 否 | `object` | 必须为 JSON 对象（传 `null`、数组或标量返回 `400 invalid_input`），省略默认 `{}`；禁止传入服务端只读保留键 `handoff_parent_session_id`、`handoff_up_to_seq`（否则返回 `400 invalid_input`） |

#### `active_model` 解析与校验策略
1. **省略或空串 `""`**：自动采用运行时 `DefaultModel`（若未配置默认模型则保持 `""`；若已配置且能在 `models.json` 解析，则归一化为规范 `<provider>/<model>`）。
2. **显式指定非空值**：
   * 语法非法（含空白字符，或形如 `"openai/"`、`"/gpt-5"` 的残缺斜杠引用）→ `400 invalid_input`；
   * 在 `models.json` 中不存在 → `404 not_found`；
   * 裸模型名同时匹配多个 Provider → `409 conflict`；
   * 解析成功 → 归一化并持久化规范形式 `<provider>/<model>`。

#### 示例

```http
POST /api/sessions HTTP/1.1
Content-Type: application/json

{
  "project_id": "prj_019b1234567890abcdef1234",
  "title": "排查构建问题",
  "active_model": "gpt-5",
  "metadata": {"source": "web"}
}
```

```http
HTTP/1.1 201 Created
Content-Type: application/json; charset=utf-8
X-Eri-Event-Instance: eb_9f3a1c2d4e5f6a7b
X-Eri-Snapshot-Seq: 1

{
  "id": "ses_019b1234567890abcdef1234",
  "project_id": "prj_019b1234567890abcdef1234",
  "parent_session_id": "",
  "forked_up_to_seq": 0,
  "title": "排查构建问题",
  "active_model": "openai/gpt-5",
  "thinking_level": "",
  "paused": false,
  "archived_at": null,
  "version": 1,
  "metadata": {"source": "web"},
  "created_at": "2026-12-11T04:00:00.123456789Z",
  "updated_at": "2026-12-11T04:00:00.123456789Z"
}
```

同时通过全局 `EventBus` 广播 `session.updated`（`data.action = "created"`）。

---

### 3.2 `GET /api/sessions` — 查询会话列表

按 **`updated_at DESC, id DESC`** 稳定排序（最近更新置顶），默认排除已归档会话。

#### 查询参数

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `project_id` | `string` | `""`（不过滤） | 按所属项目 ID 过滤；重复传参或纯空白返回 `400 invalid_input` |
| `include_archived` | `"true" \| "false"` | `"false"` | 是否包含已归档会话；非 `"true"`/`"false"` 或重复传参返回 `400 invalid_input` |
| `marker` | `string` | `""` | 上页 `next_marker` 返回的稳定会话 `id`（独占游标） |
| `limit` | `integer` | `50` | 分页条数，范围 `1..200` |

#### 响应示例 (`200 OK`)

```json
{
  "items": [
    {
      "id": "ses_019b1234567890abcdef1234",
      "project_id": "prj_019b1234567890abcdef1234",
      "parent_session_id": "",
      "forked_up_to_seq": 0,
      "title": "排查构建问题",
      "active_model": "openai/gpt-5",
      "thinking_level": "",
      "paused": false,
      "archived_at": null,
      "version": 1,
      "metadata": {"source": "web"},
      "created_at": "2026-12-11T04:00:00.123456789Z",
      "updated_at": "2026-12-11T04:00:00.123456789Z"
    }
  ],
  "next_marker": "ses_019b1234567890abcdef1234",
  "has_more": true
}
```

---

### 3.3 `GET /api/sessions/{session_id}` — 获取会话详情

* 成功返回 `200 OK` 与单个 `Session` JSON 对象。
* 会话不存在返回 `404 not_found`。

---

### 3.4 `PATCH /api/sessions/{session_id}` — 乐观锁局部更新

带乐观版本锁局部更新会话属性；**未传递的字段保持原值不变**。

#### 请求体字段

| 字段 | 必填 | 类型 | 说明 |
| :--- | :---: | :--- | :--- |
| `version` | **是** | `integer` | 客户端当前持有的乐观版本号（必须 `>= 1`；缺失、`null` 或 `< 1` 返回 `400 invalid_input`） |
| `project_id` | 否 | `string \| null` | 更新关联项目 ID；传 `""` 或 `null` 解除项目关联；目标项目不存在返回 `400 invalid_input`；仅当会话空闲（无活跃 Run、排队消息或维护操作）时允许变更，否则返回 `409 conflict` |
| `title` | 否 | `string` | 更新标题（传 `null` 返回 `400 invalid_input`） |
| `active_model` | 否 | `string` | 切换活跃模型（沿用创建时的模型校验与 `<provider>/<model>` 归一化规则；传 `""` 清空绑定；传 `null` 返回 `400 invalid_input`） |
| `thinking_level` | 否 | `string` | 更新会话级默认思考强度（支持 `""` 或标准 7 档枚举；传 `""` 重置为跟随模型 `default_thinking`；传 `null` 或非法值返回 `400 invalid_input`） |
| `archived` | 否 | `boolean` | `true` 归档（首次归档写入当前 UTC 时间到 `archived_at`）；`false` 取消归档（将 `archived_at` 置为 `null`）；传 `null` 返回 `400 invalid_input` |
| `metadata` | 否 | `object` | 替换客户端自定义 `metadata` JSON 对象（传 `null` 或非对象返回 `400 invalid_input`）；`handoff_parent_session_id` 与 `handoff_up_to_seq` 为服务端只读保留键，未传时自动保留库内原值，试图新增或修改返回 `400 invalid_input` |

> 至少须提供一个除 `version` 外的可更新字段，否则返回 `400 invalid_input`。

#### 并发与版本冲突保护（Issue `#5 §3.2 #8`）
* 数据库层执行 `UPDATE sessions SET ... version = version + 1 ... WHERE id = ? AND version = ?`。
* 若持久化 `version` 与请求 `version` 不一致（过期提交或并发竞态落败），服务端直接返回 **`409 conflict`**，绝不静默覆盖既有数据；成功后返回最新 `Session`（`version + 1`）并广播 `session.updated`（`data.action = "updated"`）。

---

### 3.5 `DELETE /api/sessions/{session_id}` — 删除会话

* 永久删除会话，数据库外键自动级联清理归属于该会话的 `runs`、`messages`、`actions` 与 `event_inbox` 记录；已从该会话分叉出的子会话继续保留（其 `parent_session_id` 置空为 `""`）。
* 成功返回 **`204 No Content`**（无响应体，保留 `X-Eri-Event-Instance` / `X-Eri-Snapshot-Seq` 响应头）并广播 `session.updated`（`data.action = "deleted"`）。
* 会话不存在返回 `404 not_found`。

---

### 3.6 `GET /api/sessions/{session_id}/messages` — 历史消息游标分页

先校验会话存在（不存在返回 `404 not_found`），再按线性 **`seq ASC`** 返回不可变历史消息列表；空历史返回 `{"items":[],"next_marker":"","has_more":false}`。

#### 查询参数
* `marker`（可选字符串）：上一页 `next_marker` 返回的消息 `seq` 十进制字符串（如 `"50"`，独占游标；非法或不在当前快照内返回 `400 invalid_input`）。
* `limit`（可选整数）：默认 `50`，允许 `1..200`。

#### 响应示例 (`200 OK`)

```json
{
  "items": [
    {
      "id": "msg_019b1234567890abcdef0001",
      "session_id": "ses_019b1234567890abcdef1234",
      "seq": 1,
      "run_id": "run_019b1234567890abcdef0001",
      "step_no": 0,
      "role": "user",
      "content": [{"type": "text", "text": "inspect code"}],
      "usage": null,
      "cost": {"cost_usd": null, "status": "unknown"},
      "metadata": {},
      "created_at": "2026-12-11T04:00:00.200000000Z"
    }
  ],
  "next_marker": "",
  "has_more": false
}
```

---

### 3.7 `POST /api/sessions/{session_id}/fork` — 精确分叉子会话

基于 `Runtime.ForkSession` 在单个 SQLite 事务内创建子会话，复制源会话 `seq <= up_to_seq` 的全部不可变历史消息（新子会话初始 `paused = false`、`archived_at = null`、`version = 1`），**绝不修改本地工作区文件或 Git 状态**，并在成功后广播 `session.updated`（`data.action = "forked"`）。

#### 请求体字段（两种定位模式严格互斥）

| 字段 | 必填 | 类型 | 说明 |
| :--- | :---: | :--- | :--- |
| `run_id` | 条件必填 | `string` | 按步骤定位时的目标 `Run` ID（必须与 `step_no` 成对提供，且不能与 `up_to_seq` 同时传入） |
| `step_no` | 条件必填 | `integer` | 包含式步骤上界（`>= 0`，底层定位该 Run 中 `step_no <= ?` 的最大消息 `seq`）；仅传 `step_no` 不传 `run_id` 或只传 `run_id` 不传 `step_no` 均返回 `400 invalid_input` |
| `up_to_seq` | 条件必填 | `integer` | 显式包含式截断序号（`>= 0`，传 `0` 表示仅继承元数据创建空历史子会话）；不可与 `run_id` 同时传入 |
| `title` | 否 | `string` | 覆盖子会话标题；省略或 `""` 时继承源会话标题 |
| `active_model` | 否 | `string` | 覆盖子会话模型；省略或 `""` 时继承源会话模型；非空时按第 3.1 节相同规则校验并归一化 |
| `thinking_level` | 否 | `string` | 覆盖子会话思考强度；省略时继承源会话 `thinking_level`，显式传 `""` 重置为跟随模型默认，传 `null` 或非法值返回 `400 invalid_input` |

> 请求体 `{}`（既未指定 `(run_id, step_no)` 也未指定 `up_to_seq`）或同时传入 `run_id` 与 `up_to_seq`（含 `up_to_seq: 0`）均返回 `400 invalid_input`。

#### 跨压缩精确分叉（`context.ForkHook`）
装配 `pkg/modules/context` 后，`ForkSession` 在同一 SQLite 事务内触发 `context.ForkHook`：将子会话的一级遮蔽水位线钳位为 `min(parent.masked_up_to_seq, up_to_seq)`，并仅复制 `up_to_seq <= fork_up_to_seq` 的有效锚定压缩记录，保证压缩前、两次压缩之间与压缩后三类位置分叉均零泄露后续摘要或过界遮蔽水位线。

#### 半残步骤 Fork 拒绝契约（`#89` 决议）
为保证分叉后的子会话历史永远处于可继续推理的自洽边界，底层 `store.ResolveForkSeq` / `store.ForkSession` 会校验截断边界 `<= up_to_seq` 内不存在未终结的 `actions`（`state NOT IN ('ACCEPTED', 'BLOCKED')`）且不存在未配对 `tool_result` 的 `tool_use` 块：
* 若按 `(run_id, step_no)` 分叉的 Step 仍处于 `tool_use` 未收齐 `tool_result` 的中间态，或显式 `up_to_seq` 恰好切开了一条 `assistant(tool_use)` 与其配对 `tool_result` 消息，服务端统一将 `store.ErrIncompleteStep` 映射为 **`409 conflict`** 并拒绝创建子会话（同时不广播 `session.updated`）。
* 该步骤之前的已完成步骤（如 `step_no: 0`）仍可正常分叉。

#### 成功响应示例 (`201 Created`)

```json
{
  "id": "ses_019b1234567890abcdef9999",
  "project_id": "prj_019b1234567890abcdef1234",
  "parent_session_id": "ses_019b1234567890abcdef1234",
  "forked_up_to_seq": 3,
  "title": "从 Step 1 分叉尝试新方案",
  "active_model": "openai/gpt-5",
  "thinking_level": "",
  "paused": false,
  "archived_at": null,
  "version": 1,
  "metadata": {"source": "web"},
  "created_at": "2026-12-11T04:05:00.000000000Z",
  "updated_at": "2026-12-11T04:05:00.000000000Z"
}
```

---

### 3.8 `POST /api/sessions/{session_id}/compact` — 手动触发二级上下文压缩

需通过 `server.WithContext(eng)` 装配 `pkg/modules/context`（标准 `eri serve` 默认装配；未装配时返回 `404 not_found`）。在会话无活跃 Run 时，调用会话当前生效模型（`purpose = "compaction"`、`thinking = off`）执行手动二级 6 段锚定摘要压缩，只读投影历史消息而不改写不可变 `messages` 表。

#### 请求体（可选空体或 JSON 对象）
* `instructions`（可选 `string`）：附加摘要指导说明；传 `null` 或未知字段返回 `400 invalid_input`。
* 会话存在 `queued`/`running` 状态 Run、未暂停会话存在待领入站消息，或同会话已有压缩/交接进行中时返回 **`409 conflict`**（维护期间对同会话的新发消息/`steer`/`resume` 同样返回 `409 conflict`）；会话不存在返回 `404 not_found`。

#### 响应（`200 OK`）
* **无可压历史**（空会话或保护尾内无可压段，零模型调用）：
  ```json
  {"compacted": false, "reason": "nothing_to_compact"}
  ```
* **压缩成功**：返回 `compacted: true`、`compaction`（落盘锚定摘要记录，含 `id`/`up_to_seq`/`summary_text`/`metadata` 等）、`before_tokens`、`after_tokens`、`usage` 与 `cost`（遵守 `cost_usd == null` 不变量）。若摘要模型输出无净收益（`reason: "no_net_gain"`），返回 `compacted: false` 且不推进压缩锚点。

---

### 3.9 `POST /api/sessions/{session_id}/handoff` — 生成交接摘要并创建独立新会话

需通过 `server.WithContext(eng)` 装配 `pkg/modules/context`（未装配时返回 `404 not_found`）。在不修改原会话消息与磁盘文件的前提下，以 `purpose = "handoff"`、`thinking = off` 生成自包含交接摘要并创建新会话。

#### 请求体（可选空体或 JSON 对象）
| 字段 | 必填 | 类型 | 说明 |
| :--- | :---: | :--- | :--- |
| `title` | 否 | `string` | 覆盖新会话标题；省略或 `""` 继承原会话标题（不可传 `null`） |
| `active_model` | 否 | `string` | 覆盖新会话模型（按 §3.1 规则校验归一化）；省略或 `""` 继承原会话模型；显式覆写时亦使用该目标模型生成交接摘要（便于在原模型上下文熔断或限流时切换大窗模型自救） |
| `thinking_level` | 否 | `string` | 覆盖新会话思考强度；省略继承原会话，传 `""` 重置为跟随模型默认 |
| `instructions` | 否 | `string` | 附加交接重点指示（不可传 `null`） |

#### 继承与落库语义
* 会话存在活跃 Run、未暂停会话存在待领入站消息或同会话已有压缩/交接进行中返回 **`409 conflict`**；原会话无任何历史消息或压缩摘要可交接返回 **`400 invalid_input`**；摘要生成期间原会话被删返回 `404 not_found`；上游摘要被截断或返回空内容返回 **`502 upstream_error`**。
* 新会话继承原会话 `project_id`、`active_model`（可覆写）、`thinking_level`（可覆写）与本地工作区目录绑定（原会话有专用目录绑定时显式复制到新会话；项目级默认已由 `project_id` 继承；专用目录在磁盘缺失时提前返回 `422 dedicated_workspace_missing`），并设置 `parent_session_id = 原会话 ID`、`forked_up_to_seq = 0`，同时在 `metadata` 中写入服务端只读保留键 `handoff_parent_session_id` 与 `handoff_up_to_seq`（`POST /api/sessions` 禁止传入，`PATCH /api/sessions/{session_id}` 省略时自动保留、试图新增或篡改返回 `400 invalid_input`），支持新会话通过 `read(blob://...)` 跨交接安全回读原会话既有 Action 原文。
* 交接摘要作为新会话首条消息落库：`role = "user"`、`metadata = {"synthetic": true, "source": "handoff", "parent_session_id": "<原会话ID>"}`，并广播 `session.updated`（`action: "created"`）与 `message.appended`。

#### 成功响应示例（`201 Created`）
```json
{
  "session": {
    "id": "ses_019b1234567890abcdef8888",
    "project_id": "prj_019b1234567890abcdef1234",
    "parent_session_id": "ses_019b1234567890abcdef1234",
    "forked_up_to_seq": 0,
    "title": "交接续跑",
    "active_model": "openai/gpt-5",
    "thinking_level": "",
    "paused": false,
    "archived_at": null,
    "version": 1,
    "metadata": {"handoff_parent_session_id": "ses_019b1234567890abcdef1234", "handoff_up_to_seq": 12},
    "created_at": "2026-12-11T04:10:00.000000000Z",
    "updated_at": "2026-12-11T04:10:00.000000000Z"
  },
  "handoff_summary": "## 1. Current Goal & Active User Statements\n...",
  "usage": {"uncached_input_tokens": 1200, "cache_read_tokens": 0, "cache_write_tokens": 0, "output_tokens": 300, "reasoning_tokens": 0, "has_cache_breakdown": false},
  "cost": {"cost_usd": null, "status": "unknown"}
}
```

---

## 4. 错误码映射汇总

| HTTP 状态 | `error.code` | 典型触发原因 |
| :---: | :--- | :--- |
| `400` | `invalid_input` | 畸形 JSON、未知字段、非法路径/分页参数、缺失或非法 `version`、空更新体、非法 `metadata`、不存在的 `project_id`、`active_model` 语法非法、非法 `thinking_level`、非法 `fork`/`compact`/`handoff` 参数、空会话执行 `handoff` |
| `404` | `not_found` | `session_id` 不存在、未装配 `WithContext` 时访问 `/compact` 或 `/handoff`、跨会话或不存在的 `run_id` / 目标 `step_no` 无消息、显式 `active_model` 未配置 |
| `405` | `method_not_allowed` | 路径匹配但 HTTP 方法不支持 |
| `409` | `conflict` | `PATCH` 乐观锁 `version` 过期；`POST /fork` 命中半残步骤（`store.ErrIncompleteStep`）；`POST /compact` 或 `POST /handoff` 时目标会话存在活跃 Run；裸模型名在多个 Provider 下歧义 |
| `413` | `request_too_large` | 请求体超过 `1 MiB` |
| `422` | `auth_not_configured` / `dedicated_workspace_missing` / `context_exhausted` | 摘要模型本地凭据未配置；`handoff` 源会话专用工作区在磁盘缺失；上下文超限熔断（`core.ErrContextExhausted`） |
| `429` | `rate_limited` | 摘要模型上游供应商限流 |
| `502` | `upstream_error` | 摘要模型上游鉴权失败、非 2xx 错误、网络或流错误 |
| `503` | `runtime_closed` | Runtime 或 SQLite Store 已关闭 |
