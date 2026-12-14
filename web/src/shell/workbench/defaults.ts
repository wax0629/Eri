import type { GroupedModels } from '../../api/types';
import type { Session, SidebarViewPref } from '../../types/eri';

export const DEFAULT_SIDEBAR_PREFS: SidebarViewPref[] = [
  { viewId: 'files', packId: 'coding', title: 'Files', visible: true, order: 0 },
  { viewId: 'trace', packId: 'inspector', title: 'Trace', visible: true, order: 1 },
  { viewId: 'context', packId: 'inspector', title: 'Context', visible: true, order: 2 },
  { viewId: 'inbox', packId: 'inspector', title: 'Inbox', visible: true, order: 3 },
];

export const EMPTY_GROUPED_MODELS: GroupedModels = {
  favorites: [],
  providers: [],
};

export const EMPTY_DRAFT_SESSION: Session = {
  id: '',
  projectId: '',
  title: '新对话',
  rawTitle: '',
  updatedAt: '',
  modelId: '',
  thinkingLevel: '',
  status: 'idle',
  bindingMode: 'unbound_chat',
  localDir: null,
  workspaceTrusted: false,
  activeRunId: '',
  version: 0,
  paused: false,
  archivedAt: null,
};
