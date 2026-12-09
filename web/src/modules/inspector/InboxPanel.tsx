import { useMemo, useState } from 'react';
import { ArrowUpRight } from 'lucide-react';
import { useWorkbench, type InboxEvent } from '../../types/eri';
import { MOCK_INBOX_EVENTS } from '../../mock/data';

type InboxFilterMode = 'current' | 'all';

function getStatusDisplay(status: InboxEvent['status']): {
  label: string;
  dotColor: string;
  textColor: string;
} {
  switch (status) {
    case 'claimed':
      return {
        label: 'Claimed · 已注入执行',
        dotColor: 'var(--status-success)',
        textColor: 'var(--status-success-text)',
      };
    case 'coalesced':
      return {
        label: 'Coalesced · 追问合并',
        dotColor: 'var(--status-info)',
        textColor: 'var(--status-info-text)',
      };
    case 'queued':
      return {
        label: 'Queued · 定时排队',
        dotColor: 'var(--status-neutral)',
        textColor: 'var(--text-secondary)',
      };
    case 'blocked_paused':
      return {
        label: 'Blocked · 会话暂停',
        dotColor: 'var(--status-warning)',
        textColor: 'var(--status-warning-text)',
      };
  }
}

export function InboxPanel() {
  const { theme, sessions, activeSession, selectSession, toggleSessionPause } = useWorkbench();
  const [filterMode, setFilterMode] = useState<InboxFilterMode>('all');

  const resolvedEvents = useMemo(() => {
    return MOCK_INBOX_EVENTS.map((evt): InboxEvent => {
      const targetSession = sessions.find((s) => s.id === evt.sessionId);
      if (!targetSession) return evt;

      if (evt.status === 'queued' && targetSession.status === 'paused') {
        return {
          ...evt,
          status: 'blocked_paused',
          blockedReason: '当前会话已暂停，定时任务暂存 SQLite WAL 队列等待恢复',
        };
      }

      if (
        evt.id === 'evt_04' &&
        targetSession.status !== 'paused' &&
        targetSession.bindingMode === 'bound_repo'
      ) {
        return {
          ...evt,
          status: 'queued',
          blockedReason: undefined,
        };
      }

      return evt;
    });
  }, [sessions]);

  const filteredEvents = useMemo(() => {
    if (filterMode === 'current') {
      return resolvedEvents.filter((e) => e.sessionId === activeSession.id);
    }
    return resolvedEvents;
  }, [resolvedEvents, filterMode, activeSession.id]);

  const isCurrentPaused = activeSession.status === 'paused';

  return (
    <div
      className="flex h-full w-full flex-col overflow-y-auto"
      style={{ scrollbarGutter: 'stable' }}
    >
      {/* 1. 范围切换与当前会话暂停开关 */}
      <div className="flex items-center justify-between gap-3 px-4 py-3 shrink-0 eri-hairline-b">
        <div
          className="inline-flex items-center rounded-lg p-0.5"
          style={{ backgroundColor: 'var(--bg-subtle)' }}
          role="tablist"
          aria-label="筛选 WAL Inbox 范围"
        >
          <button
            type="button"
            role="tab"
            aria-selected={filterMode === 'current'}
            onClick={() => setFilterMode('current')}
            className="rounded-md px-3 py-1 text-[12.5px] font-medium transition-all"
            style={{
              backgroundColor: filterMode === 'current' ? 'var(--bg-elevated)' : 'transparent',
              color: filterMode === 'current' ? 'var(--text-primary)' : 'var(--text-secondary)',
              boxShadow:
                filterMode === 'current' ? '0 1px 2px rgba(15, 23, 42, 0.06)' : undefined,
            }}
          >
            当前会话
          </button>

          <button
            type="button"
            role="tab"
            aria-selected={filterMode === 'all'}
            onClick={() => setFilterMode('all')}
            className="rounded-md px-3 py-1 text-[12.5px] font-medium transition-all"
            style={{
              backgroundColor: filterMode === 'all' ? 'var(--bg-elevated)' : 'transparent',
              color: filterMode === 'all' ? 'var(--text-primary)' : 'var(--text-secondary)',
              boxShadow:
                filterMode === 'all' ? '0 1px 2px rgba(15, 23, 42, 0.06)' : undefined,
            }}
          >
            全部会话
          </button>
        </div>

        <button
          type="button"
          onClick={() => toggleSessionPause(activeSession.id)}
          className="text-[12px] transition-colors hover:underline shrink-0"
          style={{
            color: isCurrentPaused ? 'var(--status-warning-text)' : 'var(--text-secondary)',
          }}
        >
          {isCurrentPaused ? '恢复会话接收' : '暂停当前会话'}
        </button>
      </div>

      {/* 2. 扁平分隔队列列表（零嵌套卡片） */}
      {filteredEvents.length === 0 ? (
        <div className="flex flex-1 flex-col items-center justify-center px-6 py-12 text-center space-y-3">
          <img
            src={
              theme === 'dark'
                ? '/brand/svg/eri-icon-macos.svg'
                : '/brand/svg/eri-mark.svg'
            }
            alt="Eri"
            className="h-10 w-10 object-contain opacity-75"
            draggable={false}
          />
          <div className="text-[13px] font-medium" style={{ color: 'var(--text-secondary)' }}>
            当前会话暂无排队事件
          </div>
          <p className="text-[12px] max-w-[248px]" style={{ color: 'var(--text-muted)' }}>
            运行中的追问合并、Steer 插话与 Cron / Dream 定时任务会在此处排队。
          </p>
          <button
            type="button"
            onClick={() => setFilterMode('all')}
            className="pt-1 text-[12.5px] font-medium transition-colors hover:underline"
            style={{ color: 'var(--accent-text)' }}
          >
            查看全部会话 Inbox
          </button>
        </div>
      ) : (
        <div className="divide-y" style={{ borderColor: 'var(--border-subtle)' }}>
          {filteredEvents.map((evt) => {
            const statusMeta = getStatusDisplay(evt.status);
            const isOtherSession = evt.sessionId !== activeSession.id;

            return (
              <div key={evt.id} className="px-4 py-3.5 space-y-1.5">
                <div className="flex items-center justify-between gap-2">
                  <div className="flex items-center gap-2 min-w-0">
                    <span
                      className="h-2 w-2 rounded-full shrink-0"
                      style={{ backgroundColor: statusMeta.dotColor }}
                    />
                    <span
                      className="text-[12px] font-medium truncate"
                      style={{ color: statusMeta.textColor }}
                    >
                      {statusMeta.label}
                    </span>
                  </div>

                  <span
                    className="text-[11.5px] tabular-nums shrink-0"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    {evt.scheduleSpec ?? evt.createdAt}
                  </span>
                </div>

                <div
                  className="text-[13px] leading-relaxed"
                  style={{ color: 'var(--text-primary)' }}
                >
                  {evt.summary}
                </div>

                {evt.blockedReason && (
                  <div
                    className="text-[12px] leading-relaxed"
                    style={{ color: 'var(--status-warning-text)' }}
                  >
                    原因：{evt.blockedReason}
                  </div>
                )}

                {filterMode === 'all' && isOtherSession && (
                  <div className="flex items-center justify-between gap-2 pt-0.5 text-[11.5px]">
                    <span className="truncate" style={{ color: 'var(--text-muted)' }}>
                      会话：{evt.sessionTitle}
                    </span>
                    <button
                      type="button"
                      onClick={() => selectSession(evt.sessionId)}
                      className="inline-flex items-center gap-0.5 shrink-0 transition-colors hover:underline"
                      style={{ color: 'var(--accent-text)' }}
                    >
                      <span>切换</span>
                      <ArrowUpRight size={11} />
                    </button>
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}
