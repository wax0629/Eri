# Web 工作台前端局部守则

改动 `web/` 时叠加根目录 [AGENTS.md](../AGENTS.md)、[#7 体验规范](https://github.com/wax0629/Eri/issues/7)，并按 [web-frontend-workflow](../.agents/skills/web-frontend-workflow/SKILL.md) 执行工艺检查与真机验收。

## 不可破红线

1. **尊重既定视觉**：不擅自覆盖原型/已拍板布局比例、冷瓷白/曜石黑配色阶梯与品牌素材（浅色 `/brand/svg/eri-mark.svg`，深色 `/brand/svg/eri-icon-macos.svg`，严禁反色滤镜）；禁毛玻璃、装饰渐变、卡片套娃、粗彩色左边框与非链接 `hover:underline`。
2. **Tailwind v4 边界**：`html` 保持默认 `16px`（正文 `14px` 写在 `body, #root`）；在 `web/src/styles/index.css` 中使用官方 `@theme` 锁定原型柔和圆角单调比例尺（`xs: 4px / sm: 6px / md: 10px / lg: 14px / xl: 16px / 2xl: 18px`），严禁在 `:root` 中手动覆写 `--radius-*`；其他自定义变量统一使用 `--eri-` 前缀。
3. **零晃动与真实交互态**：严禁在 `:active` 使用 `scale()` 或位移；严禁用内联 `style.backgroundColor`（如 `'transparent'`）或 `style.color` 覆盖 `hover:*` / `.eri-pressable:active`；长标题列表行须为右侧悬浮按钮留出 `group-hover:pr-*`。
4. **可读性、热区与焦点**：可读标签与空态文案用 `var(--text-muted)`（禁用 `--text-faint`）；Lucide 图标用整数像素（优先 `12 / 14 / 16`），独立图标按钮热区 `≥ 24×24px`；Radix Dialog 须通过 `onOpenAutoFocus` 温和落焦，不落到关闭 `×`。
5. **交付验收**：涉及布局、样式、图标或交互态改动，除通过 `task check` 外，须完成 `1440×900` 浅色与深色实机核对（`0 console.error`、`0 pageerror`、`0px` 按压偏移与对齐校验）。
