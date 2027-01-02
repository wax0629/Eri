import { useMemo, useRef } from 'react';
import * as Dialog from '@radix-ui/react-dialog';
import { AlertTriangle, ArrowRightLeft, Cpu, GitFork, Minimize2, X } from 'lucide-react';
import type { Message, ThemeMode } from '../../types/eri';

export type SlashCommandName = 'compact' | 'handoff' | 'fork';
export interface SlashCommandItem { name: SlashCommandName; label: string; description: string; }

export const SLASH_COMMANDS: readonly SlashCommandItem[] = [
  { name: 'compact', label: '压缩上下文', description: '生成锚定摘要并缩减当前会话历史长度' },
  { name: 'handoff', label: '交接至新会话', description: '整理当前进展摘要并自动切入新继任会话' },
  { name: 'fork', label: '从历史步骤分叉', description: '选择本会话已完成轮次或步骤创建独立子会话' },
];

export function matchSlashQuery(draft: string): string | null {
  const m = draft.match(/^\s*\/([a-zA-Z0-9_-]*)$/);
  return m ? m[1] : null;
}

export function filterSlashCommands(query: string): SlashCommandItem[] {
  const q = query.trim().toLowerCase();
  return q ? SLASH_COMMANDS.filter((c) => c.name.includes(q) || c.label.toLowerCase().includes(q)) : [...SLASH_COMMANDS];
}

export function parseDirectSlashSubmission(draft: string): { command: SlashCommandName; instructions: string } | null {
  const m = draft.match(/^\s*\/(compact|handoff|fork)(?:\s+([\s\S]*))?$/i);
  return m ? { command: m[1].toLowerCase() as SlashCommandName, instructions: (m[2] ?? '').trim() } : null;
}

function SlashCommandIcon({ name }: { name: SlashCommandName }) {
  const props = { size: 14, className: 'shrink-0', style: { color: 'var(--text-muted)' } };
  return name === 'compact' ? <Minimize2 {...props} /> : name === 'handoff' ? <ArrowRightLeft {...props} /> : <GitFork {...props} />;
}

export interface SlashCommandMenuProps {
  items: SlashCommandItem[];
  activeIndex: number;
  hasSession: boolean;
  isRunActive: boolean;
  busyAction?: 'compact' | 'handoff' | 'fork' | null;
  onHighlight: (index: number) => void;
  onSelect: (command: SlashCommandName) => void;
}

export function SlashCommandMenu({
  items, activeIndex, hasSession, isRunActive, busyAction, onHighlight, onSelect,
}: SlashCommandMenuProps) {
  if (items.length === 0) return null;
  const statusHint = busyAction ? '处理中' : !hasSession ? '需先选择会话' : isRunActive ? '运行中暂不可用' : null;

  return (
    <div role="listbox" aria-label="上下文斜杠命令" data-testid="slash-command-menu" className="eri-popover-surface eri-disclosure-enter p-1.5">
      <div className="space-y-0.5">
        {items.map((cmd, idx) => {
          const selected = idx === activeIndex;
          return (
            <button
              key={cmd.name}
              type="button"
              role="option"
              aria-selected={selected}
              data-selected={selected ? 'true' : undefined}
              data-slash-command={cmd.name}
              onMouseEnter={() => onHighlight(idx)}
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => onSelect(cmd.name)}
              className="eri-selectable-row flex w-full items-center justify-between gap-3 rounded-md px-2.5 py-2 text-left focus:outline-none"
            >
              <div className="flex min-w-0 items-center gap-2.5">
                <SlashCommandIcon name={cmd.name} />
                <div className="min-w-0">
                  <div className="flex items-baseline gap-2">
                    <span className="font-mono text-[12.5px] font-medium" style={{ color: 'var(--text-primary)' }}>/{cmd.name}</span>
                    <span className="text-[12.5px]" style={{ color: 'var(--text-secondary)' }}>{cmd.label}</span>
                  </div>
                  <div className="truncate text-[11.5px]" style={{ color: 'var(--text-muted)' }}>{cmd.description}</div>
                </div>
              </div>
              {statusHint && <span className="shrink-0 text-[11px]" style={{ color: 'var(--text-muted)' }}>{statusHint}</span>}
            </button>
          );
        })}
      </div>
    </div>
  );
}

export function messageBlocksFork(msg: Message): boolean {
  if (msg.isStreaming) return true;
  if (!msg.actions?.length) return false;
  if (msg.actions.some((a) => a.state === 'UNKNOWN')) return true;
  // Aborted/errored streams never create SQLite actions or tool_results; partial tool_use blocks do not block fork.
  if (msg.stopReason === 'aborted' || msg.stopReason === 'error') return false;
  return msg.actions.some((a) => a.state === 'running' || a.state === 'pending');
}

const canForkMessage = (msg: Message) =>
  Boolean(msg.forkTarget || (msg.role === 'assistant' && msg.runId && msg.stepNumber > 0) || (typeof msg.seq === 'number' && msg.seq >= 0));

function stripMarkdownPreview(raw: string): string {
  return raw
    .replace(/`{3,}[a-zA-Z0-9_-]*\s*/g, ' ')
    .replace(/~{3,}[a-zA-Z0-9_-]*\s*/g, ' ')
    .replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1')
    .replace(/\[([^\]]+)\]\([^)]*\)/g, '$1')
    .replace(/^\s*#{1,6}\s+/gm, '')
    .replace(/^\s*(?:>\s*)+/gm, '')
    .replace(/^\s*[-*+]\s+/gm, '')
    .replace(/`([^`]+)`/g, '$1')
    .replace(/`/g, '')
    .replace(/\*\*([^*]+)\*\*/g, '$1')
    .replace(/__([^_]+)__/g, '$1')
    .replace(/~~([^~]+)~~/g, '$1')
    .replace(/\*{2,}/g, '')
    .replace(/(^|[\s(])\*([^*\n]+)\*(?=[\s).,!?:;]|$)/g, '$1$2')
    .replace(/(^|[\s(])_([^_\n]+)_(?=[\s).,!?:;]|$)/g, '$1$2')
    .replace(/\s+/g, ' ')
    .trim();
}

function summarizeForkPreview(msg: Message): string {
  const plain = stripMarkdownPreview(msg.content);
  const collapsed = plain || msg.content.replace(/\s+/g, ' ').trim();
  if (collapsed) return collapsed.length > 96 ? `${collapsed.slice(0, 96)}…` : collapsed;
  if (msg.actions?.length) {
    const names = [...new Set(msg.actions.map((a) => a.toolName))].slice(0, 3).join('、');
    return `执行了 ${msg.actions.length} 项工具操作（${names}）`;
  }
  return msg.thinking ? '思考过程步骤' : '空内容步骤';
}

export interface ForkCandidate {
  key: string;
  message: Message;
  roleLabel: string;
  stepTag: string;
  preview: string;
}

export function buildForkCandidates(messages: Message[]): { candidates: ForkCandidate[]; filteredCount: number } {
  const candidates: ForkCandidate[] = [];
  let filteredCount = 0;
  let blockedByEarlierIncomplete = false;
  let userTurn = 0;

  for (const msg of messages) {
    if (msg.role === 'user' && msg.synthetic) continue;
    const currentUserTurn = msg.role === 'user' ? ++userTurn : 0;
    // SQLite ValidateForkBoundary rejects any cut_seq >= an unfinished/UNKNOWN action's seq.
    if (messageBlocksFork(msg) || blockedByEarlierIncomplete) {
      blockedByEarlierIncomplete = true;
      filteredCount += 1;
      continue;
    }
    if (!canForkMessage(msg)) continue;
    candidates.push({
      key: msg.renderKey ?? msg.id,
      message: msg,
      roleLabel: msg.role === 'user' ? '用户' : 'Eri',
      stepTag:
        msg.role === 'user'
          ? `第 ${currentUserTurn} 轮`
          : msg.stepNumber > 0
            ? `第 ${msg.stepNumber} 步`
            : '',
      preview: summarizeForkPreview(msg),
    });
  }
  return { candidates, filteredCount };
}

export interface ForkSessionDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  sessionTitle: string;
  messages: Message[];
  busy: boolean;
  onFork: (message: Message) => Promise<unknown>;
}

export function ForkSessionDialog({ open, onOpenChange, sessionTitle, messages, busy, onFork }: ForkSessionDialogProps) {
  const contentRef = useRef<HTMLDivElement | null>(null);
  const { candidates, filteredCount } = useMemo(() => buildForkCandidates(messages), [messages]);
  const handleSelect = async (msg: Message) => {
    if (!busy && (await onFork(msg))) onOpenChange(false);
  };

  return (
    <Dialog.Root open={open} onOpenChange={(next) => (!busy || next) && onOpenChange(next)}>
      <Dialog.Portal>
        <Dialog.Overlay className="eri-dialog-overlay fixed inset-0 z-40" style={{ backgroundColor: 'var(--bg-overlay)' }} />
        <Dialog.Content
          ref={contentRef}
          tabIndex={-1}
          onOpenAutoFocus={(e) => { e.preventDefault(); contentRef.current?.focus(); }}
          data-testid="fork-session-dialog"
          className="eri-dialog-content fixed left-1/2 top-1/2 z-50 flex max-h-[80vh] w-[540px] max-w-[94vw] -translate-x-1/2 -translate-y-1/2 flex-col overflow-hidden rounded-xl focus:outline-none"
          style={{ backgroundColor: 'var(--bg-elevated)', border: '1px solid var(--border-default)', boxShadow: 'var(--shadow-popover)' }}
        >
          <div className="flex shrink-0 items-center justify-between px-5 py-3.5 eri-hairline-b">
            <div className="min-w-0">
              <Dialog.Title className="truncate text-[14px] font-medium tracking-[-0.012em]" style={{ color: 'var(--text-primary)' }}>
                从历史步骤分叉 · {sessionTitle}
              </Dialog.Title>
              <Dialog.Description className="mt-0.5 text-[12px]" style={{ color: 'var(--text-muted)' }}>
                选择一个已完成的历史节点创建独立子会话，不改动本地文件。
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                disabled={busy}
                className="eri-pressable-icon inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-muted)' }}
                aria-label="关闭分叉选择弹窗"
              >
                <X size={16} />
              </button>
            </Dialog.Close>
          </div>

          <div className="flex-1 overflow-y-auto px-3 py-3">
            {filteredCount > 0 && (
              <div
                className="mb-2.5 rounded-lg px-3 py-2 text-[12px]"
                style={{ backgroundColor: 'var(--bg-code)', border: '1px solid var(--border-subtle)', color: 'var(--text-muted)' }}
              >
                已自动过滤 {filteredCount} 个未完成或含中断（UNKNOWN）动作的不可分叉步骤
              </div>
            )}
            {candidates.length === 0 ? (
              <div className="py-10 text-center text-[13px]" style={{ color: 'var(--text-muted)' }}>
                当前会话暂无可分叉的已完成轮次或步骤。
              </div>
            ) : (
              <div className="space-y-1">
                {candidates.map((item) => (
                  <button
                    key={item.key}
                    type="button"
                    disabled={busy}
                    data-fork-candidate-id={item.message.id}
                    onClick={() => void handleSelect(item.message)}
                    className="eri-selectable-row group flex w-full items-start justify-between gap-3 rounded-lg px-3 py-2.5 text-left"
                  >
                    <div className="min-w-0 flex-1 space-y-0.5">
                      <div className="flex items-center gap-2 text-[12px]">
                        <span className="font-medium" style={{ color: 'var(--text-primary)' }}>{item.roleLabel}</span>
                        {item.stepTag && <span className="font-mono text-[11.5px] tabular-nums" style={{ color: 'var(--text-muted)' }}>{item.stepTag}</span>}
                        {item.message.timestamp && <span className="tabular-nums text-[11.5px]" style={{ color: 'var(--text-muted)' }}>{item.message.timestamp}</span>}
                      </div>
                      <div className="truncate text-[13px]" style={{ color: 'var(--text-secondary)' }} title={item.preview}>
                        {item.preview}
                      </div>
                    </div>
                    <span className="mt-0.5 inline-flex shrink-0 items-center gap-1 text-[12px]" style={{ color: 'var(--accent-text)' }}>
                      <GitFork size={12} />
                      <span>{busy ? '分叉中…' : '分叉'}</span>
                    </span>
                  </button>
                ))}
              </div>
            )}
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

export function isContextExhaustedMessage(message?: string): boolean {
  const trimmed = message?.trim() ?? '';
  return trimmed === 'context_exhausted' || trimmed.startsWith('context_exhausted:');
}

export interface ContextExhaustedCardProps {
  errorMessage: string;
  theme?: ThemeMode;
  busyAction?: 'compact' | 'handoff' | 'fork' | null;
  onHandoff: () => void;
  onOpenFork: () => void;
  onSwitchModel: () => void;
}

export function ContextExhaustedCard({
  errorMessage, theme = 'light', busyAction, onHandoff, onOpenFork, onSwitchModel,
}: ContextExhaustedCardProps) {
  const detail = errorMessage.trim().replace(/^context_exhausted:?\s*/i, '').trim();
  const isBusy = Boolean(busyAction);

  return (
    <div
      role="alert"
      data-testid="context-exhausted-card"
      className="flex w-full min-w-0 items-start gap-2.5 rounded-xl px-4 py-3.5"
      style={{
        backgroundColor: theme === 'dark' ? 'rgba(201, 151, 87, 0.06)' : 'rgba(154, 107, 47, 0.04)',
        border: '1px solid var(--status-warning-border)',
      }}
    >
      <AlertTriangle size={16} className="mt-0.5 shrink-0" style={{ color: 'var(--status-warning-text)' }} />
      <div className="min-w-0 flex-1 space-y-2.5">
        <div className="space-y-1">
          <div className="text-[13.5px] font-semibold" style={{ color: 'var(--text-primary)' }}>上下文窗口已达上限</div>
          <p className="text-[13px] leading-[1.65]" style={{ color: 'var(--text-secondary)' }}>
            自动压缩后仍超出当前模型输入上限，本次运行已安全停止且未锁死会话。你可以交接至新会话、从历史步骤分叉，或切换更大上下文窗口的模型。
          </p>
          {detail && <div className="break-words font-mono text-[11.5px]" style={{ color: 'var(--text-muted)' }}>{detail}</div>}
        </div>
        <div className="flex flex-wrap items-center gap-2 pt-0.5">
          <button type="button" disabled={isBusy} onClick={onHandoff} className="eri-btn-primary inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[12px] font-medium">
            <ArrowRightLeft size={12} />
            <span className="leading-none">{busyAction === 'handoff' ? '交接中…' : '交接至新会话 (/handoff)'}</span>
          </button>
          <button
            type="button"
            disabled={isBusy}
            onClick={onOpenFork}
            className="eri-pressable inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[12px] hover:bg-[var(--bg-hover)]"
            style={{ color: 'var(--text-primary)', border: '1px solid var(--border-default)' }}
          >
            <GitFork size={12} />
            <span className="leading-none">从历史步骤分叉 (/fork)</span>
          </button>
          <button
            type="button"
            disabled={isBusy}
            onClick={onSwitchModel}
            className="eri-pressable inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[12px] hover:bg-[var(--bg-hover)]"
            style={{ color: 'var(--text-secondary)', border: '1px solid var(--border-default)' }}
          >
            <Cpu size={12} />
            <span className="leading-none">切换更大窗口模型</span>
          </button>
        </div>
      </div>
    </div>
  );
}
