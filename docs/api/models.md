# Eri 模型清单、发现与脱敏凭据 API

本文定义 Eri 运行时模型注册表（`models.json`）、上游免费元数据发现（`GET /models`）与认证凭据存储（`auth.json`）的 HTTP 接口契约（架构基线见 Issue `#5 §2.3 M1 / §3.2 #9`，工程红线见 Issue `#6 §2.3`）。

所有端点均挂载在 `/api/*` 下，自动继承 [docs/api/README.md](./README.md) 中定义的：
* `Content-Type: application/json; charset=utf-8`；
* `X-Eri-Event-Instance` 与 `X-Eri-Snapshot-Seq` 前置原子水位线响应头；
* `1 MiB` 请求体上限（超限返回 `413 request_too_large`）与严格 JSON 对象解析（拒绝空体、`null`、未知字段、畸形 JSON、尾随 token，返回 `400 invalid_input`）；
* 统一 JSON 错误信封 `{"error": {"code", "message", "details?"}}` 与 `/api/*` 404/405 JSON 兜底。

---

## 1. 安全底线与通用约定

1. **凭据零明文回显红线（`#5 §3.2 #9`）**：
   * 所有 `/api/auth*` 成功与失败响应、以及 `/api/providers/{provider_id}/discover` 失败响应，**严禁**包含请求中提交的明文 API Key / Bearer Token 或 `${ENV_VAR}` 展开后的真实环境变量值。
   * `auth.json` 以 Unix `0600` 权限原子落盘，原样保存 `${ENV_VAR}` 占位符，绝不将环境变量展开值写回磁盘。
   * HTTP 响应中的 `masked_value` 仅按 `MaskSecret` 规则生成：空值省略；长度 `< 16` 个 Unicode 字符固定返回 `"****"`；长度 `>= 16` 时仅保留前 3 个与后 4 个字符（如 `"sk-****9a2b"`）。
2. **路径参数校验**：
   * `provider_id`：非空、无首尾空白、无控制字符且不含 `/`。非法值返回 `400 invalid_input`（`details.field = "provider_id"`）。
   * `model_id`：非空、无首尾空白且无控制字符。允许包含斜杠的 Relay/OpenRouter 模型 ID（如 `anthropic/claude-sonnet-4`），HTTP URL 路径段中需做 URL 编码（`anthropic%2Fclaude-sonnet-4`）。

---

## 2. 路由总览

| 方法与路径 | 用途 | 成功状态 |
| :--- | :--- | :---: |
| `GET /api/models` | 获取按 Favorites 置顶、其余按 Provider 分组的模型清单 | `200 OK` |
| `PUT /api/models/favorites` | 整体替换收藏模型引用列表 | `200 OK` |
| `GET /api/providers` | 获取全部已配置 Provider（按 `provider_id` 升序） | `200 OK` |
| `PUT /api/providers/{provider_id}` | 新增或整体替换指定 Provider 配置 | `200 OK` |
| `DELETE /api/providers/{provider_id}` | 删除 Provider 并清理关联 Favorites | `200 OK` |
| `PUT /api/providers/{provider_id}/models/{model_id}` | 新增或更新 Provider 下的单条模型配置 | `200 OK` |
| `DELETE /api/providers/{provider_id}/models/{model_id}` | 删除单条模型并清理关联 Favorites | `200 OK` |
| `PUT /api/providers/{provider_id}/models/{model_id}/thinking-map` | 手动覆写 `thinking_level_map` 并锁定 `thinking_map_source = "user"` | `200 OK` |
| `POST /api/providers/{provider_id}/discover` | 触发免费 `GET /models` 元数据发现（预览或合并落盘） | `200 OK` |
| `GET /api/auth` | 获取全部已配置 Provider 的脱敏凭据视图 | `200 OK` |
| `GET /api/auth/{provider_id}` | 获取单个 Provider 的脱敏凭据视图 | `200 OK` |
| `PUT /api/auth/{provider_id}` | 校验并写入凭据（支持明文或 `${ENV_VAR}`），返回脱敏视图 | `200 OK` |
| `DELETE /api/auth/{provider_id}` | 删除 Provider 凭据 | `200 OK` |

---

## 3. 模型清单与 Favorites

### 3.1 `GET /api/models`
返回可供模型选择器直接消费的分组清单（`favorites` 按配置顺序置顶，剩余模型按 `provider_id` 升序分组；未解析或失效的收藏引用不会出现在结果中）。`favorites` 与 `providers` 永不为 `null`。

* **成功响应 (`200 OK`)**：
  ```json
  {
    "favorites": [
      {
        "ref": "anthropic/claude-sonnet-4-5",
        "provider_id": "anthropic",
        "spec": {
          "provider": "anthropic",
          "model": "claude-sonnet-4-5",
          "wire_api": "anthropic-messages",
          "base_url": "https://api.anthropic.com",
          "display_name": "Claude Sonnet 4.5",
          "context_window": 200000,
          "max_output": 64000,
          "supports_tools": true,
          "inputs": ["text", "image"],
          "reasoning": true,
          "default_thinking": "medium",
          "thinking_level_map": {
            "off": "off",
            "low": "low",
            "medium": "medium",
            "high": "high"
          },
          "thinking_map_source": "user"
        }
      }
    ],
    "providers": [
      {
        "provider_id": "openai",
        "provider_name": "OpenAI",
        "models": [
          {
            "ref": "openai/gpt-5",
            "provider_id": "openai",
            "spec": {
              "provider": "openai",
              "model": "gpt-5",
              "wire_api": "openai-responses",
              "base_url": "https://api.openai.com/v1"
            }
          }
        ]
      }
    ]
  }
  ```

### 3.2 `PUT /api/models/favorites`
整体替换 `models.json` 中的 `favorites` 有序列表。传入 `{"favorites": []}` 可清空全部收藏；省略 `favorites`、传入 `null` 或含空白条目返回 `400 invalid_input`。

* **请求体**：
  ```json
  {
    "favorites": [
      "anthropic/claude-sonnet-4-5",
      "openai/gpt-5"
    ]
  }
  ```
* **成功响应 (`200 OK`)**：
  ```json
  {
    "favorites": [
      "anthropic/claude-sonnet-4-5",
      "openai/gpt-5"
    ]
  }
  ```

---

## 4. Provider 与 Model 配置管理

### 4.1 `GET /api/providers`
返回所有已配置 Provider 列表，按 `provider_id` 升序排列。`providers` 与各条目内的 `models` 数组永不为 `null`。

* **成功响应 (`200 OK`)**：
  ```json
  {
    "providers": [
      {
        "provider_id": "openai",
        "name": "OpenAI",
        "wire_api": "openai-responses",
        "base_url": "https://api.openai.com/v1",
        "models": [
          {
            "id": "gpt-5",
            "display_name": "GPT-5",
            "context_window": 400000,
            "max_output": 128000,
            "supports_tools": true,
            "inputs": ["text", "image"],
            "reasoning": true,
            "default_thinking": "medium",
            "thinking_map_source": "auto"
          }
        ]
      }
    ]
  }
  ```

### 4.2 `PUT /api/providers/{provider_id}`
新增或整体替换指定 `provider_id` 的配置并原子落盘 `models.json`。
* 若请求体省略 `name`，服务端默认填充为 `provider_id`；若请求体携带 `provider_id`，必须与路径参数一致。
* `wire_api` 必须为 `openai-completions`、`anthropic-messages`、`google-gemini` 或 `openai-responses`。
* `base_url` 若非空，必须为无 userinfo 凭据的 `http://` 或 `https://` URL（禁止 `https://user:pass@...`）。

* **请求体**：
  ```json
  {
    "name": "OpenRouter",
    "wire_api": "openai-completions",
    "base_url": "https://openrouter.ai/api/v1",
    "compat": {
      "supports_store": false,
      "headers": {
        "HTTP-Referer": "https://eri.local"
      }
    },
    "models": []
  }
  ```
* **成功响应 (`200 OK`)**：返回落盘后的 Provider 对象（同 `GET /api/providers` 单项结构）。

### 4.3 `DELETE /api/providers/{provider_id}`
删除指定 Provider 并级联清理 `favorites` 中指向该 Provider 的条目。Provider 不存在返回 `404 not_found`。

* **成功响应 (`200 OK`)**：
  ```json
  {
    "deleted": true,
    "provider_id": "openrouter"
  }
  ```

### 4.4 `PUT /api/providers/{provider_id}/models/{model_id}`
新增或更新指定 Provider 下的单条 `ModelConfig`。
* 请求体中的 `id` 可省略（自动填充为路径 `model_id`）；若非空，则必须与路径 `model_id` 完全一致，否则返回 `400 invalid_input`。
* Provider 不存在返回 `404 not_found`；`wire_api`、`context_window`、`max_output`、`default_thinking`、`thinking_level_map`、`thinking_map_source` 或 `pricing` 非法返回 `400 invalid_input`。

* **请求体**：
  ```json
  {
    "id": "anthropic/claude-sonnet-4",
    "display_name": "Claude Sonnet 4 (OpenRouter)",
    "context_window": 200000,
    "max_output": 64000,
    "supports_tools": true,
    "inputs": ["text", "image"],
    "reasoning": true,
    "default_thinking": "medium"
  }
  ```
* **成功响应 (`200 OK`)**：返回落盘后的 `model` 配置与继承 Provider 后的解析结果 `spec`：
  ```json
  {
    "provider_id": "openrouter",
    "model": {
      "id": "anthropic/claude-sonnet-4",
      "display_name": "Claude Sonnet 4 (OpenRouter)",
      "context_window": 200000,
      "max_output": 64000,
      "supports_tools": true,
      "inputs": ["text", "image"],
      "reasoning": true,
      "default_thinking": "medium"
    },
    "spec": {
      "provider": "openrouter",
      "model": "anthropic/claude-sonnet-4",
      "wire_api": "openai-completions",
      "base_url": "https://openrouter.ai/api/v1",
      "display_name": "Claude Sonnet 4 (OpenRouter)",
      "context_window": 200000,
      "max_output": 64000,
      "supports_tools": true,
      "inputs": ["text", "image"],
      "reasoning": true,
      "default_thinking": "medium"
    }
  }
  ```

### 4.5 `DELETE /api/providers/{provider_id}/models/{model_id}`
删除指定模型并清理关联 `favorites`。Provider 或 Model 不存在返回 `404 not_found`。

* **成功响应 (`200 OK`)**：
  ```json
  {
    "deleted": true,
    "provider_id": "openrouter",
    "model_id": "anthropic/claude-sonnet-4"
  }
  ```

### 4.6 `PUT /api/providers/{provider_id}/models/{model_id}/thinking-map`
手动覆写指定模型的 `thinking_level_map`，并将 `thinking_map_source` 强制锁定为 `"user"`，防止后续 `discover?merge=true` 自动覆盖。允许某档位值为 `null` 表示不支持该档位；省略或传 `"thinking_level_map": null` 返回 `400 invalid_input`。

* **请求体**：
  ```json
  {
    "thinking_level_map": {
      "off": "none",
      "low": "low",
      "medium": "medium",
      "high": "high",
      "xhigh": null
    }
  }
  ```
* **成功响应 (`200 OK`)**：同 `PUT /api/providers/{provider_id}/models/{model_id}` 返回 `{"provider_id", "model", "spec"}`，其中 `thinking_map_source` 为 `"user"`。

---

## 5. 上游模型元数据发现

### 5.1 `POST /api/providers/{provider_id}/discover`
向 Provider 配置的 `base_url` 发起免费只读 `GET /models`（无版本后缀且返回 404 时自动降级尝试 `GET /v1/models`），绝不发送推理 `POST` 探针请求；认证凭据通过 `AuthStore` 在内存中按需解析（展开 `${ENV_VAR}` 仅用于出站请求头）。

* **参数控制**：
  * 查询参数 `?merge=true|false` 或请求体 `{"merge": true|false}`（均可选，空请求体合法）。
  * 默认 `merge = false`（仅返回推断预览，不写 `models.json`）。
  * `merge = true` 时执行带 Provider 版本校验的合并落盘（`DiscoverAndMerge`）：保留人工覆写字段与 `thinking_map_source = "user"` 锁定；若发现期间 Provider 或其下模型配置被并发修改/删除，返回 `409 conflict`。
  * 若同时传入查询参数与请求体 `merge` 且值不一致，返回 `400 invalid_input`。
  * **出站传输安全**：默认拒绝向非回环（non-loopback）明文 `http://` 地址发送凭据（含 `AuthStore`、`compat.headers` 中的敏感认证头或敏感查询参数），命中时在发包前直接返回 `400 invalid_input`；HTTPS 及 `localhost`/`127.0.0.1`/`::1` 本地发现不受影响。

* **请求体（可选）**：
  ```json
  {
    "merge": true
  }
  ```
* **成功响应 (`200 OK`)**：
  ```json
  {
    "provider_id": "openai",
    "merged": true,
    "endpoint_url": "https://api.openai.com/v1/models",
    "used_fallback": false,
    "models": [
      {
        "raw_id": "gpt-5",
        "config": {
          "id": "gpt-5",
          "context_window": 400000,
          "max_output": 128000,
          "supports_tools": true,
          "inputs": ["text", "image"],
          "reasoning": true,
          "default_thinking": "medium",
          "thinking_level_map": {
            "off": "none",
            "low": "low",
            "medium": "medium",
            "high": "high"
          },
          "thinking_map_source": "auto",
          "pricing": {
            "source": "estimated",
            "input_uncached_per_1m": 1.25,
            "cache_read_per_1m": 0.125,
            "cache_write_per_1m": 0,
            "output_per_1m": 10
          }
        }
      }
    ]
  }
  ```

---

## 6. 脱敏凭据管理（`/api/auth*`）

### 6.1 `GET /api/auth`
返回全部已配置凭据的脱敏视图列表（按 `provider` 升序排列）。`credentials` 永不为 `null`。

* **成功响应 (`200 OK`)**：
  ```json
  {
    "credentials": [
      {
        "provider": "anthropic",
        "type": "api_key",
        "header": "x-api-key",
        "configured": true,
        "masked_value": "sk-****9a2b"
      },
      {
        "provider": "openai",
        "type": "bearer",
        "configured": true,
        "masked_value": "sk-****efgh",
        "env_vars": ["OPENAI_API_KEY"]
      }
    ]
  }
  ```

### 6.2 `GET /api/auth/{provider_id}`
返回单个 Provider 的脱敏凭据视图；不存在时返回 `404 not_found`。

* **成功响应 (`200 OK`)**：返回单个 `AuthCredentialView` 对象（同 `GET /api/auth` 单项结构）。

### 6.3 `PUT /api/auth/{provider_id}`
校验并原子写入凭据至 `auth.json`（Unix `0600`）。
* `type` 支持 `"api_key"`（使用 `key`，可选 `header`、`prefix`）与 `"bearer"`（使用 `token`）。
* 支持明文密钥或 `${ENV_VAR}` 环境变量占位符；占位符按原文落盘，绝不展开写回磁盘。
* 当引用的 `${ENV_VAR}` 当前未设置或为空时，写入仍可成功保存占位符，返回视图中 `configured = false`、`masked_value` 省略、`env_vars` 列出引用的变量名。
* 若请求体携带 `provider`，必须与路径 `provider_id` 一致。
* 密钥为空（仅空白）返回 `422 auth_not_configured`；`type` / `header` / `prefix` / `${ENV_VAR}` 语法非法或 `key`/`token` 冲突返回 `400 invalid_input`。
* **响应体仅返回脱敏后的 `AuthCredentialView`，绝不回显明文或展开值。**

* **请求体示例**：
  ```json
  {
    "type": "bearer",
    "token": "${OPENAI_API_KEY}"
  }
  ```
* **成功响应 (`200 OK`)**：
  ```json
  {
    "provider": "openai",
    "type": "bearer",
    "configured": true,
    "masked_value": "sk-****efgh",
    "env_vars": ["OPENAI_API_KEY"]
  }
  ```

### 6.4 `DELETE /api/auth/{provider_id}`
从 `auth.json` 删除指定 Provider 的凭据。不存在时返回 `404 not_found`。

* **成功响应 (`200 OK`)**：
  ```json
  {
    "deleted": true,
    "provider": "openai"
  }
  ```

---

## 7. 端点错误码映射

| 错误码 (`error.code`) | HTTP 状态 | 典型触发场景 |
| :--- | :---: | :--- |
| `invalid_input` | `400` | 非法 `provider_id`/`model_id`、请求体非 JSON 对象/空体/未知字段/尾随 token、路径与 body ID 不一致、非法 `wire_api`/`base_url`/`pricing`/`thinking_level`/`merge` 参数、非法 `AuthType`/Header/Prefix/`${ENV_VAR}` 占位符语法 |
| `not_found` | `404` | Provider / Model / Auth 凭据不存在，或上游 `GET /models` 与 `/v1/models` 均返回 `404` |
| `method_not_allowed` | `405` | 路径存在但 HTTP Method 不受支持（附带 `Allow` 响应头） |
| `conflict` | `409` | `discover?merge=true` 期间 Provider 配置发生并发变更（`ErrProviderModified`） |
| `request_too_large` | `413` | 请求体超过 `1 MiB` |
| `auth_not_configured` | `422` | `PUT /api/auth/{provider_id}` 提交空密钥，或 `discover` 引用的 `${ENV_VAR}` 未设置/为空 |
| `rate_limited` | `429` | 上游 `/models` 返回 HTTP `429` |
| `upstream_error` | `502` | 上游 `/models` 返回 `401`/`403`（不与本地 `401` 混淆）、`5xx`/`400`、网络故障或响应非合法 JSON |
| `runtime_closed` | `503` | 运行时已关闭或不可用 |
| `internal_error` | `500` | 未分类内部错误（固定安全文本 `"internal server error"`，不泄露本地路径或凭据） |
