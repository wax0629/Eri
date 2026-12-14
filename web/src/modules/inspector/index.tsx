import type { PackDefinition } from '../../types/eri';
import { lazy, Suspense } from 'react';
import { PanelSkeleton } from '../PanelState';

const TracePanel = lazy(() => import('./TracePanel').then((m) => ({ default: m.TracePanel })));
const ContextPanel = lazy(() => import('./ContextPanel').then((m) => ({ default: m.ContextPanel })));
const InboxPanel = lazy(() => import('./InboxPanel').then((m) => ({ default: m.InboxPanel })));

/**
 * Inspector Pack（零跨包依赖）：
 * 独立向 sidebar Slot 贡献 Trace、Context、Inbox 三项视图，关闭后立即整体卸载。
 */
export const inspectorPack: PackDefinition = {
  id: 'inspector',
  name: 'Inspector Pack',
  tagline: '5-Bucket Trace 耗时与计费、4-Layer Context 构成与 WAL Inbox',
  description: '独立提供 Trace、Context、Inbox 三项检视视图，与其他 Pack 零耦合。',
  category: 'builtin',
  backendModules: ['pkg/modules/telemetry', 'pkg/modules/context'],
  contributedSlots: ['sidebar'],
  sidebarViews: [
    {
      id: 'trace',
      title: 'Trace',
      render: () => (
        <Suspense fallback={<PanelSkeleton />}>
          <TracePanel />
        </Suspense>
      ),
    },
    {
      id: 'context',
      title: 'Context',
      render: () => (
        <Suspense fallback={<PanelSkeleton />}>
          <ContextPanel />
        </Suspense>
      ),
    },
    {
      id: 'inbox',
      title: 'Inbox',
      render: () => (
        <Suspense fallback={<PanelSkeleton />}>
          <InboxPanel />
        </Suspense>
      ),
    },
  ],
};
