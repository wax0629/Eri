# M1：Model Provider（模型适配、配置管理与录制回放）

> **状态**：设计已对齐（v1.0 · 低层编码细节推迟至实现期细化）  
> **更新日期**：2026-12-02  
> **关联文档**：[01-core-modules-draft.md](../01-core-modules-draft.md) | [02-interaction-and-scope.md](../02-interaction-and-scope.md)

---

## 一、模块定位与 4 个内部子块

M1 负责屏蔽各家大模型接口差异、管理本地模型注册表与凭据，并为上层 `M2 Agent Loop` 与 `M6 Eval` 提供统一、可观测、可回放的流式生成接口。

1. **Model Registry & Auth Store（配置中心与凭据隔离）**：支撑 Web 控制台 `Settings → Models` 页面热编辑、中转站模型拉取与本地持久化。
2. **Canonical IR & Cross-Provider Handoff（统一内部消息表示与跨厂商切换清洗）**：确保同一会话中途切换不同厂商/协议模型时上下文安全转换、不报 400。
3. **Wire Adapters（极薄线协议适配器）**：基于 Go 标准库 `net/http` + 通用 SSE 解析器适配主流线协议，并通过轻量 `compat` 配置兼容非标中转站。
4. **Middleware Decorators（可靠性与回放中间件）**：以装饰器模式外挂退避重试（Retry）与流量录制/离线回放（Record & Replay）。

---

## 二、已对齐核心设计决策

### 1. Web 控制台交互形态与中转站 3 步接入流
- **模型选择栏（Model Picker）**：输入框旁提供标准下拉选择器（无需为 Web 端设计键盘循环快捷键），分为上下两区：
  1. **顶部「自选 / 常用」分组**：用户勾选并排序的常用模型列表，始终置顶；
  2. **下方分组区**：按 Provider 分组，或按用户为模型自定义的展示分组（`group`）折叠/展开，支持关键词搜索过滤。
- **思考档位选择器（Thinking / Reasoning）**：紧邻模型选择栏独立展示（`off / low / medium / high`）。切换模型时自动切至该模型默认档位；不支持思考的模型自动隐藏或灰置。
- **中转站 / 供应商 3 步配置流（`Settings → Models`）**：
  1. **填接入信息并探测**：填写供应商名称、默认线协议（`wire_api`）、`base_url`、`api_key`（支持 `${ENV_VAR}`）→ 点击「拉取模型」（调用 `GET {base_url}/models`；若中转站禁用 `/models` 接口则支持手动输入 Model ID 兜底）；
  2. **搜索勾选**：在拉取到的模型列表中按关键词搜索、勾选需要启用的模型；
  3. **自动预填 + 自由编辑**：后端通过轻量内置「常见模型预设表」自动预填上下文窗口、思考档位、参考单价等默认值；用户可自由编辑显示名、`context_window`、`max_output`、`thinking_levels`、单价、是否加入 `favorites`、自定义展示分组 `group`，以及**单模型级 `wire_api` 覆盖**（适配同一个中转站下不同模型走不同线协议的场景）。

### 2. 底层线协议（Wire API）与 `compat` 兼容层
- **实现策略**：使用 Go 标准库 `net/http` 手写极薄适配层 + 通用 SSE 流解析器（不引入三家风格迥异的重型官方 SDK），零重依赖、对非标中转站兼容性好、便于原始报文录制。
- **V1 线协议规划**：

| Wire API | 覆盖范围 | 计划阶段 |
| :--- | :--- | :--- |
| `openai-completions` | OpenAI、DeepSeek、Qwen、Kimi、OpenRouter、Ollama、vLLM 及绝大多数兼容中转站 | **V1 必做** |
| `anthropic-messages` | Claude 原生接口（支持显式 `cache_control` 缓存断点与 `thinking` 签名块） | **V1 必做** |
| `google-gemini` | Gemini 原生流式接口（`parts` / `functionCall` / `thoughtSignature`） | **V1 必做** |
| `openai-responses` | OpenAI 新一代 `/v1/responses` 接口 | **预留枚举，V1.1 补齐** |

- **轻量 `compat` 兼容配置**（借鉴 Pi 的 `compat-schema.ts`）：为 Provider / Model 预留轻量 `compat` 字段，处理非标中转站差异（如 `thinking_budget_field`、`max_tokens_field`、`extra_body` 透传等），避免把特判硬编码进核心代码。

### 3. Canonical IR 与跨厂商切换清洗（借鉴 Pi `transform-messages`）
- **纯净对话消息（不包含工具清单变更记录）**：`Message` 仅表达纯对话角色（`user` / `assistant` / `tool_result`）与有序 `[]ContentBlock`（`text`、`thinking`、`tool_use`、`tool_result`，预留 `media`）。**不将 `toolsAdded`/`toolsRemoved` 混入 `Message`**；`System`、`Tools`、`Messages` 在 `GenerateRequest` 中保持顶层分离。
- **AssistantMessage 不可变「出生证明」与终止原因**：每条 `assistant` 消息记录生成它的 `provider`、`wire_api`、`model`、`thinking_level`，以及 `stop_reason`（`stop` / `toolUse` / `length` / `aborted` / `error`）与可选 `error_message`。
- **发送前纯函数清洗 `TransformMessages(msgs, targetModel)`**（只变换本次发往模型的请求副本，**永不篡改已落盘的历史消息**）：
  1. **同源严格判定**：`isSameModel` 必须同时匹配 `provider + wire_api + model`；
  2. **异构思考块处理**：切模型或跨厂商后，剥离不可验证的异构 `thinking` 签名块（或按策略降级/丢弃），跨离 Gemini 时剥离 `tool_use` 上附带的 `thoughtSignature`；
  3. **`tool_call_id` 配对归一化**：按目标协议字符集与长度限制确定性改写 `tool_use.id`，并通过 `idMap` 同步改写对应的 `tool_result.tool_use_id`，保证配对不断裂；
  4. **异常中断兜底**：跳过未完成的 `aborted` / `error` 助手消息；对缺少对应 `tool_result` 的孤儿 `tool_use` 自动补齐合成错误 `tool_result`，防止后续请求直接被厂商拒收（400）。
- **互斥 Token 分桶（避免缓存与推理重复计费）**：`Usage` 采用 **5 个互斥分桶字段**（输入 3 桶 + 输出 2 桶），各适配器在解析回包时统一换算：
  - **输入侧（3 桶互斥，总输入 = 三者之和）**：`UncachedInputTokens`、`CacheReadTokens`、`CacheWriteTokens`（解决 OpenAI/Gemini `prompt_tokens` 包含缓存命中、而 Anthropic `input_tokens` 不包含缓存命中的口径冲突）；
  - **输出侧（2 桶互斥，总输出 = 二者之和）**：`OutputTokens`（可见文本与 `tool_use` 参数，**不含**推理 Token）与 `ReasoningTokens`（思考/推理 Token）。若供应商返回的 `completion_tokens` 已包含 `reasoning_tokens`（如 OpenAI 推理模型），适配器须先扣减再填入 `OutputTokens`，严禁重复计费；若供应商未单独拆分推理用量，`ReasoningTokens` 记 `0`；若中转站完全未返回 `usage` 或缺少缓存拆分字段，保留未上报标记供 M6 标记为 `unknown`。

### 4. 认证机制（`AuthProvider`）与本地配置落盘（`~/.eri/`）
- **认证解耦与合规边界**：
  - 认证抽象为独立 `AuthProvider` 接口（支持 `api_key`、`bearer` 与标准 `oauth2` 刷新 + `singleflight` 并发锁）；
  - 开源代码内**不硬编码**任何商业厂商官方客户端的私有 OAuth Client ID，避免封号、接口突变或合规争议；V1 演示与评测主线使用标准 API Key 或合法兼容端点。
- **配置与凭据物理分离**（通过 `os.UserHomeDir()` 默认落盘至 `~/.eri/`，支持 `--home` 覆盖，**严禁写入项目仓库目录**）：
  - `~/.eri/models.json`（非敏感）：存 Provider、Model 元数据、`group`、`compat` 与 `favorites` 列表，可安全跨 macOS/Windows 拷贝；
  - `~/.eri/auth.json`（敏感）：仅存凭据（支持明文 API Key 或 `${ENV_VAR}` 引用，以及 OAuth Token）；Unix 下强制权限 `0600`。
- **并发与防损**：内存 `ModelRegistry` 使用 `sync.RWMutex` 热生效；落盘走原子替换（写 `.tmp` → `Sync()` → `os.Rename`）；HTTP `GET` 返回时凭据强制脱敏（如 `sk-****9a2b` + `configured: true`）。

### 5. 中间件装饰器（Retry + Record & Replay）
- **Retry 装饰器**：
  - 仅在**首字（first token）到达前**对可重试瞬时故障执行退避重试（默认最多 3 次，带抖动指数退避，单次上限 `maxRetryDelay = 60s`）；**严禁在 SSE 流吐出一半时静默重试**以免产出拼接脏数据；
  - 退避等待必须 `select` 监听 `ctx.Done()`，确保用户点 `Abort` 时毫秒级取消；
  - **不使用全局 `http.Client.Timeout`**（会误杀长推理/长输出），改为连接/响应头超时（`ResponseHeaderTimeout`）+ 流读取空闲超时（idle read timeout）。
- **Record & Replay 装饰器**：概念已确认保留，用于录制真实流式交互并在离线回归、M2 状态机单测与 M6 并发压测中 0 成本确定性回放。

---

## 三、核心数据结构与接口草案

### 1. 配置文件 Schema 草案

`~/.eri/models.json`：
```json
{
  "version": 1,
  "favorites": [
    "relay-main/claude-sonnet-4",
    "relay-main/gemini-2.5-pro",
    "deepseek/deepseek-chat"
  ],
  "providers": {
    "relay-main": {
      "name": "主力中转站",
      "wire_api": "openai-completions",
      "base_url": "https://relay.example.com/v1",
      "models": [
        {
          "id": "claude-sonnet-4",
          "display_name": "Claude Sonnet 4",
          "group": "主力推理",
          "wire_api": "anthropic-messages",
          "context_window": 200000,
          "max_output": 16384,
          "supports_tools": true,
          "thinking_levels": ["off", "low", "medium", "high"],
          "default_thinking": "medium",
          "pricing": {
            "input_uncached_per_1m": 3.0,
            "cache_read_per_1m": 0.3,
            "cache_write_per_1m": 3.75,
            "output_per_1m": 15.0,
            "source": "configured"
          },
          "compat": {}
        }
      ]
    }
  }
}
```

`~/.eri/auth.json`：
```json
{
  "relay-main": {
    "type": "api_key",
    "api_key": "${RELAY_MAIN_API_KEY}"
  }
}
```

### 2. Canonical IR 与核心 Go 接口草案

```go
type Role string // "user" | "assistant" | "tool_result"

type BlockType string // "text" | "thinking" | "tool_use" | "tool_result" | "media"

type StopReason string // "stop" | "toolUse" | "length" | "aborted" | "error"

type ContentBlock struct {
    Type             BlockType
    Text             string // text / thinking 正文
    Signature        string // Anthropic thinking signature 等
    ToolUseID        string
    ToolName         string
    ToolInput        json.RawMessage
    ThoughtSignature string // Gemini tool_use 附带签名
    ToolOutput       string
    IsError          bool
}

type Message struct {
    Role          Role
    Content       []ContentBlock
    // 以下字段仅 assistant 消息填充（不可变出生证明与结果状态）
    Provider      string
    WireAPI       string
    Model         string
    ThinkingLevel string
    StopReason    StopReason
    ErrorMessage  string
    Usage         *Usage
}

type Usage struct {
    UncachedInputTokens int  // 输入互斥桶：未命中缓存的输入 Token
    CacheReadTokens     int  // 输入互斥桶：命中 Prompt Cache 读取的 Token
    CacheWriteTokens    int  // 输入互斥桶：写入 Prompt Cache 的 Token
    OutputTokens        int  // 输出互斥桶：可见输出 Token（不含 ReasoningTokens）
    ReasoningTokens     int  // 输出互斥桶：推理/思考 Token（未单独拆分时为 0）
    HasCacheBreakdown   bool // 供应商是否明确返回了缓存读写拆分（false 时 M6 不将命中率误记为 0%）
}

type GenerateRequest struct {
    Model         ModelSpec
    System        string
    Tools         []ToolDefinition
    Messages      []Message
    ThinkingLevel string
    MaxOutput     int
}

type Provider interface {
    Name() string
    Stream(ctx context.Context, req *GenerateRequest) (<-chan StreamEvent, error)
}

type AuthProvider interface {
    Type() string
    Apply(ctx context.Context, req *http.Request) error
    Refresh(ctx context.Context) error
}
```

### 3. Web 设置页 HTTP API 草案（挂于 `eri`）
- `GET /api/models/config`：获取完整模型配置、预设摘要与自选列表（凭据仅返回脱敏摘要与 `configured` 标记）。
- `PUT /api/models/providers/{id}` / `DELETE /api/models/providers/{id}`：新增/更新/删除 Provider（含可选凭据写入与单模型参数编辑）。
- `POST /api/models/providers/{id}/discover`：调用远端 `/models` 拉取候选模型并附带常见模型预设值。
- `POST /api/models/providers/{id}/test`：连通性测试。
- `PUT /api/models/favorites`：更新顶部自选/常用模型顺序。

---

## 四、推迟至编码期细化的实现细项

以下低层细节已确认方向与原则，不在设计期过度细化，待编码落地时按实际接入情况补齐：
- **具体错误分类与子类型定义**：遵循「重试中间件仅对可重试瞬时错误退避、业务/参数错误立刻失败、取消信号立即透传」原则，具体错误枚举与分层在编码实现时按三大协议真实返回细化。
- **Record & Replay 夹具的具体 JSONL 字段**：确定为装饰器录制原始流事件与脱敏请求，具体 schema 与回放延迟注入参数在写 `ReplayProvider` 时定稿。
- **三大线协议字段映射细节与 Windows 凭据 ACL**：各家 `thinking` 档位具体预算数值、`cache_control` 断点位置与 Windows 文件权限处理在写适配器与 `AuthStore` 时对齐实测。
