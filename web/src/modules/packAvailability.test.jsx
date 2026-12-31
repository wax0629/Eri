import { describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import { WorkbenchStateContext } from '../types/eri';
import { AppShell } from '../shell/AppShell';
import { automationPack } from '../shell/SettingsModal';
import { DEFAULT_SIDEBAR_PREFS } from '../shell/workbench/defaults';
import { codingPack } from './coding';
import { inspectorPack } from './inspector';
import { gateWorkbench, isPackReady } from './packAvailability';

vi.mock('../shell/LeftNav', () => ({ LeftNav: () => null }));
vi.mock('../shell/SettingsModal', async (importOriginal) => {
  const actual = await importOriginal();
  return { ...actual, SettingsModal: () => null };
});
vi.mock('../shell/dialogue/DialogueView', async () => {
  const { ActionSlotDispatcher } = await import('../shell/dialogue/ActionBlocks');
  const action = { id: 'edit', toolName: 'edit', state: 'SUCCESS', diff: {} };
  return { DialogueView: () => <ActionSlotDispatcher action={action} session={{}} /> };
});

function workbench(modules) {
  return {
    packs: [codingPack, automationPack],
    runtimeCapabilities: modules ? { modules } : null,
    enabledPacks: { coding: true, inspector: false, automation: true },
    activeSession: { id: 'current', title: 'Current session' },
    activeStageMode: 'dialogue',
    sidebarPrefs: DEFAULT_SIDEBAR_PREFS,
    rightSidebarCollapsed: false,
    togglePack: vi.fn(),
    applyPackPreset: vi.fn(),
    inspectActionInFiles: vi.fn(),
  };
}

function render(state, children) {
  return renderToStaticMarkup(
    <WorkbenchStateContext.Provider value={state}>{children}</WorkbenchStateContext.Provider>
  );
}

describe('Pack availability', () => {
  it('declares migrated pkg/modules/* backend capability identifiers and registers single-tab inspector without deprecated 3-tab views', () => {
    expect(codingPack.backendModules).toEqual(['pkg/modules/workspace']);
    expect(inspectorPack.backendModules).toEqual(['pkg/modules/telemetry']);
    expect(automationPack.backendModules).toEqual(['pkg/modules/automation']);
    expect(DEFAULT_SIDEBAR_PREFS.map((p) => p.viewId)).toEqual(['files', 'inspector']);
  });

  it.each(
    [
      null,
      ['core'],
      ['core', 'pkg/modules/telemetry', 'pkg/modules/context'],
      ['core', 'pkg/ext/coding'],
    ].map((modules) => ({ modules })),
  )(
    'leaves no sidebar, empty inspector tabs, or inline Diff for $modules (Q5 5A & #7 U1)',
    ({ modules }) => {
      const state = workbench(modules);
      const html = render(state, <AppShell />);
      expect(html).not.toContain('right-sidebar');
      expect(html).not.toContain('Trace');
      expect(html).not.toContain('Context');
      expect(html).not.toContain('Inbox');
      expect(html).not.toContain('message-renderer');
      expect(html).not.toContain('正在加载视图');
      const gated = gateWorkbench(state);
      gated.togglePack('coding', true);
      gated.applyPackPreset('developer_workbench');
      gated.inspectActionInFiles('edit');
      expect(state.togglePack).not.toHaveBeenCalled();
      expect(state.applyPackPreset).not.toHaveBeenCalled();
      expect(state.inspectActionInFiles).not.toHaveBeenCalled();
    }
  );

  it('requires every module and restores preferences without auto-enabling a disabled Pack', () => {
    const state = workbench(['core']);
    state.enabledPacks.coding = false;
    expect(gateWorkbench(state).enabledPacks.automation).toBe(false);
    state.runtimeCapabilities.modules.push(...codingPack.backendModules, ...automationPack.backendModules);
    const ready = gateWorkbench(state);
    expect(ready.enabledPacks).toEqual({ coding: false, inspector: false, automation: true });
    ready.inspectActionInFiles('edit');
    expect(state.inspectActionInFiles).not.toHaveBeenCalled();
    ready.applyPackPreset('developer_workbench');
    expect(state.applyPackPreset).toHaveBeenCalledWith('developer_workbench');
    expect(isPackReady({ backendModules: [] }, undefined)).toBe(true);
  });

  it('hides the last view independently of enabled message contributions', () => {
    const state = workbench(codingPack.backendModules);
    state.packs = [{
      ...codingPack,
      renderSessionHeader: () => 'workspace-header',
      sidebarViews: [{ id: 'files', title: 'Files', render: () => 'files-content' }],
      messageRenderers: { edit: () => 'inline-diff' },
    }];
    expect(render(state, <AppShell />)).toContain('files-content');
    state.sidebarPrefs = [{ viewId: 'files', packId: 'coding', visible: false, order: 0 }];
    const html = render(state, <AppShell />);
    expect(html).not.toContain('right-sidebar');
    expect(html).toContain('workspace-header');
    expect(html).toContain('inline-diff');
  });
});
