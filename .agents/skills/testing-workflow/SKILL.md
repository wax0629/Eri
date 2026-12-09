---
name: testing-workflow
description: >-
  Eri testing specification and high-signal Go test authoring guide extracted from Issue #6
  and AGENTS.md. Covers 3-tier test boundaries (black-box unit, t.TempDir() real SQLite + -race
  component/fault-injection, offline $0 ReplayProvider E2E), shared contract suites, lightweight
  Test Data Builders in internal/testkit, anti-bloat table-driven idioms, tiered coverage gates,
  and Issue #5 business invariant regressions. Use whenever writing, reviewing, or refactoring tests.
---

# 高信噪比测试编写与验收规范

本 Skill 提取并细化 `AGENTS.md` 与常开工程基线 `Issue #6`（§2.4 / §3.2 / §3.3）中的测试契约，统一仓库内单元测试、真 SQLite 组件测试、共享契约测试与离线 E2E 的分层边界和**高信噪比（Signal over Ceremony）**写法标准，防止裸结构体噪音膨胀与无效刷测。

---

## 1. 核心原则

1. **测真语义，拒测假象**：测试只锁定真实协议契约、状态流转、错误边界与业务不变量；严禁为凑覆盖率测无逻辑 getter/setter，**严禁在测试文件里自写一套假 `stub` 去“测试尚未实现的纯接口”（测 Mock）**。
2. **高信噪比优先**：每条表驱动用例只暴露**与当前断言直接相关的输入差异**；复杂嵌套对象必须通过轻量构造器（Test Data Builder）组装，拒绝让满屏花括号淹没核心逻辑差异。
3. **零外部服务、零真费、零目录污染**：默认测试与 CI 不依赖 Docker、外网或付费 LLM API，全部临时文件与数据库强制走 `t.TempDir()`，**严禁读写 `~/.eri/` 或 `./.runtime/`**。
4. **顺序无关且竞态洁净**：所有测试必须通过 `CGO_ENABLED=1 go test -race -shuffle=on`；可并行的纯单测显式标注 `t.Parallel()`，任何偶发失败（Flaky）必须根治重写，零容忍重跑放行。

---

## 2. 三层测试分工与目录边界

| 层级 | 位置与包声明 | 验证职责与强制约束 |
| :--- | :--- | :--- |
| **L1 单元测试** | 各包 `*_test.go`<br/>（`pkg/*` 优先 `package <pkg>_test` 黑盒） | 纯函数、协议解析/清洗、计费算式、枚举/配置校验、错误链（强制 `errors.Is` / `errors.As`）。 |
| **L2 组件与故障注入** | 各包 `*_test.go`<br/>（与 L1 同入 `task test`） | • **SQLite**：强制 `t.TempDir()` 起真实 `modernc.org/sqlite` WAL 实例测事务、幂等去重、崩溃三态恢复与乐观版本锁，**严禁 `sqlmock`**；<br/>• **并发**：真实 `goroutine + sync.WaitGroup` + `-race`；<br/>• **流式 HTTP**：本地 `httptest.Server` 或 `ReplayProvider` 构造碎字节 SSE、429/5xx 与断流，严格 `resp.Body.Close()`（过 `bodyclose`）。 |
| **共享契约套件** | `internal/testkit/contract/` | 多实现接口（四线 `Provider` + `ReplayProvider`、`MemoryStore`、`Executor`）共用同一套流式/取消/边界断言，禁止每个实现各抄一套测试。 |
| **L3 离线 `$0` E2E** | `internal/e2e/`<br/>（`//go:build e2e`，`task test:e2e`） | 启动真实 `eri serve` + `t.TempDir()` 临时工作目录/Git 仓 + `ReplayProvider`（`$0`）验证端到端闭环与 Pack 启停退场。 |

> **依赖白名单约束（`scripts/checkdeps` 强制执行）**：任意包的 `*_test.go`（含 `package model_test` 外部黑盒测试包）与 `internal/e2e` 均可 `import "github.com/wax0629/eri/internal/testkit"`；**任何生产代码严禁引用 `internal/testkit`**。

---

## 3. 高信噪比测试写法四条准则（防测试膨胀）

### 准则 1：超过 2 层嵌套必抽轻量 Test Data Builder
* **跨包复用的领域对象**（如 `Message`、`ContentBlock`、`ModelSpec`、临时 SQLite/Git 夹具）：统一放入 **`internal/testkit`**，全仓共享同一套精简构造词表。
* **仅单包内部使用的局部快捷函数**：放入该包的 `helpers_test.go`（或测试文件顶部）。
* 构造器内置合理默认值，测试用例现场**只传当前分支关心的参数**：

```go
// ❌ 反例：每条小用例手写 25+ 行三层嵌套字面量，有效差异被花括号淹没
input := []model.Message{
    {
        Role: model.RoleAssistant,
        Content: []model.ContentBlock{
            {Type: model.BlockTypeThinking, Text: "plan", Signature: "sig_1"},
            {Type: model.BlockTypeToolUse, ToolUseID: "call|1", ToolName: "read", ToolInput: json.RawMessage(`{"path":"a.go"}`)},
        },
        Provider:   "anthropic",
        WireAPI:    model.WireAPIAnthropicMessages,
        Model:      "claude-sonnet-4-5",
        StopReason: model.StopReasonToolUse,
    },
}

// ✅ 正例：复用 internal/testkit 轻量构造器，5 行直达语义核心
input := []model.Message{
    testkit.AssistantMsg(claudeSpec, model.StopReasonToolUse,
        testkit.ThinkingBlock("plan", "sig_1"),
        testkit.ToolUseBlock("call|1", "read", `{"path":"a.go"}`),
    ),
}
```

### 准则 2：“原样保留”用例严禁整块复制粘贴 `input` 充当 `want`
测试“同模型保留签名”“合法输入无损透传”等零改动场景时，表驱动结构体使用 `wantUnchanged bool` 标记，由测试循环自动以 `Clone(tc.input)` 作为期望值比对——既砍掉一半重复篇幅，又避免人工 Review 在几十行字面量里逐字“找不同”。

### 准则 3：横切性质收拢进 `t.Helper()`，拒绝多重等价断言堆叠
* JSON 往返一致性、枚举正反集合校验、纯函数入参零突变与二次调用幂等性等通用性质，统一封装为带 `t.Helper()` 的断言函数（如 `testkit.AssertJSONRoundtrip`）并在表驱动循环中自动执行。
* 校验同一事实只保留最直接的一种断言手段，**不要**在同一测试里同时叠加 `json.Marshal` 对比 + `reflect.DeepEqual` + 逐字段手工 `if` 三遍重复代码。

### 准则 4：保持健康体量比与清晰职责切分
* 常规逻辑包的测试/生产代码行数比宜保持在 **`0.8x–1.8x`** 区间。
* **自检信号**：当单条表驱动 `case` 超过 **~15 行**，或单个 `*_test.go` 超过 **~500 行**时，应先抽提 Builder / `t.Helper()` 或按子职责拆分为多个 `*_test.go`，而不是继续堆砌裸字面量。

---

## 4. 分层覆盖率门槛、不变量回归与本地验证

1. **分层语句覆盖率门槛**（`scripts/checkcoverage` 自动卡死，排除 `cmd/`、`internal/testkit/`、`internal/webui/`、`internal/e2e/`、`scripts/` 与生成代码）：
   * 核心底座 **`pkg/core/...` ≥ 80%**；
   * 扩展与装配 **`pkg/ext/...`、`internal/{cli,server,builtin}` ≥ 70%**；
   * 不设全局一刀切 90%/100%，拒绝为防御性样板 `err` 分支刷低价值测试。
2. **10 条业务不变量具名回归**：涉及 `Issue #5 §3.2` 任意不变量（截断零执行、未知 `side_effect` 不重跑、专用目录不回退、同步历史不触发执行、Layer 1 纯净与历史不可变、未知费用存 `null`、边界 `Steer` 恰一次、并发写不静默覆盖、Pack 零跨包依赖与 `auth.json 0600` 脱敏）的实现 PR，必须包含清晰命名的回归单测。
3. **标准验证命令**（在当前 PR 的 `.worktrees/pr<N>-<slug>` 内执行）：
   ```sh
   task test                                        # 全量单测 + 真 SQLite 组件测 (-race -shuffle=on)
   task cov                                         # 跑测并校验分层覆盖率（未达标时用 task cov:html 定位）
   go test -race -count=20 -shuffle=on ./<pkg>      # 并发/状态机改动必跑高频防 Flaky 复核
   task test:e2e                                    # 涉及 HTTP/SSE/主循环端到端链路改动时加跑
   task check                                       # 提交 PR 前必跑一键总门禁（与 PR CI 等价）
   ```

---

## 5. 常见反例（Anti-Examples）

| 场景 | 正确做法 | 严禁错法 |
| :--- | :--- | :--- |
| 构造多轮对话或深层嵌套请求做表驱动测试 | 在 `internal/testkit` 提供紧凑 Builder，用例只写差异参数 | 每条 case 手写 30–50 行裸结构体字面量，导致 300 行代码配 1200 行花括号 |
| 断言输入经过纯函数后原样保留且入参未被篡改 | 表项设 `wantUnchanged: true` + 循环内统一跑不可变 `t.Helper()` | 把 `input` 整块复制粘贴成 `want`，再手写百行三重等价断言 |
| 纯接口已定义但真实适配器在下一 PR 才落地 | 等真实实现接入 `internal/testkit/contract` 契约套件一起测 | 在测试文件写 100 行 `stubProvider` 测自己写的 `stubProvider` |
| 测试 SQLite WAL 事务、幂等或乐观版本锁 | `t.TempDir()` 起真 `modernc.org/sqlite` + 多协程 `-race` | 引入 `sqlmock` 匹配 SQL 字符串，真实 SQL 语义写错照样绿灯 |
| 测试流式大模型响应或异常重试 | 用 `ReplayProvider` 或本地 `httptest.Server` 注入碎片帧与状态码 | 在单测或 CI 中读取真实 API Key 请求外网付费模型 |
| 覆盖率离门槛差几个百分点 | 补齐真实错误分支、协议边界或并发冲突用例 | 给结构体无逻辑字段访问器刷凑数单测 |
| 并发测试偶发红灯 | 本地 `-race -count=20` 复现并修复竞态/时序假设 | 点 CI Re-run 碰运气变绿后直接合入 |
