import type { PackDefinition } from '../../types/eri';
import { TracePanel } from './TracePanel';
import { ContextPanel } from './ContextPanel';
import { InboxPanel } from './InboxPanel';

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
  backendModules: ['pkg/ext/telemetry', 'pkg/ext/context'],
  contributedSlots: ['sidebar'],
  sidebarViews: [
    {
      id: 'trace',
      title: 'Trace',
      render: () => <TracePanel />,
    },
    {
      id: 'context',
      title: 'Context',
      render: () => <ContextPanel />,
    },
    {
      id: 'inbox',
      title: 'Inbox',
      render: () => <InboxPanel />,
    },
  ],
};
