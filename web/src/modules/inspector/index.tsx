import { Suspense, lazy } from 'react';
import { PanelSkeleton } from '../PanelState';
import type { PackDefinition } from '../../types/eri';

const LazyInspectorPanel = lazy(() =>
  import('./InspectorPanel').then((m) => ({ default: m.InspectorPanel })),
);

export const inspectorPack: PackDefinition = {
  id: 'inspector',
  name: 'Inspector Pack',
  tagline: '五桶账单、实际发包透视、首字延迟时间线与后台任务聚合',
  description: '在右侧栏按需提供 Usage、Context、Trace、Tasks 四分区白盒观测视图。',
  category: 'builtin',
  backendModules: ['pkg/modules/telemetry'],
  contributedSlots: ['sidebar'],
  sidebarViews: [
    {
      id: 'inspector',
      title: 'Inspector',
      render: () => (
        <Suspense fallback={<PanelSkeleton />}>
          <LazyInspectorPanel />
        </Suspense>
      ),
    },
  ],
};
