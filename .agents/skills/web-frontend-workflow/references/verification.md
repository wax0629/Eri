# 前端门禁与 1440×900 真机验收清单

## 1. 静态门禁与构建分包

1. 运行 `task lint:web`（`oxlint` + `tsc -b --noEmit`）与 `task test:web`（Vitest 回归测试），确保 0 警告、0 错误。
2. 运行 `task build` 验证前端静态产物构建与 `-tags embedweb` 零 CGO 单二进制打包；抽查 Vite 分包输出，确认 `@pierre/trees`、`@pierre/diffs`、`shiki` 位于独立懒加载 chunk，纯对话首屏不拉取代码树或语法高亮资源（#7 U5）。
3. 提交前执行静态反模式复查，确认 `web/src/`（非测试文件）零命中以下红线：
   - 小数像素图标：`size={\d+\.\d+}`
   - 按压缩放：`active:scale`
   - 禁用视觉：`backdrop-blur`、`backdrop-filter`、`hover:underline`、`uppercase`、粗左边框（`border-l-2/4`）、品牌图 `invert` 滤镜
   - 内联样式覆盖交互态：`hover:bg-*` 元素同时写内联 `backgroundColor`（选中态/展开态统一使用 `.eri-selectable-row` + `data-selected` 处理，禁止内联背景/文字色覆盖 hover/active）
   - 过小热区图标按钮：`h-4/h-5 w-4/w-5`
   - 可读文案使用 `--text-faint`（仅允许代码行号与纯装饰点号）

## 2. 1440×900 真机视觉与交互验收

使用隔离后端临时目录（绝不触碰 `~/.eri/`）配合 Vite 启动本地联调，在 `1440×900` 视口逐项核对**浅色 + 深色**：

| 验收项 | 核对要点与通过标准 |
| --- | --- |
| **控制台与资源健康** | `0 console.error`、`0 pageerror`、`0` 个 4xx/5xx 静态资源或接口报错。 |
| **品牌与深浅主题** | 浅色渲染 `/brand/svg/eri-mark.svg`，深色切至 `/brand/svg/eri-icon-macos.svg`，无破图、无白底框、无反色发灰；可读文本对比度清晰。 |
| **对齐与按压手感** | 左栏图标 `x=22px` / 文本 `x=44px`；对话列与输入框左右边线误差 `≤ 1px`；输入框正文与模型选择器文字左基线对齐；鼠标按住按钮 `0px` 偏移。 |
| **悬停与聚焦反馈** | 实测设置弹窗侧栏 Tab、Provider 列表、协议单选卡片、模型列表行 hover/active 均有可见反馈；打开设置弹窗时初始焦点不在关闭 `×` 上；长会话标题悬停时不与 `...` 重叠。 |
| **核心交互状态** | 左栏收起/展开平滑无裁切、收起后顶栏补位 `24×24` Logo 与设置图标；助手消息「从此处 Fork」位于输出文本下方；0 侧栏视图时右侧栏从 DOM 彻底卸载（#7 U1）。 |
| **收尾清理** | 验收结束后关闭临时后端与 Vite 进程，清理临时 `--home` 目录，确保 `git status` 干净。 |
