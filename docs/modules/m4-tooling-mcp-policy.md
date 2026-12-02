# M4：Tooling, MCP Host & Policy Gateway（工具宿主、MCP 与安全策略）

> **状态**：对齐中（v0.2 · Round 1 & Round 2 已暂定，**Round 3 确定性硬边界与凭证隔离待下次对齐**）  
> **更新日期**：2026-12-02  
> **关联文档**：[01-core-modules-draft.md](../01-core-modules-draft.md) | [02-interaction-and-scope.md](../02-interaction-and-scope.md) | [m2-agent-loop-state.md](m2-agent-loop-state.md) | [m3-context-skill-memory.md](m3-context-skill-memory.md)

---

## 一、统一 `Tool` 接口与最小内置工具集（Round 1 · 已暂定）

### 1. 统一 `Tool` 抽象与安全默认
内置原生工具与外部 MCP 工具对外暴露同一套无状态 Go `Tool` 接口，包含：
* 基础元数据：`Name`、`Description`、`InputSchema`（JSON Schema）；
* 来源与副作用静态标记：
  * `Source`：`builtin` | `mcp:<server_name>`；
  * `SideEffect`：`read_only` | `side_effect`（供 M2 决定“只读并发 vs 副作用退化串行”与崩溃恢复判定）；
  * **外部 MCP 安全默认**：所有未显式本地白名单声明的外部 MCP 工具**一律默认 `side_effect = true`**，绝不盲信第三方 Server 上报的 `readOnlyHint`。
* 无状态执行签名：`Execute(ctx, execCtx, argsJSON) -> ToolResult`（大输出超过阈值直接落盘 M2 `blobs/<action_id>.txt`）。

### 2. 极简内置工具集（向 Pi 极简原语哲学对齐）
内核绝不硬编码任何领域工具（联网搜索、数据库、GitHub、PDF、浏览器等全部通过 MCP 或 Skill 接入），仅保留两类最小工具：

1. **工作区核心原语（默认仅暴露 4 个，向 Pi 对齐）**
   * `read`：读取文件内容（支持行号/分段读取）；
   * `write`：新建或整份覆写文件；
   * `edit`：局部精准替换（`path + old_text + new_text` 唯一匹配修改，省 Token 防误删）；
   * `bash`：在工作区执行系统 Shell 命令（跨平台具体执行器封装推迟至实现期：macOS/Linux 走 bash，Windows 优先 Git Bash 或回落 PowerShell）。
   * *只读模式按需补充*：内核同步内置极轻量纯 Go 只读检索工具 **`glob`**（按路径模式找文件）与 **`grep`**（按内容关键字/正则检索），**默认关闭不注入 Layer 1**，仅在禁用 `bash` 的只读受限 `Run`（如 M3 Dreaming 后台整理、不可信输入只读分析）或显式配置开启时挂载。

2. **Harness 内核元工具（4 个，服务 M2/M3 架构边界）**
   * `load_skill(name)`：按需读取内置/全局/工作区 `SKILL.md` 正文（M3 L0→L1 渐进披露，不给 `read` 开工作区外路径后门）；
   * `memory_read(path)`：读取 `~/.agentd/memory/` 专题笔记（传空路径顺带列出目录）；
   * `memory_write(path, content)`：写入/更新跨会话长期记忆（Go 进程内互斥锁 + 临时文件原子 `rename`；独立拆出以便只读挂载时直接屏蔽防投毒）；
   * `spawn_subtask(goal, ...)`：派生 M2 `parent_run_id` 子任务隔离脏探索，仅带回精炼结论。

### 3. 交互权限方向（暂定 · 待 Round 3 细化拍板）
* 暂定走向 **“零审批弹窗、前端不放权限档位下拉框、默认直接全开”**（避免审批疲劳，贴近 Pi 丝滑体验），将安全重点放在后端无感的确定性硬边界与凭证隔离。
* ⚠️ **待同步项（待 Round 3 正式敲定后再统一修改）**：若最终确认彻底移除人工审批流程，需同步精简 [02-interaction-and-scope.md](../02-interaction-and-scope.md)、[m2-agent-loop-state.md](m2-agent-loop-state.md)（移除 `WAITING_APPROVAL`，Run 状态机由 6 态简化为 5 态）以及 [m3-context-skill-memory.md](m3-context-skill-memory.md) 中的相关描述。

---

## 二、自研 Go MCP Host 与工具 Schema 懒加载（Round 2 · 已暂定）

### 1. 自研轻量 Go MCP Host（不引臃肿框架）
基于 JSON-RPC 2.0 协议（`initialize` → `tools/list` → `tools/call`）自研轻量 MCP Host，V1 同时覆盖两种传输方式：
* **`stdio` 传输（本地子进程）**：启动本地 MCP Server 子进程（如 `npx`/`uvx`/Go 二进制），独立管控超时、stderr 日志捕获、崩溃重启与健康状态标记；
* **Streamable HTTP 传输（远程标准）**：基于 Go 标准库 `net/http` 对接远程 MCP 服务。

### 2. 工具 Schema 懒加载与 KV Cache 保护
为避免接入多台 MCP Server 后数十上百个工具 Schema 撑爆 Layer 1，同时防止动态修改顶部 `tools` 数组击穿 Prompt / KV Cache：

* **默认策略：方案 A · 固定代理元工具（`lazy_proxy`）**
  * Layer 1 仅常驻上述核心工具 + 2 个固定元工具：**`search_tools(query)`** 与 **`call_mcp_tool(server, tool, args)`**（外加精简的已连接 MCP Server 名称清单）。
  * 工作流：模型调用 `search_tools` 获取目标工具的完整 JSON Schema 说明（作为普通 `tool_result` 落在 Layer 3 尾部），随后通过 `call_mcp_tool` 发起调用；Go 侧对 `args` 做 JSON Schema 校验并将清晰报错返回给模型自纠。
  * **核心收益**：整个会话内 Layer 1 前缀**字节级零变更**，KV Cache 命中率 100% 不受解锁新工具影响。
* **备选对比策略：方案 B · 动态展开进 Layer 1（`lazy_expand`）**
  * 命中 `search_tools` 后将真实 MCP 工具 Schema 动态注入下一轮 Layer 1 `tools` 列表，走模型原生 Function Calling（代价是新解锁当步击穿一次 KV Cache）。
* **M6 消融实验开关**：通过 `tool.loading_mode = eager | lazy_proxy | lazy_expand` 一键对照全量加载、代理保缓存与动态展开三种策略的 Token 成本、KV Cache 命中率与工具调用准确率。

---

## 三、确定性硬边界与凭证隔离（Round 3 · ⏳ 待下次对齐）

> 以下为初步草案提纲，待下次继续细化与拍板：
1. **极简二态裁决**：`PolicyGateway.Evaluate(run, call) -> ALLOW | DENY`（拦截时将明确原因作为普通 `tool_result` 返回给模型，不弹窗、不中断循环）。
2. **日常“零感知”无感硬防线**：
   * **环境变量清洗 + MCP 凭证定向注入（Env Scrubbing）**：启动 `bash` / 外部 MCP 子进程前过滤宿主机敏感变量（`OPENAI_API_KEY`、`ANTHROPIC_API_KEY`、`*_TOKEN` 等）；MCP 专属密钥仅定向注入对应子进程。
   * **Harness 中枢文件保护**：默认硬拦截对 `~/.agentd/auth.json` 与 `~/.agentd/state.db` 的直接读写（`read`/`write`/`edit` 由 M4 路径规则 100% 拦死；`bash` 侧彻底防绕过交由 M5 沙箱边界兜底）。
   * **按 `Run` 自动挂载的只读边界**：主会话 `Run` 默认全开；后台 Dreaming / 不可信外部输入 / 只读审计子任务自动禁用 `bash`/`write`/`edit` 并切出 `glob`/`grep`（不可信输入同时屏蔽 `memory_write`）。
3. **可选声明式规则文件（`~/.agentd/policy.yaml`，默认空）**：日常零配置全开；M6 跑红队安全消融实验时加载拒绝规则集，用于定量对比“纯 Prompt 约束 vs M4 代码级 `DENY` 网关”。
