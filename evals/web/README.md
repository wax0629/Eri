# Eri Web Workbench Black-Box Evals (`evals/web`)

自包含的 `1440×900` 桌面端 Playwright 黑盒验收考卷（[#192](https://github.com/wax0629/Eri/issues/192) / #238 / [#7 §3.2](https://github.com/wax0629/Eri/issues/7)）。零导入 `web/src/**` 或 Go 业务包，仅通过真实 `-tags embedweb` 二进制、隔离临时 `ERI_HOME` 与本地 Mock LLM / HTTP 桩施压验证。支持 macOS 与 Linux（Node 22+、Go 1.24+）。

## 安装与运行

```bash
npm --prefix evals/web ci
npx --prefix evals/web playwright install chromium

# 默认仅运行 required 底线（W1–W6a）
npm --prefix evals/web test

# 运行全部 6 条冻结断言（required + #192 Wave 4A target）
npm --prefix evals/web run test:192

# 按波次单跑 target（支持 192 / 192-4a / 192-4b / all）
ERI_EVAL_TARGET=192-4a npm --prefix evals/web test

# 复用已编译的 -tags embedweb 二进制（跳过前端与 Go 重新编译）
ERI_EVAL_BIN=./bin/eri ERI_EVAL_TARGET=192 npm --prefix evals/web test
```

未设置 `ERI_EVAL_BIN` 时每次默认构建最新前端（`npm --prefix web run build`）并在临时目录编译零 CGO `-tags embedweb` 二进制；启动时经 `GET /api/capabilities` 立即校验 `webui_embedded === true`，结束或超时失败时由 Playwright fixture 与进程退出钩子自动清理。

## 冻结考题

| 编号 | 门控分组 | 断言内容 |
| --- | --- | --- |
| `W1` | `required` | 浅/深色切换后零 `console.error`、零 `pageerror`、零静态资源 404/失败与意外外网请求 |
| `W2` | `required` | 零侧栏视图主舞台外无右侧栏 DOM 空壳（`U1`）；纯对话首屏零 Pierre/Shiki/语法包加载或内联（`U5`） |
| `W3` | `required` | 正常助手正文、`UNKNOWN` 卡与带边框输入框共享 `720px` 轨道（三者 `max-min <= 1px`，`U3`）；按压 `:active` 零偏移（`<=0.1px`） |
| `W4` | `required` | 同 Run 两步工具按序非重叠渲染在总结上方，且首个工具上方仅渲染 1 个含模型名的 `Eri` 标题头 |
| `W5` | `required` | 真实截断产生的 `length_continue` 合成消息零用户气泡、默认折叠且点开阅读流轻注记可见完整原文且无用户 Fork |
| `W6a` | `required` | 搜索反爬 `HTTP 202`（查询词与正文零 `202` 干扰）必须可展开工具披露，折叠与展开态均无「Web 能力未启用」且呈现真实 `HTTP 202` 原因 |
| `W6b` | `target:192-4a` | 崩溃遗留 `UNKNOWN` 卡在浅/深色下保持清爽只读提示（无过时占位文案与人工确认按钮），且会话不砖可直接续聊并持久渲染回复 |
