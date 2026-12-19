<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/brand/svg/eri-icon-macos.svg" />
    <source media="(prefers-color-scheme: light)" srcset="assets/brand/svg/eri-mark.svg" />
    <img alt="Eri" src="assets/brand/svg/eri-mark.svg" width="120" height="120" />
  </picture>
</p>

<h1 align="center">Eri</h1>

<p align="center">
  可裁剪、可嵌入 Go Agent 微内核（SDK + Runtime）与可扩展本地工作台<br />
  <a href="https://github.com/wax0629/Eri/issues/5">架构基线 · #5</a> ·
  <a href="https://github.com/wax0629/Eri/issues/6">工程规范 · #6</a> ·
  <a href="https://github.com/wax0629/Eri/issues/7">交互视觉 · #7</a>
</p>

**Eri** 是一个从零使用 **Go（零 CGO 单二进制）** 构建的**可裁剪、可嵌入通用 Agent 微内核（SDK + Runtime）**，并附带一套开箱即用的**可扩展本地 Web 工作台与 CLI（`cmd/eri`）**。

Eri 采用 **Core（极简底座）/ Module（前后端解耦实现层）/ Pack（面向用户的自包含扩展包）/ View（界面视图偏好）** 四层“搭积木”架构：开发者既可以直接运行 `eri` 作为日常助理，也可以将纯 Headless 的 `pkg/core`、`pkg/tools` 与 `pkg/modules/*` 嵌入自定义 Go 应用，或通过零跨包依赖的自包含 `Pack` 组装垂类工作台（如交易复盘时空画布），无需重复编写多模型适配、执行循环、记忆管理、定时调度与流式推流底座。

---

## 核心能力

1. **微内核与前后端解耦模块（`Core` + `Modules`）**
   * **后端微内核（`pkg/core`）**：内置四大线协议流式模型适配（OpenAI Chat Completions / OpenAI Responses / Anthropic Messages / Google Gemini）、跨厂商消息清洗、5 桶互斥计费、`$0` 离线录制回放、纯 Go SQLite WAL 状态存储、单主循环与生命周期钩子、统一 `Tool` 接口及本地 HTTP + 单连接 SSE 事件总线与 `GET /api/capabilities` 能力声明。
   * **标准工具与纯 Headless 后端模块（`pkg/tools` + `pkg/modules/*`）**：`pkg/tools` 定义模型可见的标准工具；宿主通过 Go Functional Options 按需装配工作区与文件/命令/Worktree（`modules/workspace`）、网络搜索与网页抓取（`modules/web`）、上下文两级压缩（`modules/context`）、`SKILL.md` 与白盒 Markdown 记忆（`modules/knowledge`）、自研 Go MCP Host（`modules/mcp`）、逐 Action 崩溃恢复与熔断（`modules/reliability`）、定时触发与 Dreaming（`modules/automation`）及 Span 追踪与外部基准关联（`modules/telemetry`），零前端假设。
   * **前端极简底座（`Core Shell`）**：与 `pkg/core` 1:1 对应，仅内置跨设备 `Project`/会话树、主对话与运行控制流（切模型、`Steer`、`Abort`、`Fork`）、模型设置以及 6 大标准 UI 扩展点（`sidebar` / `workspace` / `session-header` & `composer` / `message-renderer` / `settings` / `theme`）。
2. **自包含扩展包与视图个性化（`Pack` + `View`）**
   * **零跨包依赖**：`Pack` 是用户启停与分发的最小完整单位，只依赖 `Core` 契约、彼此不互相依赖（所需增强模块直接内置进本 Pack）；涵盖纯后端能力 Pack、纯前端界面增强 Pack 及前后端一体的完整功能/场景 Pack。
   * **默认内置与自由定制**：`cmd/eri` 默认内置 **`Coding Pack`**（代码工具、目录/Worktree 绑定与文件视图）、**`Inspector Pack`**（`Trace` / `Context` / `Inbox` 运行检视面板）与 **`Automation Pack`**，用户可按需整包启停，并在侧栏通过 `View` 自由隐藏/排序面板（不影响后台运行）；P2 支持外部声明式 `Pack` 与桌面端外壳封装。
3. **跨设备按需续聊（`eri-sync` · P1）**
   * 支持在多设备间按需同步项目、会话、记忆与客户端端到端加密凭据（`auth.json`）；本机目录绑定与大输出文件留在本地，执行中的任务留在发起设备，换机无需手动交接。
4. **单套主流程与外部 Benchmark 验证**
   * 日常运行与评测共用同一套实现，优先接入现成外部基准与评分器，按 `run_id` 关联运行 Trace 评估任务表现、Token、费用与首字延迟（TTFT）。

---

## Web 搜索与本机代理配置

`pkg/modules/web` 为 `search` 与网页 `read(http(s)://...)` 提供无头搜索、正文提取与 SSRF 防护，无需修改宿主配置即可自动适配本机代理环境：

* **出站代理优先级（兼容 Clash / Mihomo / Surge 等本机代理）**：
  1. `ERI_WEB_PROXY`（最高优先级）：指定受信任出站代理（支持 `http://`、`https://`、`socks5://`、`socks5h://`，如 `ERI_WEB_PROXY=http://127.0.0.1:7897`）；设为 `direct`、`none` 或 `off` 可强制直连并忽略环境变量与系统代理。
  2. `HTTPS_PROXY` / `HTTP_PROXY` / `ALL_PROXY`（含小写变体）：未设置 `ERI_WEB_PROXY` 时优先读取。
  3. **操作系统系统代理（零 CGO 自动回落）**：当未设置任何代理环境变量时，macOS 自动读取顶层系统代理（`scutil --proxy`），Windows 自动读取当前用户系统代理（`Internet Settings`），Linux 沿用标准环境变量。桌面端开启代理客户端的「系统代理」开关后直接启动即可生效，无需手动 `export HTTPS_PROXY`；若宿主机系统代理存在无效或不受支持的协议配置，会自动安全降级为直连而不会阻断启动。
  4. `ERI_WEB_NO_PROXY` / `NO_PROXY`（含小写变体，并与系统代理例外列表合并）：逗号分隔的域名/通配符、IP 或 CIDR 直连白名单；回环地址（`localhost` / `127.0.0.0/8` / `::1`）与自托管本地/局域网/容器/Tailscale（`*.ts.net` / `*.home.arpa` / `*.lan` / 单标签名）搜索端点自动绕过外部代理。
* **纯 TUN + Fake-IP 环境支持（`ERI_WEB_ALLOW_CIDRS`）**：未开启系统代理或 `HTTPS_PROXY`、仅开启 TUN + Fake-IP 且系统 DNS 将公网域名解析至 `198.18.0.0/15` 时，默认会触发 SSRF 拦截并给出排障提示；可任选以下方式之一：
  * 开启系统代理或设置 `ERI_WEB_PROXY` / `HTTPS_PROXY`（推荐）；
  * 显式设置 `ERI_WEB_ALLOW_CIDRS=198.18.0.0/15` 仅放行公网域名经 DNS 解析得到的 Fake-IP 网段（仍严格拦截 URL 与重定向中的 `198.18.x.y` 裸 IP 字面量，以及 `localhost`、回环、RFC 1918、link-local 等其他内网地址）；
  * 或在代理客户端中将目标域名加入 `fake-ip-filter` / 将 DNS 模式切换为 `redir-host`。
* **代理与白名单下的安全边界**：
  * 无代理或命中 `NO_PROXY` 的直连流量完整保留 URL 级与拨号期 DNS 解析 + 全 IP 段 SSRF 拦截（禁止回环、RFC 1918、link-local、CGNAT、`198.18.0.0/15`、DNS rebinding 及跨站重定向至私网）。
  * 走受信任代理的流量仍强制执行 URL 级与逐跳重定向校验（仅允许 `http`/`https`、禁止 URL 凭据、拒绝 `localhost`/`*.local`/`*.internal` 与全部非公网 IP 字面量、限制重定向次数与环路、跨源剥离敏感请求头、限制响应体大小与二进制内容），且仅对当前请求的受信任代理 `host:port` 放行拨号。因代理模式下公网域名的最终 DNS 解析由代理端完成，请仅配置可信代理并由代理自身控制其出口内网策略。
  * `ERI_WEB_ALLOW_CIDRS` 仅放行显式列出的 IP/CIDR，绝不放行 `localhost`/`*.local`/`*.internal` 主机名或未列出的其他私网/元数据地址；对于 `198.18.0.0/15`（TUN Fake-IP 池），豁免仅作用于公网域名的 DNS 解析阶段，URL 与 302 重定向中的 `198.18.x.y` 裸 IP 字面量始终保持拦截以保护宿主机 TUN 网卡。
* **搜索后端（可选）**：默认免 Key 使用 DuckDuckGo HTML；可通过 `ERI_WEB_SEARCH_PROVIDER`（`tavily` / `brave` / `searxng` / `json` / `duckduckgo` / `disabled`）、`ERI_WEB_SEARCH_ENDPOINT`、`ERI_WEB_SEARCH_API_KEY`、`TAVILY_API_KEY`、`BRAVE_API_KEY`、`SEARXNG_URL` 切换。

---

## 协作与演进规范

本仓库遵循 **Proposal 文化与异步决策工程规范**（详见仓库内 Skill：[`.agents/skills/proposal-workflow/SKILL.md`](.agents/skills/proposal-workflow/SKILL.md)）：

* **演进留痕，不入代码库**：架构与功能决策统一通过 GitHub Issues 管理（早期设计草稿归档于 Git 历史提交 `43542e7`），代码库仅维护面向用户的源头文档与协作 Skill。
* **先决议，后编码**：重要体验、架构与功能变更须先创建标题为 `Proposal: <主题>` 的 Issue，设置对应原生 Issue Type（`UED-Design` / `SysArch-Design` / `Feat-Design`）与 `Proposal` 字段状态；评审通过并打上 **`Resolution`** 标签后，按 `Milestone` 拆分为小 PR 绑定对应 Issue 合入。
