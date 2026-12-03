# M3：Context, Skill & Memory（工作上下文、渐进技能与分层记忆）

> **状态**：设计已对齐（v1.0 · 具体 Token 估算实现、DDL 索引与 Prompt 措辞细节推迟至实现期）  
> **更新日期**：2026-12-02  
> **关联文档**：[01-core-modules-draft.md](../01-core-modules-draft.md) | [02-interaction-and-scope.md](../02-interaction-and-scope.md) | [m1-model-provider.md](m1-model-provider.md) | [m2-agent-loop-state.md](m2-agent-loop-state.md)

---

## 一、模块定位与核心设计原则

M3 负责在每次调用 M1 之前**精准构造模型能看到的一切上下文**，并在跨步、跨会话维度控制信息信噪比与 Token 成本。

设计围绕 4 条核心原则展开：
1. **严格拆清“工作上下文”与“跨会话记忆”**：前者解决单次长任务不撑爆窗口、不退化（Context Rot）、不破缓存；后者解决跨会话知识沉淀，避免两件事搅成一团。
2. **KV Cache 命中率优先**：一切静态指令、工具定义、Skill 索引与记忆索引集中置顶并保证字节顺序稳定；动态易变信息严格推到尾部；历史减负采用**阈值批处理**而非逐轮滑窗改动前缀。
3. **去重型复杂度，拥抱白盒文件系统**：V1 明确**不引入**黑盒向量 RAG（如 Mem0 类事实向量库）与重型时序知识图谱抽取（如 Graphiti/A-MEM 类）；全面采用人类可读、可直接审计/修改的 Markdown 分层文件 + 确定性规则，同时通过极简 Go 接口保留替换扩展位。
4. **知识面与控制面严格隔离**：M3 加载的任何 Skill 正文、工作区说明与历史记忆都属于**知识状态（仅作建议）**，绝不能越权覆盖 M2/M4 的控制状态与安全策略。

---

## 二、工作上下文：四层字节稳定组装管道（Context Pipeline）

每次 `Step` 组装发往 M1 的请求时，按严格自上而下的稳定性分层拼接，确保前 3 层在绝大多数步骤中保持**字节级一致**，最大化命中厂商 Prompt / KV Cache：

```text
┌──────────────────────────────────────────────────────────────────────┐
│ Layer 1 · 静态稳定前缀（KV Cache 锚点，会话内几乎不变）                  │
│   1. 内核基础 System Prompt                                           │
│   2. 工具 Schema 定义（按工具名稳定排序；懒加载逻辑由 M4 配合）          │
│   3. Skill L0 索引表（仅 name + 一句话 description，按名字稳定排序）    │
│   4. 仓库只读说明（<workspace>/AGENTS.md，若存在且已信任工作区）        │
│   5. 全局 & 工作区记忆总索引 MEMORY.md（各受 200 行 / 25KB 硬上限截断） │
│   ⚠️ 严禁在 Layer 1 放入当前时间、动态计数器、随机 UUID 或易变状态      │
├──────────────────────────────────────────────────────────────────────┤
│ Layer 2 · 锚定摘要层（可选，触发过 Tier 2 压缩后才存在）                 │
│   · compactions 表最新一条结构化锚定摘要（在下次压缩前保持字节不变）     │
├──────────────────────────────────────────────────────────────────────┤
│ Layer 3 · 线性追加消息历史（Append-Only）                               │
│   · seq > last_compacted_seq 的历史 messages（跨厂商切模型时经 M1       │
│     TransformMessages 标准化；被 Tier 1 遮蔽的旧工具输出在批处理间隔内   │
│     保持不变）                                                         │
├──────────────────────────────────────────────────────────────────────┤
│ Layer 4 · 动态运行态尾部（每次可安全变化，绝不破坏上方缓存）             │
│   · 当前日期时间、工作区路径/Git 分支快照、待注入的 Steer 插话、         │
│     Watchdog 软提醒（如 Doom Loop 换思路提示）                          │
└──────────────────────────────────────────────────────────────────────┘
```

---

## 三、工作上下文减负：`ContextCompactor` 策略与三层防线

### 1. 与 M2 的复用边界（零重复建设）
上下文膨胀的防御天然分四级，其中**外围两级直接复用 M2 已有能力**，M3 自身只需聚焦实现中间两个极轻量策略：
* **预防（复用 M2）**：单次超大工具输出在 `AfterToolCall` 时直接落盘 `blobs/<action_id>.txt`，消息体仅留预览与路径；脏探索通过 M2 `parent_run_id` 派生子任务隔离，仅将结果折叠回主线。
* **重度清场（复用 M2）**：超长跨阶段任务或严重上下文焦虑（Context Anxiety）时，直接走 M2 的 `Fork/Handoff(mode=summary)` 另起干净会话（复用下方 Tier 2 同一套结构化摘要模板）。

### 2. M3 内部实现：统一 `ContextCompactor` 接口 + 默认两级链（方案 A）

M3 仅抽象一个极简接口 `ContextCompactor`，V1 内置两个轻量组件按默认链串联，**并允许通过配置一键切换单一策略以直接服务 M6 消融实验**：

```text
上下文占用超 ~60% ──▶ [Tier 1 · 批处理观察遮蔽]（纯 Go 规则，0 LLM 成本）
                           │ 减负后仍超 ~75%（如纯长对话 / 百步推理）
                           ▼
                      [Tier 2 · 锚定增量摘要]（固定章节模板 + 1 次 LLM 调用）
```

1. **Tier 1：阈值批处理观察遮蔽（Batch Observation Masking）**
   * **原理**：借鉴 Claude Code Microcompact 与 JetBrains《The Complexity Trap》实证结论（工具输出占长程 Agent 上下文约 84%，零 LLM 成本的观察遮蔽可砍掉 50%+ Token 且不产生摘要失真/轨迹拉长效应）。
   * **做法**：保留最近 $K$ 步完整工具输出；对更早且超过字符阈值的 `tool_result`，将内容替换为 1 行可追溯占位符（如 `[工具输出已省略：原 820 行，完整内容存至 blobs/act_03.txt，需要可重读]`），模型的思考与动作轨迹完全保留。
   * **缓存护城河**：**绝不每步滑窗删一条**（会导致 KV Cache 步步失效），而是凑到阈值（默认 ~60%）**一次性批处理**遮蔽前面整批旧输出，让后续多步继续享受高缓存命中。
2. **Tier 2：锚定增量摘要（Anchored Iterative Summarization）**
   * **原理**：借鉴 Factory.ai 与新版 Claude Code Auto-compact，避免传统“全量重写摘要”在多轮压缩后丢失早期约束或将报错现场润色平滑。
   * **做法**：固定结构化章节模板（`任务目标 / 已改文件与状态 / 关键决策与红线约束 / 踩过的坑 / 下一步待办`）；每次触发（默认 ~75%）**只将自上次压缩后新溢出的消息段**增量合并进锚定摘要，并保留最近数轮原始消息作为热上下文。
   * **落盘方式**：新增 1 张轻量 SQLite 表 **`compactions`**（`id`, `session_id`, `up_to_seq`, `strategy`, `anchor_markdown`, `tokens_before`, `tokens_after`, `created_at`）。**永不物理删除原始 `messages` 行**，前端回看、审计与 M6 离线回放依然可见完整历史。
   * **一鱼两吃**：M2 的 `Fork/Handoff(mode=summary)` 直接复用该结构化摘要生成器。

### 3. M6 消融实验开关（原生内置）
通过配置项 `context.compactor_strategy` 支持一键对照：
* `none`（无减负基线）
* `sliding_mask`（逐轮滑窗遮蔽，对照 KV Cache 破坏代价）
* `batch_mask`（批处理观察遮蔽）
* `naive_summary`（传统全量重写摘要，对照约束丢失与轨迹拉长效应）
* `anchored_summary`（仅锚定增量摘要）
* `batch_mask_then_anchored`（默认两级组合）

---

## 四、Skill 渐进式披露（Progressive Disclosure）

### 1. 标准格式：直接兼容主流 `SKILL.md` 生态
不自造私密格式，直接兼容业界通用的目录约定（现有生态 Skill 文件夹拷入即用），构成**架构乘法**的核心扩展面：

```text
<skill-name>/
├── SKILL.md        # 顶部 YAML frontmatter（name, description）+ Markdown 操作步骤
├── references/     # 可选：详细规范、长参考资料
└── scripts/        # 可选：辅助脚本（不享额外提权，按当前 Run 工具档位与策略受控执行）
```

### 2. 三级按需加载
* **L0 索引层（常驻 Layer 1）**：启动/重建上下文时扫描目录，仅提取 `name + description`（约 30–50 tokens/个）按名称排序注入 System Prompt。
* **L1 正文层（按需读取）**：模型判断匹配（或用户显式输入 `/skill-name`）时，调用内置只读工具 **`load_skill(name)`** 拉取完整 `SKILL.md` 正文。
* **L2 附带资源层（用到再动）**：`references/` 与 `scripts/` 仅在正文指引且当前步确有需要时按需读取或按当前 `Run` 工具档位经 M4 执行。

> **为什么专设 `load_skill(name)` 而不让模型用通用 `read` 直接读？**  
> 内置默认 Skill（`go:embed`）与全局 Skill（`~/.eri/skills/`）位于工作区之外；专设只读元工具不仅在后续开启严格路径沙箱时无需给 `read` 开后门，也统一封装了作用域覆盖解析，并天然产出 M6 可观测的 Skill 命中埋点。

### 3. 作用域优先级、安全红线与消融开关
* **三层覆盖（由低到高）**：`程序内置默认（embed）` < `全局用户目录（~/.eri/skills/）` < `当前工作区（<workspace>/.eri/skills/）`。
* **安全红线（防恶意仓库注入）**：
  * Skill 仅作为文本建议，**绝不获得额外权限**；其附带 `scripts/` 严禁加载时自动执行，必须与其他命令同等受当前 `Run` Tool Profile（如 `dream`/`readonly` 禁用 `bash`）与 M4 可选策略钩子约束。
  * 对陌生仓库自带的 `<workspace>/.eri/skills/`，默认要求用户显式确认 **Workspace Trust（信任该工作区）** 后才纳入加载扫描。
* **M6 消融开关**：支持 `skill.loading_mode = eager | progressive`，量化渐进披露对 Token 开销与指令遵循率的增益。

---

## 五、分层长期记忆与零成本 Dreaming

### 1. 选型与接口抽象
* **明确取舍**：V1 放弃重量级向量库 RAG 与 LLM 图谱抽取，走白盒、可控、零外部依赖的**分层 Markdown 文件目录**路线（对齐 Anthropic 公开的 Claude Code 记忆架构）。
* **可扩展抽象**：对外暴露极简 `MemoryStore` Go 接口，V1 默认实现 `FileMemoryStore`；未来如需接入 SQLite FTS5 或外部记忆服务，可无侵入替换。

### 2. 两类来源与目录结构（零 Git 污染）
清晰区分“人写的仓库规范”与“Agent 运行态沉淀的长期记忆”：

* **仓库只读规范（人写，可选入 Git）**：`<workspace>/AGENTS.md`（或 `.eri/instructions.md`），启动时只读注入 Layer 1，Agent 不随意改写。
* **Agent 运行态记忆（存于 `~/.eri/memory/`，绝不污染用户工作区 `git status`）**：分 `global/`（个人跨项目偏好）与 `workspaces/<ws_id>/`（同工作区多会话共享）：
  ```text
  ~/.eri/memory/
  ├── global/
  │   ├── MEMORY.md          # 个人全局唯一总索引
  │   └── topics/            # 专题笔记
  └── workspaces/<ws_id>/
      ├── MEMORY.md          # 工作区唯一总索引（常驻 Layer 1）
      └── topics/            # 详细专题文件（如 db-gotchas.md、progress.md，按需读）
  ```
* **总索引硬预算截断**：加载每个 `MEMORY.md` 时**强制截断至前 200 行或 25KB**（先到为准），倒逼模型将其维持为轻量目录（标题 + 一句话摘要 + 专题文件指针），防止常驻前缀失控膨胀。

### 3. 三条硬工程边界
1. **写入纪律：只存“外部查不到的知识”，其余存指针**  
   只沉淀用户习惯、决策动机、环境踩坑与跨天阶段进展；源码结构或外部系统能实时查到的内容仅存路径指针，严禁大段抄录导致“陈旧误导”。
2. **统一通过内置 `memory_read / memory_write` 工具操作（与 M4 口径统一）**  
   * 列出记忆目录统一通过 `memory_read("")`（传空路径）完成，不单独增设 `memory_list`，保持 4 个内核元工具极简口径；
   * 不破坏 `<workspace>` 沙箱路径隔离；
   * Go 侧对同一记忆路径实施**进程内互斥锁 + 临时文件原子 `rename`**，解决 M2 同工作区多会话并行改写 `MEMORY.md` 的竞态覆盖问题；
   * 统一收敛 M6 审计日志与写入策略校验。
3. **只读挂载防记忆投毒（Memory Poisoning Guard · 明确触发边界）**  
   * **启动时确定性只读**：当 `Run` 来源明确为不可信入口（未信任工作区、未来陌生 Webhook）或显式派发的 `readonly` 调研子任务时，M4 在装配 `req.Tools` 阶段直接移除 `memory_write`（连同 `write`/`edit`/`bash`），杜绝恶意输入写入长期记忆；
   * **任务中途读到不可信内容的处理**：在默认 `full` 主会话中，若任务中途通过文件/网页/MCP 读到第三方不可信文本，V1 **不宣称**具备自动污点追踪或静默拦截 `memory_write` 的能力；推荐做法是将外部不可信内容调研隔离进 `readonly` 子任务（仅带回摘要），或在需要时由用户人工核对记忆改动（后续可在 Safe Mode 中通过 `PolicyHook` 加规则限制）。

### 4. 零内核代码的后台记忆整理（Auto-Dream / Dreaming）
为解决长期追加导致的 **Memory Rot（新旧冲突、相对时间过期、死链、索引超 200 行）**，直接复用 Anthropic 公开的 **4 阶段整理法**（`Orient 盘点 → Gather 采信号 → Consolidate 消冲突并将“昨天/上周”改写为绝对日期、清死链 → Prune & Index 裁剪回 200 行预算内`）。

得益于前期架构乘法，**M3 无需编写任何专用的后台调度引擎**：
* **整理规范** = 一份内置的 `dream/SKILL.md`；
* **触发入口** = M5 `timers`（空闲/定时向维护会话 `event_inbox` 投递事件）或用户手动触发 `/dream`；
* **运行隔离** = M4 Tool Profile（`dream` 档位）限制该 `Run` 仅挂载只读工具与 `memory_*`，不暴露源码写工具与 `bash`。

---

## 六、与其他模块的契约边界 & 推迟项

### 1. 模块契约
* **→ M1（Model Provider）**：消费 M1 的 `Message` IR 与 `TransformMessages`；M1 返回的真实 `Usage`（含 `CacheReadTokens`）作为 M3 判断压缩阈值与 M6 评估缓存命中率的依据。
* **↔ M2（Agent Loop）**：M2 在每步 LLM 调用前请求 M3 `BuildContext(run, messages)`；M2 的 `Fork/Handoff(mode=summary)` 复用 M3 锚定摘要器；大输出 `blobs/` 与子任务隔离由 M2 提供。
* **↔ M4（Tooling & Policy）**：M3 向 M4 注册内置只读/受控元工具（`load_skill`、`memory_*`）；只读记忆挂载与后台 `dream` 隔离由 M4 Tool Profile（`readonly` / `dream`）强制执行，严格安全规则可经 M4 可选 `PolicyHook` 扩展；工具 Schema 懒加载列表拼入 M3 Layer 1。
* **← M5（Scheduler & Timers）**：Dreaming 整理通过 M5 `timers` → M2 `event_inbox` 零侵入触发。
* **→ M6（Telemetry & Eval）**：输出压缩事件（策略名、压缩前后 Token、耗时）、Skill 加载命中、记忆读写与只读拦截 Span；暴露消融实验开关。

### 2. 明确推迟至实现期的低层细节
* 精确 Token 估算器选型（轻量字符启发式 vs 本地 Tokenizer 库）；
* `compactions` 表精确 SQL DDL 与索引定义；
* 嵌套子目录多级 `AGENTS.md` 合并继承细节；
* 锚定摘要与 `dream/SKILL.md` 的最终 Prompt 措辞调优。
