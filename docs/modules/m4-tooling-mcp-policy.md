# M4：Tooling, MCP Host & Policy Hook（工具宿主、MCP 与可选策略钩子）

> **状态**：设计已对齐（v1.0 · 低层编码细节推迟至实现期细化）  
> **更新日期** 2026-12-04\
> **关联文档**：[01-core-modules-draft.md](../01-core-modules-draft.md) | [02-interaction-and-scope.md](../02-interaction-and-scope.md) | [m2-agent-loop-state.md](m2-agent-loop-state.md) | [m3-context-skill-memory.md](m3-context-skill-memory.md)

---

## 一、统一 `Tool` 接口与最小内置工具集

### 1. 统一 `Tool` 抽象与副作用默认标记
内置原生工具与外部 MCP 工具对外暴露同一套无状态 Go `Tool` 接口，包含：
* 基础元数据：`Name`、`Description`、`InputSchema`（JSON Schema）；
* 来源与副作用静态标记：
  * `Source`：`builtin` | `mcp:<server_name>`；
  * `SideEffect`：`read_only` | `side_effect`（供 M2 决定“单步只读并发 vs 副作用退化串行”以及崩溃恢复时的 `UNKNOWN` 判定）；
  * **外部 MCP 安全默认**：所有未显式本地白名单声明的外部 MCP 工具**一律默认 `side_effect = true`**，绝不盲信第三方 Server 上报的 `readOnlyHint`。
* 无状态执行签名：`Execute(ctx, execCtx, argsJSON) -> ToolResult`（单次输出超过阈值由 M2 `AfterToolCall` 落盘 `blobs/<action_id>.txt`）。

### 2. 极简内置工具集（对齐 Pi 极简原语哲学）
内核绝不硬编码任何垂类领域工具（联网搜索、数据库、GitHub、PDF、浏览器等全部通过 MCP 或 Skill 接入），仅保留两类最小工具：

1. **本机工作目录的工具（默认 4 个）**
   * `read`：读取文件内容（支持行号/分段读取）；
   * `write`：新建或整份覆写文件；
   * `edit`：局部精准替换（`path + old_text + new_text` 唯一匹配修改，省 Token 防误删）；
   * `bash`：执行系统 Shell 命令（跨平台具体执行器封装推迟至实现期：macOS/Linux 走 bash，Windows 优先 Git Bash 或回落 PowerShell；底层执行器通过 M5 `Executor` 接口抽象，V1 默认宿主机直跑）。
   * *只读模式按需补充*：内核同步内置纯 Go 只读检索工具 **`glob`**（按路径模式找文件）与 **`grep`**（按内容关键字/正则检索），**默认关闭不注入 Layer 1**，仅在禁用 `bash` 的受限 `Run`（如 `dream`、`readonly` 档位）或显式配置开启时挂载。

2. **Harness 内核元工具（4 个，服务 M2/M3 架构边界）**
   * `load_skill(name)` 按需读取内置、全局或当前工作目录中的 `SKILL.md` 正文，并记录 M6 Skill 命中情况。
   * `memory_read(path)`：读取 `~/.eri/memory/` 专题笔记（传空路径顺带列出目录）；
   * `memory_write(path, content)` 写入个人或当前项目的记忆，已有笔记按 [M3](m3-context-skill-memory.md) 的版本核对规则更新。只读档位可单独屏蔽该工具。
   * `spawn_subtask(goal, ...)`：派生 M2 `parent_run_id` 子任务隔离脏探索，仅带回精炼结论。

### 3. 文件编辑记录

`edit` 和 `write` 在实际写入时取得修改前内容，成功后将本次文本差异关联到 M2 的 `action`，包括路径、操作类型和可独立展示的补丁。新建文件标为新增。整文件覆写也保留被替换的内容，避免事后从工作目录推算。记录仅供查看，按 Run 和调用顺序打开。缺少差异或写入结果未知时明确标注，不为补记录而重试写入。

Files 和依赖工作目录的工具共用[同一套本机目录选择规则](m5-scheduler-isolation.md)。未绑定、路径已失效或专用 Worktree 尚未就绪时，提示关联并停止此次文件访问或命令执行。此时仍可聊天、查看历史、使用已在本机的记忆及不依赖该目录的工具。

Files 中用户直接保存的内容由本地服务写入，遵守当前工作目录边界和版本冲突检查。Git 变更视图会反映磁盘现状。用户手动保存不计为 Agent 工具调用。

---

## 二、自研 Go MCP Host 与工具 Schema 懒加载

### 1. 自研轻量 Go MCP Host
基于 JSON-RPC 2.0 协议（`initialize` → `tools/list` → `tools/call`）自研轻量 MCP Host，不引入重型第三方编排框架，V1 同时覆盖两种标准传输：
* **`stdio` 传输（本地子进程）**：启动本地 MCP Server 子进程（如 `npx`/`uvx`/Go 二进制），独立管控超时、stderr 日志捕获、崩溃重启与健康状态标记；
* **Streamable HTTP 传输（远程标准）**：基于 Go 标准库 `net/http` 对接远程 MCP 服务。

### 2. MCP 配置落盘（`~/.eri/mcp.json`）
* MCP Server 注册信息独立存于 `~/.eri/mcp.json`（与 M1 的 `models.json` 同级，不入项目仓库）；
* 支持在每个 Server 配置中声明其专属 `env`（支持 `${ENV_VAR}` 占位符引用）或 HTTP `headers` 认证；敏感凭据不落项目仓库。

### 3. 通过固定入口检索和调用 MCP 工具

允许使用 MCP 的 Run 在 Layer 1 放入已连接的服务名和两个固定工具。具体工具的 Schema 按需获取。

1. 模型调用 `search_tools(query)`。宿主返回匹配的服务、工具名和参数 Schema，结果作为普通 `tool_result` 追加到 Layer 3。
2. 模型通过 `call_mcp_tool(server, tool, args)` 调用目标。宿主按目标 Schema 校验参数，校验失败时返回具体错误，供模型修正。

发现新工具不会改写 Layer 1 的工具列表。实际缓存命中以供应商上报为准。

---

## 三、V1 极简权限模型、Tool Profile 与后续安全模式扩展位

### 1. V1 默认运行哲学：对齐 Pi，彻底放开、零审批弹窗
* **取消日常事前审批弹窗**：V1 不在前端提供权限档位下拉框，也不做工具调用前阻塞审批；避免审批疲劳与“安全作秀”（M2 `Run` 状态机同步精简为 5 态）。
* **默认无隐形拦截、环境变量透传与适用信任边界**：
  * `full` 适用于用户信任的本机目录、用户配置的 MCP Server 和已确认的 Skill。陌生仓库中的 `<workdir>/.eri/skills/` 需确认目录信任（Workspace Trust）后才扫描。M2 在工具接口层隔离控制状态，宿主机进程仍以当前 OS 用户身份运行，避免在不可信仓库直接使用 `full` 运行 `bash`。
  * **中途接触不可信内容**：若 `full` 主会话中途需要查看陌生网页、外部 Issue 或未审 PR，推荐通过 `spawn_subtask` 派发 **`readonly` 子任务**隔离处理（屏蔽 `write`/`edit`/`bash` 与 `memory_write`）；V1 默认不在 `full` 进程内做自动污点追踪；
  * 主会话不对普通文件路径加隐形暗规则，不在 M4 写脆弱的 `bash` 字符串正则拦截；
  * `bash` 与本地 MCP 子进程默认透传宿主机环境变量（保障 `PATH`/`GOPROXY`/`HTTP_PROXY`/本地测试变量与终端直跑体验一致），同时 MCP 支持在 `mcp.json` 中为特定 Server 追加专属 `env`。

### 2. 按 `Run` 自动装配的 3 个内置 Tool Profile（零前端配置）
不同来源的 `Run` 由内核在构造上下文前直接裁剪 `req.Tools`（不暴露的工具模型压根调不到，比运行时拦截更彻底）：

| Tool Profile | 适用场景 | 暴露工具集 |
| :--- | :--- | :--- |
| **`full`（默认）** | 用户主动发起的主会话与常规子任务 | `read / write / edit / bash` + 4 个内核元工具 + MCP 懒加载元工具 |
| **`dream`** | M3 后台记忆整理任务 | `read / glob / grep` + `memory_read / memory_write` + `load_skill`（无代码写/命令/外部 MCP） |
| **`readonly`** | 只读调研子任务 / 不可信外部输入 | `read / glob / grep` + `memory_read` + `load_skill`（屏蔽写工具、`bash` 与 `memory_write`，直接落实 M3 防记忆投毒） |

### 3. 可插拔「安全模式（Safe Mode）」扩展位（零侵入接入）
后续安全模式复用 M2 的工具调用钩子。
1. **`BeforeToolCall`（`ALLOW | DENY`）** 挂接在 M2 `LoopHook.BeforeToolCall` 上，V1 默认使用空实现。开启安全模式后，可通过声明式规则文件（如 `~/.eri/policy.yaml`）配置以下限制。
   * 中枢文件保护（拦截对 `~/.eri/auth.json`、`~/.eri/state.db*`、`~/.eri/policy.yaml` 的直接读写）；
   * 工作区路径边界白名单（防路径穿越读取工作区外宿主机文件）；
   * 特定高危工具/MCP 禁令（被 `DENY` 时返回明确拒绝理由的 `tool_result`，不掐断循环）。
2. **环境变量清洗开关（Env Scrubbing）**：子进程环境变量构建收口在统一 helper 函数中，后续开启安全模式时可一键过滤 `*_API_KEY`、`*_SECRET`、`*_TOKEN`、`*_PASSWORD` 等宿主机敏感变量，仅向对应 MCP Server 定向注入专属凭证，防范供应链脚本外泄或 `env` 调试输出泄露密钥。
3. **重型沙箱与人工审批演进位**：真正防 `bash` 越界依赖 M5 `Executor` 接口后续替换为容器/OS 沙箱实现；若未来确需人工高危审批，仅需扩展 `BeforeToolCall` 决策枚举与 M2 挂起态，不推翻现有模块边界。

---

## 四、核心 Go 接口与配置草案

### 1. `~/.eri/mcp.json` 草案
```json
{
  "version": 1,
  "servers": {
    "github": {
      "transport": "stdio",
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-github"],
      "env": {
        "GITHUB_PERSONAL_ACCESS_TOKEN": "${GITHUB_TOKEN}"
      }
    },
    "docs-remote": {
      "transport": "streamable-http",
      "url": "https://mcp.example.com/mcp",
      "headers": {
        "Authorization": "Bearer ${DOCS_MCP_TOKEN}"
      }
    }
  }
}
```

### 2. 核心 Go 接口草案
```go
type ToolProfile string // "full" | "dream" | "readonly"

type Tool interface {
    Name() string
    Description() string
    InputSchema() json.RawMessage
    Source() string     // "builtin" | "mcp:<server>"
    SideEffect() bool   // false=read_only, true=side_effect
    Execute(ctx context.Context, execCtx *ExecContext, args json.RawMessage) (*ToolResult, error)
}

type PolicyDecision struct {
    Allow  bool
    Reason string
}

// PolicyHook 挂接至 M2 LoopHook.BeforeToolCall；V1 默认 NoopPolicy（全放行）
type PolicyHook interface {
    Evaluate(ctx context.Context, run *Run, act *Action) (PolicyDecision, error)
}
```

---

## 五、模块契约与推迟至实现期的低层细节

* **↔ M2（Agent Loop）**：M4 向 M2 提供 `ToolRegistry`（按 `ToolProfile` 返回可见工具并执行）与 `PolicyHook`（挂入 `BeforeToolCall`）；工具 `SideEffect` 供 M2 决定单步读写串并行与崩溃 `UNKNOWN` 判定。
* **↔ M3（Context & Skill）**：M4 为 M3 Layer 1 提供按名排序的稳定工具定义（MCP 使用固定检索与调用入口）；托管 M3 注册的 `load_skill`、`memory_read`、`memory_write` 元工具。
* **→ M5（Scheduler & Isolation）**：`bash` 工具底层执行委托给 M5 的 `Executor` 抽象（V1 默认宿主机直跑，后续可平滑切换容器/沙箱后端）。
* **→ M6（Telemetry）** 上报工具执行耗时、输出截断、MCP 健康状态、`search_tools` 命中与 `PolicyHook` 裁决。

**推迟至编码期细化的低层实现项**：
* `edit` 工具行号/模糊匹配策略与超大文件分页读取细节；
* Windows 下 `bash`（Git Bash / PowerShell）子进程进程组回收（Job Object）与编码处理；
* MCP `stdio` 子进程健康探活、断线重连与 JSON-RPC 2.0 通知处理细节；
* `search_tools` 的轻量词法/BM25 排序实现细节。
