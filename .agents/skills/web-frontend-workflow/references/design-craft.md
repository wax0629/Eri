# Web 视觉与交互工艺红线

本清单沉淀自 Apple HIG、Impeccable 桌面克制准则与 Eri 实机验收教训，改动 `web/` 时逐项对照。

## 1. 令牌与 Tailwind v4 边界

- **`html` 保持 `16px` 根字号**：正文 `14px` 与 `line-height: 1.65` 写在 `body, #root`，严禁修改 `html { font-size }`，确保所有 Tailwind `rem` 尺寸落到精确整数像素。
- **官方 `@theme` 圆角比例尺与 `--eri-` 私有前缀**：在 `web/src/styles/index.css` 中通过 Tailwind v4 官方 `@theme` 锁定原型柔和圆角单调阶梯（`--radius-xs: 4px`、`--radius-sm: 6px`、`--radius-md: 10px`、`--radius-lg: 14px`、`--radius-xl: 16px`、`--radius-2xl: 18px`），确保外层容器圆角不小于内层控件，严禁在 `:root` 中手动覆写 `--radius-*` 造成主题层冲突或循环引用；其余组件私有变量统一使用 `--eri-` 前缀。
- **冷感克制表面**：浅色冷瓷白 × 雾银灰、深色曜石黑 × 冷石墨，用 `1px` 细线分区；严禁 `backdrop-filter` / `backdrop-blur` 毛玻璃、霓虹渐变、卡片套卡片、超过 `1px` 的彩色粗左边框或 `uppercase` 英文装饰眉标。

## 2. 桌面级微交互与样式优先级

- **零按压晃动**：按钮、导航项、列表行、Tab 与选项卡片严禁在 `:active` 使用 `transform: scale(...)` 或位移；按压反馈统一用即时色阶/边界变化（`--bg-active`、`--btn-primary-active`），保证 `0px` 几何偏移与零文字发虚。
- **禁止内联样式屏蔽 `:hover` / `:active`**：凡带有 `hover:bg-*`、`hover:text-*`、`.eri-pressable` 或 `.eri-text-action` 的元素，未选中态严禁写 `style={{ backgroundColor: 'transparent' }}`、`style={{ backgroundColor: 'var(--bg-input)' }}` 或冲突的 `style={{ color }}`；应传 `undefined` 或使用语义 CSS 类（如 `.eri-choice-card`、`.eri-text-action-danger`）。
- **非链接禁下划线**：除 Markdown 真实外部超链接 `<a>` 外，按钮、披露行与轻量文本操作一律禁止 `hover:underline`，改用克制提亮或透明度过渡（`.eri-disclosure-trigger`、`.eri-text-action`）。
- **弹窗焦点克制**：Radix Dialog 必须配置 `onOpenAutoFocus`，将初始焦点温和落到对话框容器（`tabIndex={-1}`）或首表单字段，严禁落在右上角关闭 `×` 上挂出突兀焦点环。

## 3. 对比度、栅格、对齐与防遮挡

- **WCAG AA 可读对比度（`≥ 4.5:1`）**：分组标题、空态提示、次要说明与未启用项辅助信息统一使用 `var(--text-muted)`（浅色 `#646C7C` / 深色 `#808897`）；`var(--text-faint)` 仅允许用于代码行号或纯装饰点号 `·`。同时保持 `prefers-reduced-motion: reduce` 与 `prefers-contrast: more` 支持。
- **整数图标与合理热区**：Lucide 图标使用整数像素（优先 `12 / 14 / 16`，严禁 `11.5 / 12.5 / 13.5 / 14.5`）；独立图标按钮与提示/搜索关闭按钮热区至少 `h-6 w-6`（`24×24px`）或 `h-7 w-7`（`28×28px`）。
- **光学居中与纵横轴线**：`button` 默认 `line-height: 1.25`，图标 + 短文本按钮内文字搭配 `leading-none`；左栏图标对齐 `x=22px`、文本对齐 `x=44px`；对话正文与底部输入框共享 `720px` 轨道与 `scrollbar-gutter: stable`（左右误差 `≤ 1px`）；输入框正文左起点与底栏模型选择器文字左起点严格同轴。
- **悬浮操作让位防重叠**：列表行右侧存在 `group-hover` / `group-focus-within` 悬浮操作图标（如会话行 `...`、项目行 `+`/`...`）时，标题按钮必须同步加 `group-hover:pr-*` 与 `group-focus-within:pr-*`，防止长标题与透明底图标重叠。

## 4. 品牌素材、对话排版与入口克制

- **深浅品牌素材**：浅色统一用透明线稿 `/brand/svg/eri-mark.svg`（左栏 `48×48` / 顶栏收起 `24×24` / 空态欢迎画布 `136×136`），深色统一用 `/brand/svg/eri-icon-macos.svg`，严禁使用 CSS `invert` 滤镜或套白底框。
- **对话阅读流秩序**：助手回复去左侧小头像，顶部仅留 `Eri` + 模型名 + 状态指示；时间戳、单轮费用与「从此处 Fork」统一放在**该轮消息文本输出下方**，悬停或键盘聚焦时淡入。
- **入口去重与场景归位**：不重复摆放左栏已有的会话操作；上下文清晰的下拉菜单使用简洁动词（`重命名`、`归档`、`删除`、`新建会话`）；顶栏仅在左栏收起时补位最小设置图标，原生侧栏视图就绪时保留简洁单按钮，0 可用视图时不占位。
