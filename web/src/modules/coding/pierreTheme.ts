import type { CSSProperties } from 'react';
import pierreDark from '@pierre/theme/pierre-dark';
import pierreLight from '@pierre/theme/pierre-light';
import { themeToTreeStyles, type TreeThemeInput } from '@pierre/trees';
import type { FileDiffOptions, FileOptions } from '@pierre/diffs';
import type { ThemeMode } from '../../types/eri';

/**
 * Pierre Shadow DOM 主题桥接（「冷瓷白 × 雾银灰 / 曜石黑 × 冷石墨」冷感极简配色）
 *
 * `@pierre/trees` 与 `@pierre/diffs` 的 Shadow Root 均声明了 `:host { color-scheme: light dark; }`。
 * 通过宿主内联 `colorScheme: theme` + 冷雾银 (`#F7F8FA` / `#F5F6F8`) 与曜石冷石墨 (`#0E1116` / `#0D0F12`)
 * 语义变量覆盖，实现零色差、零串色的冷淡优雅视觉统一。
 */

/* 紧凑模式（对话内联卡片）的行高与顶部留白；折叠高度据此精确落在行边界上 */
export const PIERRE_COMPACT_LINE_HEIGHT_PX = 19;
export const PIERRE_COMPACT_GAP_BLOCK_PX = 4;

const PIERRE_DARK_STYLES = themeToTreeStyles(pierreDark as unknown as TreeThemeInput);
const PIERRE_LIGHT_STYLES = themeToTreeStyles(pierreLight as unknown as TreeThemeInput);

export function getPierreTreeHostStyle(theme: ThemeMode): CSSProperties {
  const baseThemeVars = theme === 'dark' ? PIERRE_DARK_STYLES : PIERRE_LIGHT_STYLES;

  return {
    ...baseThemeVars,
    colorScheme: theme,
    backgroundColor: 'var(--bg-panel)',
    color: 'var(--text-secondary)',
    '--trees-bg-override': 'var(--bg-panel)',
    '--trees-fg-override': 'var(--text-secondary)',
    '--trees-selected-fg-override': 'var(--text-primary)',
    '--trees-fg-muted-override': 'var(--text-muted)',
    '--trees-accent-override': 'var(--accent-primary)',
    '--trees-bg-muted': 'var(--bg-hover)',
    '--trees-selected-bg-override': 'var(--bg-active)',
    '--trees-selected-focused-border-color-override': 'transparent',
    '--trees-focus-ring-color-override': 'var(--border-focus)',
    '--trees-border-color-override': 'var(--border-default)',
    '--trees-input-bg-override': 'var(--bg-input)',
    '--trees-scrollbar-thumb-override': 'var(--scrollbar-thumb)',
    '--trees-font-family-override': 'var(--font-sans)',
    '--trees-font-size-override': '12.5px',
    '--trees-padding-inline-override': '10px',
    '--trees-border-radius-override': '6px',
    '--trees-git-modified-color-override': 'var(--status-warning-text)',
    '--trees-git-added-color-override': 'var(--status-success-text)',
    '--trees-git-deleted-color-override': 'var(--status-danger-text)',
    '--trees-git-untracked-color-override': 'var(--status-info-text)',
  } as CSSProperties;
}

export function getPierreDiffHostStyle(
  theme: ThemeMode,
  opts?: { compact?: boolean; surface?: 'code' | 'panel' }
): CSSProperties {
  const compact = opts?.compact ?? false;
  /* 曜石黑 × 冷石墨 (#0E1116 / #0D0F12) 与 冷瓷白 × 雾银灰 (#F7F8FA / #F5F6F8) */
  const darkBg = opts?.surface === 'panel' ? '#0D0F12' : '#0E1116';
  const lightBg = opts?.surface === 'panel' ? '#F5F6F8' : '#F7F8FA';

  return {
    colorScheme: theme,
    '--diffs-font-family': 'var(--font-mono)',
    '--diffs-header-font-family': 'var(--font-sans)',
    '--diffs-font-size': compact ? '12px' : '12.5px',
    '--diffs-line-height': compact ? `${PIERRE_COMPACT_LINE_HEIGHT_PX}px` : '20px',
    '--diffs-tab-size': 2,
    '--diffs-min-number-column-width': '3ch',
    '--diffs-gap-block': compact ? `${PIERRE_COMPACT_GAP_BLOCK_PX}px` : '6px',
    '--diffs-gap-inline': '8px',
    '--diffs-dark-bg': darkBg,
    '--diffs-light-bg': lightBg,
    '--diffs-addition-color-override': theme === 'dark' ? '#52A393' : '#2A7567',
    '--diffs-deletion-color-override': theme === 'dark' ? '#CC666E' : '#A8434B',
    '--diffs-modified-color-override': theme === 'dark' ? '#8BA2C2' : '#3D526F',
  } as CSSProperties;
}

const DIFFS_SHADOW_POLISH_CSS = /* css */ `
[data-diffs-header="default"] {
  border-bottom: 1px solid color-mix(in lab, var(--diffs-fg) 8%, var(--diffs-bg));
  min-height: 34px;
  padding-inline: 12px;
  font-size: 12px;
}
[data-column-number] {
  font-variant-numeric: tabular-nums;
}
`;

export function createPierreDiffOptions(params: {
  theme: ThemeMode;
  diffStyle: 'split' | 'unified';
  overflow?: 'scroll' | 'wrap';
  disableFileHeader?: boolean;
}): FileDiffOptions<undefined, undefined> {
  return {
    theme: { dark: 'pierre-dark', light: 'pierre-light' },
    themeType: params.theme,
    diffStyle: params.diffStyle,
    diffIndicators: 'bars',
    hunkSeparators: 'line-info-basic',
    lineDiffType: 'word-alt',
    lineHoverHighlight: 'both',
    overflow: params.overflow ?? 'scroll',
    disableFileHeader: params.disableFileHeader ?? false,
    disableLineNumbers: false,
    unsafeCSS: DIFFS_SHADOW_POLISH_CSS,
  };
}

export function createPierreFileOptions(params: {
  theme: ThemeMode;
  overflow?: 'scroll' | 'wrap';
  disableFileHeader?: boolean;
}): FileOptions<undefined, undefined> {
  return {
    theme: { dark: 'pierre-dark', light: 'pierre-light' },
    themeType: params.theme,
    lineHoverHighlight: 'both',
    overflow: params.overflow ?? 'scroll',
    disableFileHeader: params.disableFileHeader ?? true,
    disableLineNumbers: false,
    unsafeCSS: DIFFS_SHADOW_POLISH_CSS,
  };
}
