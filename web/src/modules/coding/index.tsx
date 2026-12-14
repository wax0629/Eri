import { Suspense, lazy } from 'react';
import { PanelSkeleton } from '../PanelState';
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

export const codingPack: PackDefinition = {
  id: 'coding',
  name: 'Coding Pack',
  tagline: 'Worktree 绑定、源码树与代码 Diff 对照',
  description: '提供本地文件树浏览与对话内代码 Diff 对照。',
  category: 'builtin',
  backendModules: ['pkg/modules/workspace'],
  contributedSlots: ['sidebar', 'session-header', 'message-renderer'],
  sidebarViews: [
    {
      id: 'files',
      title: 'Files',
      render: () => (
        <Suspense fallback={<PanelSkeleton />}>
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
      <Suspense fallback={<PanelSkeleton inline />}>
        <LazyInlineActionDiffCard action={action} session={session} />
      </Suspense>
    ),
    write: ({ action, session }) => (
      <Suspense fallback={<PanelSkeleton inline />}>
        <LazyInlineActionDiffCard action={action} session={session} />
      </Suspense>
    ),
  },
};
