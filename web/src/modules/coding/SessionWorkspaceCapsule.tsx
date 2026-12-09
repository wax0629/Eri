import * as DropdownMenu from '@radix-ui/react-dropdown-menu';
import {
  AlertTriangle,
  Check,
  ChevronDown,
  FolderGit2,
  FolderX,
} from 'lucide-react';
import { useWorkbench, type WorkspaceBindingMode } from '../../types/eri';

interface BindingOption {
  mode: WorkspaceBindingMode;
  label: string;
  pathHint: string;
  description: string;
}

const BINDING_OPTIONS: BindingOption[] = [
  {
    mode: 'bound_repo',
    label: '已绑定独立 Worktree',
    pathHint: '.worktrees/fix-len',
    description: '隔离当前分支修改，已启用 Workspace 边界写入保护。',
  },
  {
    mode: 'worktree_missing',
    label: '模拟 Worktree 缺失',
    pathHint: '/worktrees/fix-len',
    description: '验证专用 Worktree 不可用时，拒绝静默回退至主仓库根目录。',
  },
  {
    mode: 'unbound_chat',
    label: '纯对话模式',
    pathHint: '未绑定目录',
    description: '仅保留跨设备会话，不挂载本机任何文件系统路径。',
  },
];

function formatCompactPath(path: string | null | undefined): string {
  if (!path) return '未绑定目录';
  const worktreeIdx = path.indexOf('.worktrees/');
  if (worktreeIdx !== -1) {
    return path.slice(worktreeIdx);
  }
  const parts = path.split('/').filter(Boolean);
  if (parts.length <= 2) return path;
  return `…/${parts.slice(-2).join('/')}`;
}

export function SessionWorkspaceCapsule() {
  const { activeSession, setSessionBindingMode } = useWorkbench();
  const { bindingMode, worktreePath, localDir, workspaceTrusted } = activeSession;

  const isBound = bindingMode === 'bound_repo';
  const isMissing = bindingMode === 'worktree_missing';

  const capsuleText = isBound
    ? formatCompactPath(worktreePath ?? localDir)
    : isMissing
      ? `${worktreePath ?? '/worktrees/fix-len'} · Worktree 未就绪`
      : '纯对话';

  return (
    <DropdownMenu.Root>
      <DropdownMenu.Trigger asChild>
        <button
          type="button"
          className="inline-flex h-6 items-center gap-1.5 rounded-md px-2 text-[12px] transition-colors hover:bg-[var(--bg-hover)]"
          style={{
            backgroundColor: isMissing ? 'var(--status-warning-bg)' : 'var(--bg-subtle)',
            color: isMissing ? 'var(--status-warning-text)' : 'var(--text-secondary)',
          }}
          title={
            isBound
              ? `当前 Worktree：${worktreePath ?? localDir}${workspaceTrusted ? '（Trusted Workspace）' : ''}`
              : isMissing
                ? '专用 Worktree 不可用，已阻止静默回退至主仓库'
                : '纯对话模式（未绑定本地目录）'
          }
          aria-label="切换本地 Worktree 绑定状态"
        >
          {isBound && (
            <FolderGit2
              size={12.5}
              className="shrink-0"
              style={{ color: 'var(--text-secondary)' }}
            />
          )}
          {isMissing && (
            <AlertTriangle
              size={12.5}
              className="shrink-0"
              style={{ color: 'var(--status-warning-text)' }}
            />
          )}
          {bindingMode === 'unbound_chat' && (
            <FolderX
              size={12.5}
              className="shrink-0"
              style={{ color: 'var(--text-muted)' }}
            />
          )}

          <span
            className={
              isBound || isMissing
                ? 'font-mono text-[11.5px] truncate max-w-[190px]'
                : 'truncate'
            }
            style={{
              color: isMissing
                ? 'var(--status-warning-text)'
                : isBound
                  ? 'var(--text-primary)'
                  : 'var(--text-muted)',
            }}
          >
            {capsuleText}
          </span>

          {isBound && workspaceTrusted && (
            <span
              className="h-1.5 w-1.5 rounded-full shrink-0"
              style={{ backgroundColor: 'var(--status-success)' }}
              title="Trusted Workspace"
            />
          )}

          <ChevronDown size={11.5} style={{ color: 'var(--text-muted)' }} />
        </button>
      </DropdownMenu.Trigger>

      <DropdownMenu.Portal>
        <DropdownMenu.Content
          align="start"
          sideOffset={6}
          className="eri-popover-surface w-[316px] p-1.5 select-none"
        >
          <div
            className="px-2.5 py-1.5 text-[12px] font-medium eri-hairline-b mb-1"
            style={{ color: 'var(--text-secondary)' }}
          >
            本地 Worktree 绑定
          </div>

          <div className="space-y-0.5">
            {BINDING_OPTIONS.map((opt) => {
              const selected = bindingMode === opt.mode;
              return (
                <DropdownMenu.Item
                  key={opt.mode}
                  onSelect={() => setSessionBindingMode(activeSession.id, opt.mode)}
                  className="flex items-start gap-2 rounded-md px-2.5 py-2 outline-none cursor-pointer transition-colors hover:bg-[var(--bg-hover)] focus:bg-[var(--bg-hover)]"
                  style={{
                    backgroundColor: selected ? 'var(--bg-active)' : undefined,
                  }}
                >
                  <div className="mt-0.5 w-3.5 shrink-0 flex items-center justify-center">
                    {selected && (
                      <Check size={13} style={{ color: 'var(--text-primary)' }} />
                    )}
                  </div>
                  <div className="min-w-0 flex-1">
                    <div className="flex items-center justify-between gap-2">
                      <span
                        className="text-[12.5px] font-medium"
                        style={{ color: 'var(--text-primary)' }}
                      >
                        {opt.label}
                      </span>
                      <span
                        className="font-mono text-[11px] truncate"
                        style={{ color: 'var(--text-muted)' }}
                      >
                        {opt.pathHint}
                      </span>
                    </div>
                    <p
                      className="text-[11.5px] leading-relaxed mt-0.5"
                      style={{ color: 'var(--text-secondary)' }}
                    >
                      {opt.description}
                    </p>
                  </div>
                </DropdownMenu.Item>
              );
            })}
          </div>
        </DropdownMenu.Content>
      </DropdownMenu.Portal>
    </DropdownMenu.Root>
  );
}
