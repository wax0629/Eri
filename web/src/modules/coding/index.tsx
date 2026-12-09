import { Suspense, lazy } from 'react';
import type { PackDefinition } from '../../types/eri';

const LazyFilesPanel = lazy(() =>
  import('./FilesPanel').then((m) => ({ default: m.FilesPanel }))
);

const LazyInlineActionDiffCard = lazy(() =>
  import('./InlineActionDiffCard').then((m) => ({
    default: m.InlineActionDiffCard,
  }))
);

const LazySessionWorkspaceCapsule = lazy(() =>
  import('./SessionWorkspaceCapsule').then((m) => ({
    default: m.SessionWorkspaceCapsule,
  }))
);

function CodingPanelFallback() {
  return (
    <div
      className="flex h-full items-center justify-center px-4 text-[12.5px]"
      style={{ color: 'var(--text-muted)' }}
    >
      正在加载 Coding Pack…
    </div>
  );
}

function CodingInlineFallback() {
  return (
    <div
      className="rounded-lg px-3 py-2 text-[12px]"
      style={{
        backgroundColor: 'var(--bg-code)',
        border: '1px solid var(--border-subtle)',
        color: 'var(--text-muted)',
      }}
    >
      正在加载代码预览…
    </div>
  );
}

export const codingPack: PackDefinition = {
  id: 'coding',
  name: 'Coding Pack',
  tagline: 'Worktree 绑定、源码树与代码 Diff 对照',
  description: '提供本地文件树浏览、草稿冲突保护与对话内代码 Diff 对照。',
  category: 'builtin',
  backendModules: ['pkg/ext/coding'],
  contributedSlots: ['sidebar', 'session-header', 'message-renderer'],
  sidebarViews: [
    {
      id: 'files',
      title: 'Files',
      render: () => (
        <Suspense fallback={<CodingPanelFallback />}>
          <LazyFilesPanel />
        </Suspense>
      ),
    },
  ],
  renderSessionHeader: () => (
    <Suspense fallback={null}>
      <LazySessionWorkspaceCapsule />
    </Suspense>
  ),
  messageRenderers: {
    edit: ({ action, session }) => (
      <Suspense fallback={<CodingInlineFallback />}>
        <LazyInlineActionDiffCard action={action} session={session} />
      </Suspense>
    ),
    write: ({ action, session }) => (
      <Suspense fallback={<CodingInlineFallback />}>
        <LazyInlineActionDiffCard action={action} session={session} />
      </Suspense>
    ),
  },
};
