import { AlertTriangle, FolderGit2, FolderX } from 'lucide-react';
import { useWorkbench } from '../../types/eri';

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
  const { activeSession } = useWorkbench();
  const { bindingMode, worktreePath, localDir, workspaceTrusted } = activeSession;

  const isBound = bindingMode === 'bound_repo';
  const isMissing = bindingMode === 'worktree_missing';
  const path = isMissing ? worktreePath : worktreePath ?? localDir;
  const label = isMissing ? 'Worktree 未就绪' : isBound ? formatCompactPath(path) : '纯对话';
  const Icon = isMissing ? AlertTriangle : isBound ? FolderGit2 : FolderX;

  return (
    <span
      className={`inline-flex h-6 items-center gap-1.5 rounded-md px-2 text-[12px] ${
        isMissing ? 'eri-capsule-warning' : 'eri-capsule-neutral'
      }`}
      title={path || label}
    >
      <Icon size={12.5} className="shrink-0" />
      <span className="max-w-[190px] truncate">{label}</span>
      {isBound && workspaceTrusted && (
        <span
          className="h-1.5 w-1.5 rounded-full shrink-0"
          style={{ backgroundColor: 'var(--status-success)' }}
          title="Trusted Workspace"
        />
      )}
    </span>
  );
}
