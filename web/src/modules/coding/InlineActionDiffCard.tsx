import { useEffect, useMemo, useRef, useState } from 'react';
import { File as PierreFile, MultiFileDiff } from '@pierre/diffs/react';
import type { FileContents } from '@pierre/diffs';
import {
  ArrowUpRight,
  ChevronDown,
  ChevronRight,
  ShieldAlert,
} from 'lucide-react';
import {
  useWorkbench,
  type ActionItem,
  type Session,
} from '../../types/eri';
import {
  PIERRE_COMPACT_GAP_BLOCK_PX,
  PIERRE_COMPACT_LINE_HEIGHT_PX,
  createPierreDiffOptions,
  createPierreFileOptions,
  getPierreDiffHostStyle,
} from './pierreTheme';

interface InlineActionDiffCardProps {
  action: ActionItem;
  session: Session;
}

/* 折叠时展示的完整代码行数；高度严格落在行边界上，绝不半行裁切 */
const COLLAPSED_VISIBLE_LINES = 10;
const COLLAPSED_HEIGHT_PX =
  PIERRE_COMPACT_GAP_BLOCK_PX + PIERRE_COMPACT_LINE_HEIGHT_PX * COLLAPSED_VISIBLE_LINES;

function getBasename(filePath: string): string {
  const parts = filePath.split('/');
  return parts[parts.length - 1] || filePath;
}

function countLines(text: string): number {
  const trimmed = text.endsWith('\n') ? text.slice(0, -1) : text;
  return trimmed.length === 0 ? 0 : trimmed.split('\n').length;
}

/* PolicyHook 越界拦截：单行披露，原因收进展开区（Core 默认会接管该状态，此处仅作兜底） */
function BlockedWriteRow({ action }: { action: ActionItem }) {
  const [open, setOpen] = useState(false);
  return (
    <div className="text-[13px]">
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        className="flex w-full min-w-0 items-center gap-1.5 py-1 text-left"
        aria-expanded={open}
      >
        <ChevronRight
          size={13.5}
          className="eri-chevron shrink-0"
          style={{
            color: 'var(--text-muted)',
            transform: open ? 'rotate(90deg)' : 'rotate(0deg)',
          }}
        />
        <ShieldAlert
          size={13.5}
          className="shrink-0"
          style={{ color: 'var(--status-danger-text)' }}
        />
        <span className="shrink-0 whitespace-nowrap" style={{ color: 'var(--text-secondary)' }}>
          PolicyHook 已拦截越界写入
        </span>
        <span className="shrink-0" style={{ color: 'var(--text-faint)' }}>
          ·
        </span>
        <span
          className="min-w-0 truncate font-mono text-[12.5px]"
          style={{ color: 'var(--text-primary)' }}
          title={action.targetPath ?? action.argsSummary}
        >
          {action.targetPath ?? action.argsSummary}
        </span>
      </button>
      {open && action.policyReason && (
        <p
          className="eri-disclosure-enter ml-[7px] mt-1 border-l pl-4 text-[12.5px] leading-relaxed"
          style={{ borderColor: 'var(--border-default)', color: 'var(--text-secondary)' }}
        >
          {action.policyReason}
        </p>
      )}
    </div>
  );
}

export function InlineActionDiffCard({ action }: InlineActionDiffCardProps) {
  const { theme, inspectActionInFiles, focusedDiffActionId } = useWorkbench();
  const [diffStyle, setDiffStyle] = useState<'unified' | 'split'>('unified');
  const [expanded, setExpanded] = useState(false);
  const [contentHeight, setContentHeight] = useState(0);
  const bodyRef = useRef<HTMLDivElement>(null);

  const diff = action.diff;
  /* 全新创建的文件（无旧内容）：用 <File /> 语法高亮呈现，而不是整片铺满新增色 */
  const isNewFile = Boolean(diff) && diff!.oldContent.trim().length === 0;

  const oldFile = useMemo<FileContents | null>(() => {
    if (!diff || isNewFile) return null;
    return { name: diff.filePath, contents: diff.oldContent };
  }, [diff, isNewFile]);

  const newFile = useMemo<FileContents | null>(() => {
    if (!diff) return null;
    return { name: diff.filePath, contents: diff.newContent };
  }, [diff]);

  const diffOptions = useMemo(
    () =>
      createPierreDiffOptions({
        theme,
        diffStyle,
        overflow: 'scroll',
        disableFileHeader: true,
      }),
    [theme, diffStyle]
  );

  const fileOptions = useMemo(
    () => createPierreFileOptions({ theme, overflow: 'scroll', disableFileHeader: true }),
    [theme]
  );

  const hostStyle = useMemo(
    () => getPierreDiffHostStyle(theme, { compact: true, surface: 'code' }),
    [theme]
  );

  /* 观测 Shadow DOM 宿主真实渲染高度，决定是否需要折叠 */
  useEffect(() => {
    const el = bodyRef.current;
    if (!el) return;
    const observer = new ResizeObserver((entries) => {
      const next = Math.round(entries[0]?.contentRect.height ?? 0);
      setContentHeight((prev) => (prev === next ? prev : next));
    });
    observer.observe(el);
    return () => observer.disconnect();
  }, [isNewFile, diffStyle]);

  if (action.state === 'BLOCKED' || !diff || !newFile) {
    return <BlockedWriteRow action={action} />;
  }

  const isFocusedInSidebar = focusedDiffActionId === diff.actionId;
  const verbLabel = isNewFile ? '已创建' : '已修改';
  const baseName = getBasename(diff.filePath);
  const totalLines = countLines(diff.newContent);
  const isCollapsible = contentHeight > COLLAPSED_HEIGHT_PX + PIERRE_COMPACT_LINE_HEIGHT_PX;
  const isClamped = isCollapsible && !expanded;
  const expandLabel = isNewFile ? `展开全部 ${totalLines} 行` : '展开完整 Diff';

  return (
    <div
      className="overflow-hidden rounded-lg transition-colors"
      style={{
        backgroundColor: 'var(--bg-code)',
        border: `1px solid ${
          isFocusedInSidebar ? 'var(--accent-border)' : 'var(--border-default)'
        }`,
      }}
    >
      {/* 单行克制头部 */}
      <div
        className="flex items-center justify-between gap-3 px-3 py-2"
        style={{
          backgroundColor: 'var(--bg-panel)',
          borderBottom: '1px solid var(--border-subtle)',
        }}
      >
        <div className="flex min-w-0 flex-1 items-center gap-1.5 text-[13px]" title={diff.filePath}>
          <span className="shrink-0 whitespace-nowrap" style={{ color: 'var(--text-secondary)' }}>
            {verbLabel}
          </span>
          <span
            className="min-w-0 truncate font-mono text-[12.5px] font-medium"
            style={{ color: 'var(--text-primary)' }}
          >
            {baseName}
          </span>
          <span className="inline-flex shrink-0 items-center gap-1 pl-0.5 font-mono text-[11.5px] tabular-nums">
            <span style={{ color: 'var(--diff-add-text)' }}>+{diff.addedLines}</span>
            {diff.removedLines > 0 && (
              <span style={{ color: 'var(--diff-del-text)' }}>-{diff.removedLines}</span>
            )}
          </span>
        </div>

        <div className="flex shrink-0 items-center gap-3 text-[12px]">
          {!isNewFile && (
            <button
              type="button"
              onClick={() => setDiffStyle((prev) => (prev === 'unified' ? 'split' : 'unified'))}
              className="whitespace-nowrap font-mono text-[11.5px] transition-colors hover:text-[var(--text-secondary)]"
              style={{ color: 'var(--text-muted)' }}
            >
              {diffStyle === 'unified' ? 'Split' : 'Unified'}
            </button>
          )}
          <button
            type="button"
            onClick={() => inspectActionInFiles(diff.actionId, diff.filePath)}
            className="inline-flex items-center gap-0.5 whitespace-nowrap font-medium transition-opacity hover:opacity-75"
            style={{ color: 'var(--accent-text)' }}
          >
            <span>在 Files 中查看</span>
            <ArrowUpRight size={12.5} />
          </button>
        </div>
      </div>

      {/* 代码区：折叠高度严格对齐行边界 + 底部渐隐 */}
      <div
        className="relative overflow-hidden"
        style={{ maxHeight: isClamped ? COLLAPSED_HEIGHT_PX : undefined }}
      >
        <div ref={bodyRef}>
          {isNewFile ? (
            <PierreFile file={newFile} options={fileOptions} style={hostStyle} />
          ) : (
            <MultiFileDiff
              oldFile={oldFile}
              newFile={newFile}
              options={diffOptions}
              style={hostStyle}
            />
          )}
        </div>
        {isClamped && (
          <div
            aria-hidden="true"
            className="pointer-events-none absolute inset-x-0 bottom-0 h-9"
            style={{
              background: 'linear-gradient(to bottom, transparent, var(--bg-code))',
            }}
          />
        )}
      </div>

      {isCollapsible && (
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          className="eri-pressable flex w-full items-center justify-center gap-1 py-1.5 text-[12px] hover:bg-[var(--bg-hover)] hover:text-[var(--text-secondary)]"
          style={{
            color: 'var(--text-muted)',
            borderTop: '1px solid var(--border-subtle)',
          }}
          aria-expanded={expanded}
        >
          <ChevronDown
            size={12.5}
            className="eri-chevron"
            style={{ transform: expanded ? 'rotate(180deg)' : 'rotate(0deg)' }}
          />
          <span>{expanded ? '收起' : expandLabel}</span>
        </button>
      )}
    </div>
  );
}
