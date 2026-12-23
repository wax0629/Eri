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

# 按波次单跑 target（向后累积覆盖前置波次，支持 192 / 192-3 / 192-4a / 192-4b / all）
ERI_EVAL_TARGET=192-3 npm --prefix evals/web test
ERI_EVAL_TARGET=192-4a npm --prefix evals/web test

# 复用已编译的 -tags embedweb 二进制（跳过前端与 Go 重新编译）
ERI_EVAL_BIN=./bin/eri ERI_EVAL_TARGET=192 npm --prefix evals/web test
```

未设置 `ERI_EVAL_BIN` 时每次默认构建最新前端（`npm --prefix web run build`）并在临时目录编译零 CGO `-tags embedweb` 二进制，结束或失败时自动清理。

## 冻结考题

| 编号 | 门控分组 | 断言内容 |
| --- | --- | --- |
| `W1` | `required` | 浅/深色零 `console.error`、零 `pageerror`、零静态资源 404 |
| `W2` | `required` | 零侧栏视图右侧栏彻底卸载（`U1`）；纯对话首屏零 Pierre/Shiki chunk 及主包内联（`U5`） |
| `W3` | `required` | 对话流、`UNKNOWN` 卡与输入框壳层共享 `720px` 轨道（`<=1px`，`U3`）与稳定滚动条槽位；按压 `0px` 偏移 |
| `W4` | `target:192-3` | 同 Run 多步工具调用均在最终正文前渲染且仅显示 1 个 `Eri` 标题头 |
| `W5` | `target:192-3` | `completion_check` / `length_continue` 合成 `user` 消息零用户气泡、默认折叠且点开轻注记可见原文 |
| `W6a` | `target:192-3` | 搜索反爬 `HTTP 202` 在折叠与展开态均不显示「Web 能力未启用」且工具披露呈现 `202` 原因 |
| `W6b` | `target:192-4a` | 崩溃遗留 `UNKNOWN` 卡在浅/深色下展示双显式按钮，点击确认后实时收敛落库 |
