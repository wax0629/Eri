# Eri Web Workbench Black-Box Evals (`evals/web`)

自包含的 `1440×900` 桌面端 Playwright 黑盒验收考卷（[#192](https://github.com/wax0629/Eri/issues/192) / #238 / [#7 §3.2](https://github.com/wax0629/Eri/issues/7)）。零导入 `web/src/**` 或 Go 业务包，仅通过真实 `-tags embedweb` 二进制、隔离临时 `ERI_HOME` 与本地 Mock LLM / HTTP 桩施压验证。

## 安装与运行

```bash
npm --prefix evals/web ci
npx --prefix evals/web playwright install chromium

# 默认仅运行 required 底线（W1–W3）
npm --prefix evals/web test

# 运行全部 6 条冻结断言（required + #192 Wave 3/4A target）
npm --prefix evals/web run test:192

# 按波次单跑 target（支持 192 / 192-3 / 192-4a / all）
ERI_EVAL_TARGET=192-3 npm --prefix evals/web test

# 复用已编译的 -tags embedweb 二进制
ERI_EVAL_BIN=./bin/eri ERI_EVAL_TARGET=192 npm --prefix evals/web test
```

未设置 `ERI_EVAL_BIN` 时自动检查 `internal/webui/dist/index.html`（缺失或 `ERI_EVAL_REBUILD_WEB=1` 时自动构建前端）并在临时目录编译零 CGO `-tags embedweb` 二进制，结束自动清理。

## 冻结考题

| 编号 | 门控分组 | 断言内容 |
| --- | --- | --- |
| `W1` | `required` | 浅/深色零 `console.error`、零 `pageerror`、零静态资源 404 |
| `W2` | `required` | 零侧栏视图右侧栏彻底卸载（`U1`）；纯对话首屏零 Pierre/Shiki chunk（`U5`） |
| `W3` | `required` | 对话流、`UNKNOWN` 卡与输入框共享 `720px` 轨道（`<=1px`，`U3`）；按压 `0px` 偏移 |
| `W4` | `target:192-3` | 同 Run 多步工具调用仅渲染 1 个 `Eri` 标题头 |
| `W5` | `target:192-3` | `completion_check` / `length_continue` 合成 `user` 消息零右对齐用户气泡 |
| `W6a` | `target:192-3` | 搜索反爬 `HTTP 202` 绝不显示「Web 能力未启用」 |
| `W6b` | `target:192-4a` | 崩溃遗留 `UNKNOWN` 卡可见且点击确认后实时收敛落库 |
