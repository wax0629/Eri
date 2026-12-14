import { describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import { WorkbenchStateContext } from '../types/eri';
import { AppShell } from '../shell/AppShell';
import { automationPack } from '../shell/SettingsModal';
import { codingPack } from './coding';
import { inspectorPack } from './inspector';
import { gateWorkbench, isPackReady } from './packAvailability';
import { TracePanel } from './inspector/TracePanel';
import { ContextPanel } from './inspector/ContextPanel';
import { InboxPanel } from './inspector/InboxPanel';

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
    packs: [codingPack, inspectorPack],
    runtimeCapabilities: modules ? { modules } : null,
    enabledPacks: { coding: true, inspector: true },
    activeSession: { id: 'current', title: 'Current session' },
    activeStageMode: 'dialogue',
    sidebarPrefs: [],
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
  it('declares migrated pkg/modules/* backend capability identifiers', () => {
    expect(codingPack.backendModules).toEqual(['pkg/modules/workspace']);
    expect(inspectorPack.backendModules).toEqual(['pkg/modules/telemetry', 'pkg/modules/context']);
    expect(automationPack.backendModules).toEqual(['pkg/modules/automation']);
  });

  it.each(
    [null, ['core'], ['core', 'pkg/modules/telemetry'], ['core', 'pkg/ext/coding']].map((modules) => ({ modules })),
  )(
    'leaves no sidebar, session header or inline Diff for $modules',
    ({ modules }) => {
      const state = workbench(modules);
      const html = render(state, <AppShell />);
      expect(html).not.toContain('right-sidebar');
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
    expect(gateWorkbench(state).enabledPacks.inspector).toBe(false);
    state.runtimeCapabilities.modules.push(...inspectorPack.backendModules, ...codingPack.backendModules);
    const ready = gateWorkbench(state);
    expect(ready.enabledPacks).toEqual({ coding: false, inspector: true });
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

  it('does not substitute another session’s traces or manifests for absent data', () => {
    const state = workbench(inspectorPack.backendModules);
    state.activeSession.traceRuns = [{ sessionId: 'other' }];
    state.activeSession.contextManifests = [{ sessionId: 'other' }];
    expect(render(state, <TracePanel />)).toContain('暂无运行记录');
    expect(render(state, <ContextPanel />)).toContain('暂无上下文快照');
    expect(render(state, <InboxPanel />)).toContain('暂无收件箱数据');
  });
});

describe('Inspector snapshot values', () => {
  it.each([true, false])('renders Layer 1 byte stability independently of the summary (%s)', (stable) => {
    const state = workbench(inspectorPack.backendModules);
    state.activeSession.contextManifests = [{
      sessionId: 'current',
      callId: 'call',
      totalPromptTokens: 0,
      contextWindowLimit: 100,
      localPrefixStability: { matchedBytes: 0, isStable: !stable },
      providerReportedCache: { status: 'unreported' },
      layer1StaticPrefix: { tokenCount: 0, isByteStable: stable, segments: [] },
      layer2CompactionSummary: { tokenCount: 0, markdownSummary: '' },
      layer3ActiveHistory: { tokenCount: 0, items: [] },
      layer4DynamicTail: { tokenCount: 0, entries: [] },
    }];
    const html = render(state, <ContextPanel />);
    const label = html.split('Layer 1 · 静态前缀</span>')[1].split('</button>')[0];
    expect(label).toContain(stable ? 'SHA-256 一致' : 'SHA-256 已变化');
    expect(label).toContain(stable ? '--status-success-text' : '--status-warning-text');
  });

  function bucketText(tokens) {
    const state = workbench(inspectorPack.backendModules);
    state.activeSession.traceRuns = [{
      sessionId: 'current',
      runId: 'run',
      totalDurationMs: 0,
      totalCostUsd: null,
      cacheHitRatePct: null,
      spans: [],
      tokens,
    }];
    const html = render(state, <TracePanel />);
    return html.split('5-Bucket Token 构成')[1].replace(/<[^>]+>/g, ' ').replace(/ +/g, ' ');
  }

  const zero = { uncachedInput: 0, cacheRead: 0, cacheWrite: 0, output: 0, reasoning: 0 };

  it('keeps all five reported zero counts without inventing percentages', () => {
    const text = bucketText(zero);
    expect(text).toContain('0 Tokens');
    expect(text.match(/ 0 —/g)).toHaveLength(5);
    expect(text).not.toContain('未上报');
  });

  it('distinguishes missing usage from a measured zero share', () => {
    expect(bucketText(null)).toContain('Cache 读取 未上报');
    expect(bucketText({ ...zero, output: 2 })).toContain('Cache 读取 0 0.0%');
  });
});
