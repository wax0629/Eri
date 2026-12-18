import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import React from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it, vi } from 'vitest';
import { AppShell } from '../../shell/AppShell';
import { DEFAULT_SIDEBAR_PREFS, EMPTY_DRAFT_SESSION, EMPTY_GROUPED_MODELS } from '../../shell/workbench/defaults';
import { WorkbenchStateContext, type WorkbenchStateContextValue } from '../../types/eri';
import { codingPack } from './index';

const filesPanelSpy = vi.fn();
const gitChangesSpy = vi.fn();

vi.mock('./FilesPanel', () => {
  filesPanelSpy();
  return { FilesPanel: () => null };
});

vi.mock('./GitChangesView', () => {
  gitChangesSpy();
  return { GitChangesView: () => null };
});

vi.mock('../../shell/LeftNav', () => ({ LeftNav: () => null }));
vi.mock('../../shell/SettingsModal', async (importOriginal) => {
  const actual = await importOriginal<Record<string, unknown>>();
  return { ...actual, SettingsModal: () => null };
});
vi.mock('../../shell/dialogue/DialogueView', () => ({
  DialogueView: () => React.createElement('div', { 'data-testid': 'pure-dialogue' }, 'dialogue'),
}));

function makePureDialogueContext(): WorkbenchStateContextValue {
  const session = {
    ...EMPTY_DRAFT_SESSION,
    id: 'ses_pure',
    title: '纯对话会话',
  };
  return {
    theme: 'light',
    setTheme: vi.fn(),
    toggleTheme: vi.fn(),
    models: [],
    groupedModels: EMPTY_GROUPED_MODELS,
    projects: [],
    sessions: [session],
    activeSessionId: session.id,
    activeSession: session,
    draftProjectId: '',
    selectSession: vi.fn(),
    startDraftSession: vi.fn(),
    createProject: vi.fn(),
    renameSession: vi.fn(),
    archiveSession: vi.fn(),
    deleteSession: vi.fn(),
    setSessionModel: vi.fn(),
    projectWorkspaces: {},
    sessionWorkspaces: {},
    workspaceRevision: 0,
    bindProjectWorkspace: vi.fn(),
    unbindProjectWorkspace: vi.fn(),
    bindSessionWorkspace: vi.fn(),
    unbindSessionWorkspace: vi.fn(),
    refreshActiveWorkspace: vi.fn(async () => null),
    openWorkspaceBinding: vi.fn(),
    closeWorkspaceBinding: vi.fn(),
    inboxPausedBySession: {},
    toggleSessionPause: vi.fn(),
    messagesBySession: {},
    activeMessages: [],
    isRunActive: false,
    isRunPaused: false,
    runStateBySession: {},
    queuedSteers: [],
    cancelQueuedSteer: vi.fn(),
    flushQueuedSteerNow: vi.fn(),
    abortActiveRun: vi.fn(),
    resumeActiveRun: vi.fn(),
    sendUserMessage: vi.fn(),
    resolveUnknownAction: vi.fn(),
    forkSessionFromStep: vi.fn(),
    packs: [codingPack],
    enabledPacks: { coding: true, inspector: false, automation: false },
    togglePack: vi.fn(),
    applyPackPreset: vi.fn(),
    sidebarPrefs: DEFAULT_SIDEBAR_PREFS,
    setSidebarViewVisible: vi.fn(),
    moveSidebarView: vi.fn(),
    rightSidebarCollapsed: true,
    setRightSidebarCollapsed: vi.fn(),
    activeSidebarTabId: 'files',
    setActiveSidebarTabId: vi.fn(),
    focusedDiffActionId: null,
    focusedFilePath: null,
    filesInspectRequest: null,
    consumeFilesInspectRequest: vi.fn(),
    setFocusedDiffActionId: vi.fn(),
    inspectActionInFiles: vi.fn(),
    activeStageMode: 'dialogue',
    setActiveStageMode: vi.fn(),
    settingsOpen: false,
    settingsInitialTab: 'models',
    openSettings: vi.fn(),
    closeSettings: vi.fn(),
    runtimeCapabilities: {
      version: '0.1.0',
      webui_embedded: false,
      modules: ['core', 'pkg/modules/workspace'],
      packs: [],
    },
    runtimeConnected: true,
    toastMessage: null,
    notify: vi.fn(),
  };
}

describe('#7 U5 lazy loading boundary for coding pack & GitChangesView', () => {
  it('never touches FilesPanel or GitChangesView lazy entries in pure dialogue mode', () => {
    const html = renderToStaticMarkup(
      React.createElement(
        WorkbenchStateContext.Provider,
        { value: makePureDialogueContext() },
        React.createElement(AppShell),
      ),
    );
    expect(html).toContain('pure-dialogue');
    expect(filesPanelSpy).not.toHaveBeenCalled();
    expect(gitChangesSpy).not.toHaveBeenCalled();
  });

  it('keeps @pierre/* and GitChangesView behind dynamic import() boundaries', () => {
    const here = dirname(fileURLToPath(import.meta.url));
    const codingIndexSrc = readFileSync(resolve(here, 'index.tsx'), 'utf8');
    const filesPanelSrc = readFileSync(resolve(here, 'FilesPanel.tsx'), 'utf8');

    expect(codingIndexSrc).not.toMatch(/from\s+['"]@pierre\//);
    expect(codingIndexSrc).not.toMatch(/from\s+['"]shiki/);
    expect(codingIndexSrc).toContain("import('./FilesPanel')");
    expect(codingIndexSrc).toContain("import('./InlineActionDiffCard')");

    expect(filesPanelSrc).not.toMatch(/^\s*import\s+.*from\s+['"]\.\/GitChangesView['"]/m);
    expect(filesPanelSrc).toContain("import('./GitChangesView')");
  });
});
