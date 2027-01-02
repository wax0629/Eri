import { Fragment, type ReactNode } from 'react';
import type { ListSkillsResponse } from '../../api/knowledge';

export interface KnowledgeSkillsPaneProps {
  scopeSummary: string;
  loading: boolean;
  error: string | null;
  data: ListSkillsResponse | null;
}

const TONE = {
  info: { backgroundColor: 'var(--status-info-bg)', color: 'var(--status-info-text)', border: '1px solid var(--status-info-border)' },
  success: { backgroundColor: 'var(--status-success-bg)', color: 'var(--status-success-text)', border: '1px solid var(--status-success-border)' },
  warning: { backgroundColor: 'var(--status-warning-bg)', color: 'var(--status-warning-text)', border: '1px solid var(--status-warning-border)' },
  danger: { backgroundColor: 'var(--status-danger-bg)', color: 'var(--status-danger-text)', border: '1px solid var(--status-danger-border)' },
  neutral: { backgroundColor: 'var(--status-neutral-bg)', color: 'var(--status-neutral-text)', border: '1px solid var(--status-neutral-border)' },
} as const;

const HAIRLINE = { borderTop: '1px solid var(--border-subtle)', borderBottom: '1px solid var(--border-subtle)' } as const;

function skillSourceBadge(source: string) {
  if (source === 'workspace') return { label: '工作区 · workspace', style: TONE.info };
  if (source === 'personal') return { label: '个人 · personal', style: TONE.neutral };
  if (source === 'pack' || source.startsWith('pack:')) return { label: `扩展包 · ${source}`, style: TONE.success };
  if (source === 'builtin') return { label: '内置 · builtin', style: TONE.neutral };
  return { label: source || '未知来源', style: TONE.neutral };
}

function renderSlashBreakPath(text: string): ReactNode {
  if (!text || !text.includes('/')) return text;
  const segments = text.split('/');
  return segments.map((seg, idx) =>
    idx < segments.length - 1 ? (
      <Fragment key={idx}>
        {seg}/{idx === 0 && seg === '' ? null : <wbr />}
      </Fragment>
    ) : (
      <Fragment key={idx}>{seg}</Fragment>
    )
  );
}

export function KnowledgeSkillsPane({ scopeSummary, loading, error, data }: KnowledgeSkillsPaneProps) {
  const agents = data?.agents_md;
  const items = data?.items ?? [];
  const archivedCount = items.filter((it) => it.archived).length;

  return (
    <div className="flex-1 overflow-y-auto px-5 py-4 space-y-5">
      <div className="space-y-1">
        <div className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>{scopeSummary}</div>
        <p className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
          只读检视 · 同名技能按 workspace &gt; personal &gt; pack &gt; builtin 静默覆盖去重，均指向真实磁盘路径。
        </p>
      </div>

      {error && <div role="alert" className="rounded-md px-3 py-2 text-[12px]" style={TONE.danger}>{error}</div>}

      {loading && !data ? (
        <div className="py-8 text-center text-[12.5px]" style={{ color: 'var(--text-muted)' }}>正在读取生效技能与 AGENTS.md 状态…</div>
      ) : (
        <>
          <section aria-label="工作目录 AGENTS.md 状态" className="space-y-2">
            <h4 className="text-[12.5px] font-medium" style={{ color: 'var(--text-primary)' }}>工作目录根 AGENTS.md</h4>
            <div className="divide-y text-[12.5px]" style={HAIRLINE}>
              <div className="flex items-center justify-between gap-4 py-2.5">
                <span style={{ color: 'var(--text-secondary)' }}>加载状态</span>
                <span className="inline-flex items-center gap-2">
                  <span className="inline-flex items-center gap-1.5">
                    <span className="h-1.5 w-1.5 rounded-full" style={{ backgroundColor: agents?.loaded ? 'var(--status-success)' : 'var(--status-neutral)' }} aria-hidden="true" />
                    <span style={{ color: agents?.loaded ? 'var(--status-success-text)' : 'var(--text-muted)' }}>{agents?.loaded ? '已加载' : '未加载'}</span>
                  </span>
                  {agents?.loaded && agents.truncated && (
                    <span className="inline-flex items-center rounded-xs px-1.5 py-0.5 text-[11px] leading-none" style={TONE.warning}>已截断</span>
                  )}
                </span>
              </div>

              {agents?.loaded ? (
                <>
                  <div className="flex items-start justify-between gap-4 py-2.5">
                    <span className="shrink-0" style={{ color: 'var(--text-secondary)' }}>磁盘路径</span>
                    <code className="min-w-0 break-words text-right font-mono text-[12px]" style={{ color: 'var(--text-primary)' }}>{renderSlashBreakPath(agents.path)}</code>
                  </div>
                  <div className="flex items-center justify-between gap-4 py-2.5">
                    <span style={{ color: 'var(--text-secondary)' }}>注入行数</span>
                    <span className="tabular-nums font-mono text-[12px]" style={{ color: agents.truncated ? 'var(--status-warning-text)' : 'var(--text-primary)' }}>{agents.lines} / {agents.total_lines} 行</span>
                  </div>
                  {agents.truncated && <div className="py-2 text-[12px]" style={{ color: 'var(--status-warning-text)' }}>AGENTS.md 超出首屏注入上限，已截断至前 {agents.lines} 行（共 {agents.total_lines} 行）；模型可按需通过 read 继续读取剩余内容。</div>}
                </>
              ) : agents?.path ? (
                <>
                  <div className="flex items-start justify-between gap-4 py-2.5">
                    <span className="shrink-0" style={{ color: 'var(--text-secondary)' }}>磁盘路径</span>
                    <code className="min-w-0 break-words text-right font-mono text-[12px]" style={{ color: 'var(--text-primary)' }}>{renderSlashBreakPath(agents.path)}</code>
                  </div>
                  <div className="py-2.5 text-[12px]" style={{ color: 'var(--text-muted)' }}>文件内容为空。</div>
                </>
              ) : (
                <div className="py-2.5 text-[12px]" style={{ color: 'var(--text-muted)' }}>当前上下文未绑定就绪工作目录，或目录根下未找到 AGENTS.md。</div>
              )}
            </div>
          </section>

          <section aria-label="生效 Skill 清单" className="space-y-2">
            <div className="flex items-center justify-between gap-2">
              <h4 className="text-[12.5px] font-medium" style={{ color: 'var(--text-primary)' }}>生效技能清单</h4>
              <span className="text-[12px] tabular-nums" style={{ color: 'var(--text-muted)' }}>共 {items.length} 项{archivedCount > 0 ? `（含 ${archivedCount} 项已归档）` : ''}</span>
            </div>

            {items.length === 0 ? (
              <div className="py-6 text-center text-[12.5px]" style={{ borderTop: '1px solid var(--border-subtle)', color: 'var(--text-muted)' }}>当前上下文暂无生效技能。</div>
            ) : (
              <ul className="divide-y" style={HAIRLINE}>
                {items.map((item) => {
                  const badge = skillSourceBadge(item.source);
                  return (
                    <li key={`${item.source}:${item.name}:${item.path}`} className="space-y-1 py-3">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>{item.name}</span>
                        <span className="inline-flex items-center rounded-xs px-1.5 py-0.5 font-mono text-[11px] leading-none" style={badge.style}>{badge.label}</span>
                        {item.archived && <><span className="inline-flex items-center rounded-xs px-1.5 py-0.5 text-[11px] leading-none" style={TONE.warning}>archived</span><span className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>已归档 · 不进入 L0 索引</span></>}
                      </div>
                      {item.description && <p className="text-[12.5px] leading-relaxed" style={{ color: 'var(--text-secondary)' }}>{item.description}</p>}
                      <code className="block break-words font-mono text-[11.5px]" style={{ color: 'var(--text-muted)' }}>{renderSlashBreakPath(item.path)}</code>
                    </li>
                  );
                })}
              </ul>
            )}
          </section>
        </>
      )}
    </div>
  );
}
