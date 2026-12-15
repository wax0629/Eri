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

export const codingPack: PackDefinition = {
  id: 'coding',
  name: 'Coding Pack',
  tagline: '源码树浏览与对话内联文件变更对照',
  description: '提供本地工作区只读文件树与对话内联代码变更渲染。',
  category: 'builtin',
  backendModules: ['pkg/modules/workspace'],
  contributedSlots: ['sidebar', 'message-renderer'],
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
