# M4：Tooling, MCP Host & Policy Hook（工具宿主、MCP 与可选策略钩子）

> **状态**：设计已对齐（v1.0 · 低层编码细节推迟至实现期细化）  
> **更新日期**：2026-12-02  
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

1. **工作区核心原语（默认暴露 4 个，向 Pi 对齐）**
   * `read`：读取文件内容（支持行号/分段读取）；
   * `write`：新建或整份覆写文件；
   * `edit`：局部精准替换（`path + old_text + new_text` 唯一匹配修改，省 Token 防误删）；
   * `bash`：执行系统 Shell 命令（跨平台具体执行器封装推迟至实现期：macOS/Linux 走 bash，Windows 优先 Git Bash 或回落 PowerShell；底层执行器通过 M5 `Executor` 接口抽象，V1 默认宿主机直跑）。
   * *只读模式按需补充*：内核同步内置纯 Go 只读检索工具 **`glob`**（按路径模式找文件）与 **`grep`**（按内容关键字/正则检索），**默认关闭不注入 Layer 1**，仅在禁用 `bash` 的受限 `Run`（如 `dream`、`readonly` 档位）或显式配置开启时挂载。

2. **Harness 内核元工具（4 个，服务 M2/M3 架构边界）**
   * `load_skill(name)`：按需读取内置/全局/工作区 `SKILL.md` 正文（M3 L0→L1 渐进披露，并产出 M6 Skill 命中埋点）；
   * `memory_read(path)`：读取 `~/.eri/memory/` 专题笔记（传空路径顺带列出目录）；
   * `memory_write(path, content)`：写入/更新跨会话长期记忆（Go 进程内互斥锁 + 临时文件原子 `rename`；独立拆出以便只读档位直接屏蔽防投毒）；
   * `spawn_subtask(goal, ...)`：派生 M2 `parent_run_id` 子任务隔离脏探索，仅带回精炼结论。

---

## 二、自研 Go MCP Host 与工具 Schema 懒加载

### 1. 自研轻量 Go MCP Host
基于 JSON-RPC 2.0 协议（`initialize` → `tools/list` → `tools/call`）自研轻量 MCP Host，不引入重型第三方编排框架，V1 同时覆盖两种标准传输：
* **`stdio` 传输（本地子进程）**：启动本地 MCP Server 子进程（如 `npx`/`uvx`/Go 二进制），独立管控超时、stderr 日志捕获、崩溃重启与健康状态标记；
* **Streamable HTTP 传输（远程标准）**：基于 Go 标准库 `net/http` 对接远程 MCP 服务。

### 2. MCP 配置落盘（`~/.eri/mcp.json`）
* MCP Server 注册信息独立存于 `~/.eri/mcp.json`（与 M1 的 `models.json` 同级，不入项目仓库）；
* 支持在每个 Server 配置中声明其专属 `env`（支持 `${ENV_VAR}` 占位符引用）或 HTTP `headers` 认证；敏感凭据不落项目仓库。

### 3. 工具 Schema 懒加载与 KV Cache 保护
为避免接入多台 MCP Server 后数十上百个工具 Schema 撑爆 Layer 1，同时防止动态修改顶部 `tools` 数组击穿 Prompt / KV Cache：

* **默认策略：方案 A · 固定代理元工具（`lazy_proxy`）**
  * Layer 1 仅常驻上述核心工具 + 2 个固定元工具：**`search_tools(query)`** 与 **`call_mcp_tool(server, tool, args)`**（外加精简的已连接 MCP Server 名称清单）。
  * 工作流：模型调用 `search_tools` 获取目标工具的完整 JSON Schema 说明（作为普通 `tool_result` 落在 Layer 3 尾部），随后通过 `call_mcp_tool` 发起调用；Go 侧对 `args` 做 JSON Schema 校验并将清晰报错返回给模型自纠。
  * **核心收益**：整个会话内 Layer 1 前缀**字节级零变更**，KV Cache 命中率 100% 不受解锁新工具影响。
* **备选对比策略：方案 B · 动态展开进 Layer 1（`lazy_expand`）**
  * 命中 `search_tools` 后将真实 MCP 工具 Schema 动态注入下一轮 Layer 1 `tools` 列表，走模型原生 Function Calling（代价是新解锁当步击穿一次 KV Cache）。
* **M6 消融实验开关**：通过 `tool.loading_mode = eager | lazy_proxy | lazy_expand` 一键对照全量加载、代理保缓存与动态展开三种策略的 Token 成本、KV Cache 命中率与工具调用准确率。

---

## 三、V1 极简权限模型、Tool Profile 与后续安全模式扩展位

### 1. V1 默认运行哲学：对齐 Pi，彻底放开、零审批弹窗
* **取消日常事前审批弹窗**：V1 不在前端提供权限档位下拉框，也不做工具调用前阻塞审批；避免审批疲劳与“安全作秀”（M2 `Run` 状态机同步精简为 5 态）。
* **默认无隐形拦截、环境变量透传与适用信任边界**：
  * **V1 默认信任范围**：`full` 档位定位于**用户信任的本地工作区、用户自行配置的 MCP Server 以及经确认的 Skill**（陌生仓库自带的 `<workspace>/.eri/skills/` 仍须显式确认 Workspace Trust 后才扫描加载）。在此模式下，M2 的控制状态隔离仅保证**不向 LLM 暴露修改控制状态的 Tool**，不提供 OS 级强沙箱（进程以当前 OS 用户身份运行，不可信仓库请勿直接以 `full` 档位跑 `bash`）；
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
虽然 V1 默认彻底放开，但架构层完整保留后续开启安全模式与 M6 安全评测的扩展位，接入时**无需修改 M2 主循环**：
1. **`BeforeToolCall` 钩子位（`ALLOW | DENY`）**：挂接在 M2 `LoopHook.BeforeToolCall` 上，V1 默认使用空实现（全放行）；开启安全模式或 M6 跑红队规则拦截实验时，加载声明式规则文件（如 `~/.eri/policy.yaml`），即可零侵入启用：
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
* **↔ M3（Context & Skill）**：M4 为 M3 Layer 1 提供按名排序的稳定工具定义（默认 `lazy_proxy` 零变更保 KV Cache）；托管 M3 注册的 `load_skill`、`memory_read`、`memory_write` 元工具。
* **→ M5（Scheduler & Isolation）**：`bash` 工具底层执行委托给 M5 的 `Executor` 抽象（V1 默认宿主机直跑，后续可平滑切换容器/沙箱后端）。
* **→ M6（Telemetry & Eval）**：记录工具执行耗时、输出截断、MCP 健康状态、`search_tools` 命中与 `PolicyHook` 裁决 Span；暴露 `tool.loading_mode` 与可选 `policy.yaml` 开关服务消融实验。

**推迟至编码期细化的低层实现项**：
* `edit` 工具行号/模糊匹配策略与超大文件分页读取细节；
* Windows 下 `bash`（Git Bash / PowerShell）子进程进程组回收（Job Object）与编码处理；
* MCP `stdio` 子进程健康探活、断线重连与 JSON-RPC 2.0 通知处理细节；
* `search_tools` 的轻量词法/BM25 排序实现细节。
