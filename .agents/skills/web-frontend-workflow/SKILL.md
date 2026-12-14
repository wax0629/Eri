---
name: web-frontend-workflow
description: 在 Eri 设计、实现、重构或验收 web/ 前端页面、CSS 令牌、组件交互、无障碍、分包懒加载或 1440×900 浏览器实机视觉回归时使用。
---

# Web 工作台前端工艺与验收

改动 `web/` 前先核对 [#7 体验规范](https://github.com/wax0629/Eri/issues/7) 与 [web/AGENTS.md](../../../web/AGENTS.md)，守住冷感克制的桌面级质感，不擅自推翻既定布局比例、对齐轴线或品牌素材。

- [视觉与交互工艺红线](references/design-craft.md) 用于核对 CSS 令牌、Tailwind v4 边界、零按压晃动、hover/active 优先级、对比度、热区与对话流排版。
- [门禁与真机验收清单](references/verification.md) 用于执行静态检查、反模式扫描、懒加载分包核对与 `1440×900` 浅深色浏览器实拍验收。

编码与测试在当前任务工作树完成。凡涉及布局、样式、图标或交互态的改动，除通过 `task check`（含 `oxlint`、`tsc`、`Vitest` 与双轨零 CGO 构建）外，必须完成 `1440×900` 浅色与深色实机视觉核对，并在交付说明中记录实际结果与未验证项。
