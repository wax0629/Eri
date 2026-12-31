import { useEffect, useRef, useState } from 'react';
import { formatTaskApiError, listSessionTasks, readTaskOutput, stopTask, type TaskSnapshot, type TaskStatus } from '../../api/tasks';
import { isApiErrorStatus } from '../../api/transport';
import { useWorkbench } from '../../types/eri';
import { formatBytes, formatDurationMs } from './format';

export interface TasksApi { listSessionTasks: typeof listSessionTasks; readTaskOutput: typeof readTaskOutput; stopTask: typeof stopTask }
const defaultTasksApi: TasksApi = { listSessionTasks, readTaskOutput, stopTask };

interface TasksSectionProps { sessionId: string; refreshTick: number; tasksClient?: TasksApi; onSummaryChange?: (summary: string) => void }
interface OutputState { open: boolean; loading: boolean; text: string; nextOffset: number; eof: boolean; error?: string }

function taskStatusMeta(status: TaskStatus, exitCode?: number): { label: string; cls: string } {
  if (status === 'running') return { label: '运行中', cls: 'bg-[var(--status-info-bg)] text-[var(--status-info-text)]' };
  if (status === 'exited') {
    const failed = Boolean(exitCode && exitCode !== 0);
    return { label: exitCode !== undefined ? `已退出 (${exitCode})` : '已退出', cls: failed ? 'bg-[var(--status-danger-bg)] text-[var(--status-danger-text)]' : 'bg-[var(--status-success-bg)] text-[var(--status-success-text)]' };
  }
  if (status === 'stopped' || status === 'timed_out') return { label: status === 'stopped' ? '已停止' : '超时', cls: 'bg-[var(--status-warning-bg)] text-[var(--status-warning-text)]' };
  return { label: '失败', cls: 'bg-[var(--status-danger-bg)] text-[var(--status-danger-text)]' };
}

export function TasksSection({ sessionId, refreshTick, tasksClient = defaultTasksApi, onSummaryChange }: TasksSectionProps) {
  const { queuedSteers, cancelQueuedSteer, flushQueuedSteerNow, inboxPausedBySession, toggleSessionPause, notify } = useWorkbench();
  const sessionRef = useRef(sessionId);
  sessionRef.current = sessionId;

  const [tasks, setTasks] = useState<TaskSnapshot[]>([]);
  const [status, setStatus] = useState({ loading: false, error: null as string | null });
  const [stoppingIds, setStoppingIds] = useState<Record<string, boolean>>({});
  const [outputs, setOutputs] = useState<Record<string, OutputState>>({});

  const sessionSteers = queuedSteers.filter((s) => !sessionId || s.sessionId === sessionId);
  const sessionPaused = Boolean(sessionId && inboxPausedBySession[sessionId]);

  useEffect(() => {
    setOutputs({});
    if (!sessionId) { setTasks([]); setStatus({ loading: false, error: null }); return; }
    const ac = new AbortController();
    setStatus({ loading: true, error: null });
    tasksClient
      .listSessionTasks(sessionId, { include_finished: true }, ac.signal)
      .then((res) => { if (!ac.signal.aborted) setTasks(res.tasks); })
      .catch((err) => {
        if (ac.signal.aborted) return;
        if (isApiErrorStatus(err, 404)) { setTasks([]); return; }
        setStatus((s) => ({ ...s, error: formatTaskApiError(err, '加载后台任务失败') }));
      })
      .finally(() => { if (!ac.signal.aborted) setStatus((s) => ({ ...s, loading: false })); });
    return () => ac.abort();
  }, [sessionId, refreshTick, tasksClient]);

  useEffect(() => {
    const running = tasks.filter((t) => t.status === 'running').length;
    const parts = [running > 0 ? `${running} 运行中` : tasks.length > 0 ? `${tasks.length} 任务` : '', sessionSteers.length > 0 ? `${sessionSteers.length} 待入队` : ''].filter(Boolean);
    onSummaryChange?.(parts.join(' · ') || '空闲');
  }, [tasks, sessionSteers.length, onSummaryChange]);

  const fetchIncrementalOutput = async (taskId: string, reset = false) => {
    const target = sessionId;
    const offset = reset ? 0 : (outputs[taskId]?.nextOffset ?? 0);
    setOutputs((p) => ({ ...p, [taskId]: { open: true, loading: true, text: reset ? '' : (p[taskId]?.text ?? ''), nextOffset: offset, eof: p[taskId]?.eof ?? false } }));
    try {
      const res = await tasksClient.readTaskOutput(taskId, { offset, limit_bytes: 16384 });
      if (sessionRef.current !== target) return;
      setOutputs((p) => ({ ...p, [taskId]: { open: true, loading: false, text: (reset ? '' : (p[taskId]?.text ?? '')) + res.output, nextOffset: res.next_offset, eof: res.eof } }));
      setTasks((p) => p.map((t) => (t.task_id === taskId ? { ...t, status: res.status, output_bytes: res.total_bytes } : t)));
    } catch (err) {
      if (sessionRef.current !== target) return;
      setOutputs((p) => ({ ...p, [taskId]: { open: true, loading: false, text: p[taskId]?.text ?? '', nextOffset: p[taskId]?.nextOffset ?? 0, eof: p[taskId]?.eof ?? false, error: formatTaskApiError(err, '读取任务输出失败') } }));
    }
  };

  const handleToggleOutput = (taskId: string) => {
    const cur = outputs[taskId];
    if (cur?.open) setOutputs((p) => ({ ...p, [taskId]: { ...p[taskId], open: false } }));
    else void fetchIncrementalOutput(taskId, !cur);
  };

  const handleStopTask = async (taskId: string) => {
    if (stoppingIds[taskId]) return;
    const target = sessionId;
    setStoppingIds((p) => ({ ...p, [taskId]: true }));
    try {
      const updated = await tasksClient.stopTask(taskId);
      if (sessionRef.current === target) { setTasks((p) => p.map((t) => (t.task_id === taskId ? updated : t))); notify('已停止后台任务'); }
    } catch (err) {
      if (sessionRef.current === target) notify(formatTaskApiError(err, '停止任务失败'));
    } finally {
      if (sessionRef.current === target) setStoppingIds((p) => ({ ...p, [taskId]: false }));
    }
  };

  return (
    <div className="space-y-3 px-3.5 pb-3.5 pt-1 text-[12px]" data-testid="inspector-tasks-section">
      <div className="space-y-1.5">
        <div className="text-[11.5px] font-medium text-[var(--text-muted)]">后台 Bash 任务</div>
        {status.error && <p className="text-[var(--status-danger-text)]" role="alert">{status.error}</p>}
        {status.loading && tasks.length === 0 && <p className="text-[var(--text-muted)]">正在加载后台任务…</p>}
        {!status.loading && tasks.length === 0 && !status.error && <p className="text-[var(--text-muted)]">当前会话暂无后台任务。</p>}

        {tasks.map((task) => {
          const st = taskStatusMeta(task.status, task.exit_code);
          const out = outputs[task.task_id];
          return (
            <div key={task.task_id} className="space-y-1.5 py-2 first:border-t-0 first:pt-0 eri-hairline-t" data-testid={`inspector-task-${task.task_id}`}>
              <div className="flex items-start justify-between gap-2">
                <div className="min-w-0 space-y-0.5">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span className={`shrink-0 rounded px-1.5 py-0.5 text-[10.5px] font-medium ${st.cls}`}>{st.label}</span>
                    {task.daemon && <span className="rounded bg-[var(--bg-subtle)] px-1 py-0.5 text-[10px] text-[var(--text-secondary)]">守护进程</span>}
                    <span className="truncate font-mono text-[11.5px] text-[var(--text-primary)]" title={task.command}>{task.command}</span>
                  </div>
                  <div className="font-mono text-[11px] tabular-nums text-[var(--text-muted)]">
                    {formatDurationMs(task.duration_ms)} · {formatBytes(task.output_bytes)}{task.cwd ? ` · ${task.cwd}` : ''}
                  </div>
                </div>
                <div className="flex shrink-0 items-center gap-1">
                  <button type="button" data-testid={`task-output-toggle-${task.task_id}`} onClick={() => handleToggleOutput(task.task_id)} className="eri-pressable rounded px-2 py-1 text-[11.5px] text-[var(--text-secondary)] hover:bg-[var(--bg-hover)]">
                    {out?.open ? '收起输出' : '查看输出'}
                  </button>
                  {task.status === 'running' && (
                    <button type="button" disabled={Boolean(stoppingIds[task.task_id])} data-testid={`task-stop-${task.task_id}`} onClick={() => void handleStopTask(task.task_id)} className="eri-pressable eri-text-action-danger rounded px-2 py-1 text-[11.5px]">
                      {stoppingIds[task.task_id] ? '停止中…' : '停止'}
                    </button>
                  )}
                </div>
              </div>

              {out?.open && (
                <div className="space-y-1">
                  <div className="flex items-center justify-between text-[11px] text-[var(--text-muted)]">
                    <span className="font-mono tabular-nums">已读 {formatBytes(out.nextOffset)}{out.eof ? ' · 已到末尾' : ''}</span>
                    <button type="button" disabled={out.loading} data-testid={`task-output-more-${task.task_id}`} onClick={() => void fetchIncrementalOutput(task.task_id, false)} className="eri-text-action-accent text-[11px]">
                      {out.loading ? '读取中…' : '拉取增量'}
                    </button>
                  </div>
                  {out.error && <p className="text-[11px] text-[var(--status-danger-text)]">{out.error}</p>}
                  <pre className="max-h-48 overflow-auto whitespace-pre-wrap break-all rounded-md border border-[var(--border-subtle)] bg-[var(--bg-code)] p-2 font-mono text-[11px] leading-relaxed text-[var(--text-primary)]" data-testid={`task-output-body-${task.task_id}`}>
                    {out.text || '（暂无输出）'}
                  </pre>
                </div>
              )}
            </div>
          );
        })}
      </div>

      <div className="space-y-1.5 pt-2 eri-hairline-t">
        <div className="flex items-center justify-between gap-2">
          <span className="text-[11.5px] font-medium text-[var(--text-muted)]">待处理 Inbox 队列</span>
          {sessionPaused && <button type="button" onClick={() => void toggleSessionPause(sessionId)} className="eri-text-action-accent text-[11.5px]">恢复队列</button>}
        </div>
        {sessionPaused && <p className="text-[11.5px] text-[var(--status-warning-text)]">会话队列已暂停，新消息与事件暂缓执行。</p>}

        {sessionSteers.length === 0 ? (
          <p className="text-[var(--text-muted)]">当前无待处理队列消息。</p>
        ) : (
          <div className="space-y-1">
            {sessionSteers.map((steer) => {
              const busy = steer.status === 'expediting' || steer.status === 'canceling';
              return (
                <div key={steer.id} className="flex items-center justify-between gap-2 py-1 first:border-t-0 eri-hairline-t" data-testid={`inspector-inbox-${steer.id}`}>
                  <div className="min-w-0">
                    <div className="truncate text-[var(--text-primary)]">{steer.content}</div>
                    <div className="text-[11px] text-[var(--text-muted)]">{steer.createdAt}</div>
                  </div>
                  <div className="flex shrink-0 items-center gap-1">
                    <button type="button" disabled={busy} data-testid={`inbox-expedite-${steer.id}`} onClick={() => void flushQueuedSteerNow(steer.id)} className="eri-pressable rounded px-2 py-1 text-[11.5px] text-[var(--accent-text)] hover:bg-[var(--bg-hover)]">立即切入</button>
                    <button type="button" disabled={busy} data-testid={`inbox-cancel-${steer.id}`} onClick={() => void cancelQueuedSteer(steer.id)} className="eri-pressable eri-text-action-danger rounded px-2 py-1 text-[11.5px]">撤回</button>
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
}
