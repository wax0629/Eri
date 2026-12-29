import { useCallback, useState, type ReactNode } from 'react';
import { ChevronRight, RefreshCw } from 'lucide-react';
import type { InspectorApi } from '../../api/inspector';
import { useWorkbench } from '../../types/eri';
import { ContextSection } from './ContextSection';
import { TasksSection, type TasksApi } from './TasksSection';
import { TraceSection, type TraceApi } from './TraceSection';
import { UsageSection } from './UsageSection';

type SectionKey = 'usage' | 'context' | 'trace' | 'tasks';

export interface InspectorPanelProps {
  inspectorClient?: InspectorApi;
  traceClient?: TraceApi;
  tasksClient?: TasksApi;
  defaultExpanded?: Partial<Record<SectionKey, boolean>>;
}

function CollapsibleSection({ id, title, summary, open, onToggle, children }: { id: SectionKey; title: string; summary: string; open: boolean; onToggle: () => void; children: ReactNode }) {
  return (
    <section className="eri-hairline-b" data-inspector-section={id}>
      <button type="button" aria-expanded={open} data-testid={`inspector-section-toggle-${id}`} onClick={onToggle} className="eri-pressable flex h-10 w-full items-center justify-between gap-2 px-3.5 text-left hover:bg-[var(--bg-hover)]">
        <span className="inline-flex min-w-0 items-center gap-1.5">
          <ChevronRight size={14} className={`eri-chevron shrink-0 text-[var(--text-muted)] ${open ? 'rotate-90' : ''}`} />
          <span className="text-[13px] font-medium text-[var(--text-primary)]">{title}</span>
        </span>
        {summary && <span className="truncate font-mono text-[11.5px] tabular-nums text-[var(--text-muted)]">{summary}</span>}
      </button>
      {open && <div className="eri-disclosure-enter">{children}</div>}
    </section>
  );
}

export function InspectorPanel({ inspectorClient, traceClient, tasksClient, defaultExpanded }: InspectorPanelProps = {}) {
  const { activeSessionId, activeSession, draftProjectId } = useWorkbench();
  const [refreshTick, setRefreshTick] = useState(0);
  const [expanded, setExpanded] = useState<Record<SectionKey, boolean>>({
    usage: defaultExpanded?.usage ?? true,
    context: defaultExpanded?.context ?? false,
    trace: defaultExpanded?.trace ?? true,
    tasks: defaultExpanded?.tasks ?? false,
  });
  const [summaries, setSummaries] = useState<Record<SectionKey, string>>({ usage: '', context: '', trace: '', tasks: '' });

  const toggle = useCallback((key: SectionKey) => setExpanded((p) => ({ ...p, [key]: !p[key] })), []);
  const setUsageSummary = useCallback((v: string) => setSummaries((p) => (p.usage === v ? p : { ...p, usage: v })), []);
  const setContextSummary = useCallback((v: string) => setSummaries((p) => (p.context === v ? p : { ...p, context: v })), []);
  const setTraceSummary = useCallback((v: string) => setSummaries((p) => (p.trace === v ? p : { ...p, trace: v })), []);
  const setTasksSummary = useCallback((v: string) => setSummaries((p) => (p.tasks === v ? p : { ...p, tasks: v })), []);

  const projectId = activeSession.projectId || draftProjectId || '';

  return (
    <div className="flex h-full min-h-0 flex-col" data-testid="inspector-panel">
      <div className="flex h-9 shrink-0 items-center justify-between gap-2 px-3.5 eri-hairline-b">
        <span className="truncate text-[12px] text-[var(--text-muted)]">{activeSessionId ? activeSession.title : '未选中会话'}</span>
        <button type="button" onClick={() => setRefreshTick((n) => n + 1)} className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md text-[var(--text-muted)] hover:bg-[var(--bg-hover)]" title="刷新观测数据" aria-label="刷新观测数据" data-testid="inspector-refresh-btn">
          <RefreshCw size={14} />
        </button>
      </div>
      <div className="flex-1 min-h-0 overflow-y-auto">
        <CollapsibleSection id="usage" title="Usage" summary={summaries.usage} open={expanded.usage} onToggle={() => toggle('usage')}>
          <UsageSection sessionId={activeSessionId} projectId={projectId} refreshTick={refreshTick} inspectorClient={inspectorClient} onSummaryChange={setUsageSummary} />
        </CollapsibleSection>
        <CollapsibleSection id="context" title="Context" summary={summaries.context} open={expanded.context} onToggle={() => toggle('context')}>
          <ContextSection sessionId={activeSessionId} refreshTick={refreshTick} inspectorClient={inspectorClient} onSummaryChange={setContextSummary} />
        </CollapsibleSection>
        <CollapsibleSection id="trace" title="Trace" summary={summaries.trace} open={expanded.trace} onToggle={() => toggle('trace')}>
          <TraceSection sessionId={activeSessionId} refreshTick={refreshTick} traceClient={traceClient} inspectorClient={inspectorClient} onSummaryChange={setTraceSummary} />
        </CollapsibleSection>
        <CollapsibleSection id="tasks" title="Tasks" summary={summaries.tasks} open={expanded.tasks} onToggle={() => toggle('tasks')}>
          <TasksSection sessionId={activeSessionId} refreshTick={refreshTick} tasksClient={tasksClient} onSummaryChange={setTasksSummary} />
        </CollapsibleSection>
      </div>
    </div>
  );
}
