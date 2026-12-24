import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
  type ReactNode,
} from 'react';
import {
  WorkbenchStateContext,
  type FilesInspectRequest,
  type PackId,
  type SidebarViewPref,
  type ThemeMode,
  type WorkbenchStateContextValue,
  type WorkspaceBindingDialogTarget,
} from './types/eri';
import { AppShell } from './shell/AppShell';
import { automationPack } from './shell/SettingsModal';
import { codingPack } from './modules/coding';
import { DEFAULT_SIDEBAR_PREFS } from './shell/workbench/defaults';
import { WorkbenchController } from './shell/workbench/controller';

export function WorkbenchProvider({ children }: { children: ReactNode }) {
  const [theme, setThemeState] = useState<ThemeMode>('light');
  const packs = useMemo(() => [codingPack, automationPack], []);

  const [enabledPacks, setEnabledPacks] = useState<Record<PackId, boolean>>({
    coding: true,
    inspector: false,
    automation: true,
  });

  const [sidebarPrefs, setSidebarPrefs] =
    useState<SidebarViewPref[]>(DEFAULT_SIDEBAR_PREFS);
  const [rightSidebarCollapsed, setRightSidebarCollapsed] = useState<boolean>(true);
  const [activeSidebarTabId, setActiveSidebarTabId] = useState<string | null>('files');

  const [focusedDiffActionId, setFocusedDiffActionId] = useState<string | null>(null);
  const [focusedFilePath, setFocusedFilePath] = useState<string | null>(null);
  const [filesInspectRequest, setFilesInspectRequest] = useState<FilesInspectRequest | null>(null);
  const filesInspectNonceRef = useRef(0);
  const [activeStageMode, setActiveStageMode] = useState<'dialogue' | string>('dialogue');

  const [settingsOpen, setSettingsOpen] = useState<boolean>(false);
  const [settingsInitialTab, setSettingsInitialTab] = useState<string>('models');
  const [workspaceDialogTarget, setWorkspaceDialogTarget] =
    useState<WorkspaceBindingDialogTarget | null>(null);
  const workspaceDialogNonceRef = useRef(0);
  const [toastMessage, setToastMessage] = useState<string | null>(null);
  const toastTimerRef = useRef<number | null>(null);

  const notify = useCallback((message: string) => {
    setToastMessage(message);
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
    }
    toastTimerRef.current = window.setTimeout(() => {
      setToastMessage(null);
    }, 3200);
  }, []);

  const notifyRef = useRef(notify);
  useEffect(() => {
    notifyRef.current = notify;
  }, [notify]);

  useEffect(() => {
    return () => {
      if (toastTimerRef.current !== null) {
        window.clearTimeout(toastTimerRef.current);
      }
    };
  }, []);

  const controllerRef = useRef<WorkbenchController | null>(null);
  if (controllerRef.current === null) {
    controllerRef.current = new WorkbenchController({
      onNotify: (msg) => notifyRef.current(msg),
    });
  }
  const controller = controllerRef.current;

  const live = useSyncExternalStore(
    controller.subscribe,
    controller.getSnapshot,
    controller.getSnapshot
  );

  useEffect(() => {
    return controller.start();
  }, [controller]);

  /* 与并行 #115 设置页零耦合即时联动：监听全局模型变更事件 + 设置弹窗关闭时刷新模型清单 */
  useEffect(() => {
    const handleModelsChanged = () => {
      void controller.refreshModels();
    };
    window.addEventListener('eri:models-changed', handleModelsChanged);
    return () => {
      window.removeEventListener('eri:models-changed', handleModelsChanged);
    };
  }, [controller]);

  const prevSettingsOpenRef = useRef(settingsOpen);
  useEffect(() => {
    const wasOpen = prevSettingsOpenRef.current;
    prevSettingsOpenRef.current = settingsOpen;
    if (wasOpen && !settingsOpen) {
      void controller.refreshModels();
    }
  }, [settingsOpen, controller]);

  useEffect(() => {
    document.documentElement.setAttribute('data-theme', theme);
  }, [theme]);

  const setTheme = useCallback((next: ThemeMode) => {
    setThemeState(next);
  }, []);

  const toggleTheme = useCallback(() => {
    setThemeState((prev) => (prev === 'dark' ? 'light' : 'dark'));
  }, []);

  const prevActiveSessionIdRef = useRef(live.activeSessionId);
  useEffect(() => {
    if (prevActiveSessionIdRef.current === live.activeSessionId) return;
    prevActiveSessionIdRef.current = live.activeSessionId;
    setFocusedDiffActionId(null);
    setFocusedFilePath(null);
    setFilesInspectRequest(null);
    setWorkspaceDialogTarget(null);
  }, [live.activeSessionId]);

  const handleSetRightSidebarCollapsed = useCallback((collapsed: boolean) => {
    setRightSidebarCollapsed(collapsed);
    if (collapsed) {
      setFocusedDiffActionId(null);
      setFocusedFilePath(null);
      setFilesInspectRequest(null);
    }
  }, []);

  const openWorkspaceBinding = useCallback(
    (target?: WorkspaceBindingDialogTarget) => {
      const hasExplicitTarget = Boolean(
        target && (target.projectId !== undefined || target.sessionId !== undefined)
      );
      const resolvedProjectId =
        target?.projectId ||
        (hasExplicitTarget
          ? undefined
          : (live.activeSessionId ? live.activeSession.projectId : live.draftProjectId) ||
            undefined);

      let resolvedSessionId = target?.sessionId;
      if (!hasExplicitTarget) {
        resolvedSessionId = live.activeSessionId || undefined;
      } else if (
        resolvedSessionId === undefined &&
        target?.scope !== 'project' &&
        live.activeSessionId &&
        (!resolvedProjectId || live.activeSession.projectId === resolvedProjectId)
      ) {
        resolvedSessionId = live.activeSessionId;
      }

      if (resolvedSessionId && resolvedProjectId) {
        const matchedSession =
          live.sessions.find((s) => s.id === resolvedSessionId) ??
          (live.activeSession.id === resolvedSessionId ? live.activeSession : undefined);
        if (matchedSession && matchedSession.projectId !== resolvedProjectId) {
          resolvedSessionId = undefined;
        }
      }

      const scope: 'project' | 'session' =
        target?.scope ?? (resolvedSessionId ? 'session' : 'project');
      const openNonce = ++workspaceDialogNonceRef.current;
      setWorkspaceDialogTarget({
        scope,
        projectId: resolvedProjectId,
        sessionId: resolvedSessionId,
        openNonce,
      });
    },
    [
      live.activeSessionId,
      live.activeSession,
      live.draftProjectId,
      live.sessions,
    ]
  );

  const closeWorkspaceBinding = useCallback(() => {
    setWorkspaceDialogTarget(null);
  }, []);

  const resumeActiveRun = useCallback(() => {
    // 真实内核运行控制为 Abort 收敛模型，不再提供本地假暂停/继续。
  }, []);

  const resolveUnknownAction = useCallback(
    (
      _sessionId: string,
      _actionId: string,
      _resolution: 'verified_accepted' | 'discard_blocked'
    ) => {
      notify('UNKNOWN 人工核对写接口将在 Slice 2 上线，当前保持只读展示，不修改本地假状态');
    },
    [notify]
  );

  const togglePack = useCallback((packId: PackId, explicit?: boolean) => {
    setEnabledPacks((prev) => {
      const nextVal = explicit !== undefined ? explicit : !prev[packId];
      return { ...prev, [packId]: nextVal };
    });
  }, []);

  const applyPackPreset = useCallback(
    (preset: 'minimal_core' | 'developer_workbench') => {
      if (preset === 'minimal_core') {
        setEnabledPacks({
          coding: false,
          inspector: false,
          automation: false,
        });
        setActiveStageMode('dialogue');
        notify('已切换至极简纯对话模式（所有 Packs 已关闭）');
        return;
      }
      setEnabledPacks({
        coding: true,
        inspector: false,
        automation: true,
      });
      setRightSidebarCollapsed(false);
      setActiveStageMode('dialogue');
      notify('已切换至研发工作台模式');
    },
    [notify]
  );

  const setSidebarViewVisible = useCallback((viewId: string, visible: boolean) => {
    setSidebarPrefs((prev) =>
      prev.map((p) => (p.viewId === viewId ? { ...p, visible } : p))
    );
    if (visible) {
      setRightSidebarCollapsed(false);
    }
  }, []);

  const moveSidebarView = useCallback((viewId: string, direction: 'left' | 'right') => {
    setSidebarPrefs((prev) => {
      const sorted = [...prev].sort((a, b) => a.order - b.order);
      const idx = sorted.findIndex((p) => p.viewId === viewId);
      if (idx === -1) return prev;
      const swapIdx = direction === 'left' ? idx - 1 : idx + 1;
      if (swapIdx < 0 || swapIdx >= sorted.length) return prev;
      const temp = sorted[idx];
      sorted[idx] = sorted[swapIdx];
      sorted[swapIdx] = temp;
      return sorted.map((item, index) => ({ ...item, order: index }));
    });
  }, []);

  const inspectActionInFiles = useCallback(
    (actionId: string, filePath?: string) => {
      const nonce = ++filesInspectNonceRef.current;
      setEnabledPacks((prev) => (prev.coding ? prev : { ...prev, coding: true }));
      setSidebarPrefs((prev) =>
        prev.map((p) => (p.viewId === 'files' ? { ...p, visible: true } : p))
      );
      setRightSidebarCollapsed(false);
      setActiveStageMode('dialogue');
      setActiveSidebarTabId('files');
      setFocusedDiffActionId(actionId);
      setFocusedFilePath(filePath ?? null);
      setFilesInspectRequest({ actionId, filePath, nonce });
      notify(`已在 Files 面板打开 ${actionId} 的 Action Diff`);
    },
    [notify]
  );

  const consumeFilesInspectRequest = useCallback((nonce: number) => {
    setFilesInspectRequest((prev) => (prev && prev.nonce === nonce ? null : prev));
  }, []);

  const openSettings = useCallback((tabId = 'models') => {
    setSettingsInitialTab(tabId);
    setSettingsOpen(true);
  }, []);

  const closeSettings = useCallback(() => {
    setSettingsOpen(false);
  }, []);

  const contextValue: WorkbenchStateContextValue = useMemo(
    () => ({
      theme,
      setTheme,
      toggleTheme,
      models: live.models,
      groupedModels: live.groupedModels,
      projects: live.projects,
      sessions: live.sessions,
      activeSessionId: live.activeSessionId,
      activeSession: live.activeSession,
      draftProjectId: live.draftProjectId,
      draftWorkspaceTarget: live.draftWorkspaceTarget,
      selectSession: controller.selectSession,
      startDraftSession: controller.startDraftSession,
      setDraftWorkspaceTarget: controller.setDraftWorkspaceTarget,
      createProject: controller.createProject,
      createProjectWithWorkspace: controller.createProjectWithWorkspace,
      renameProject: controller.renameProject,
      deleteProject: controller.deleteProject,
      createSession: controller.createSession,
      renameSession: controller.renameSession,
      archiveSession: controller.archiveSession,
      deleteSession: controller.deleteSession,
      refreshModels: controller.refreshModels,
      projectWorkspaces: live.projectWorkspaces,
      sessionWorkspaces: live.sessionWorkspaces,
      sessionGitStatuses: live.sessionGitStatuses,
      workspaceRevision: live.workspaceRevision,
      bindProjectWorkspace: controller.bindProjectWorkspace,
      unbindProjectWorkspace: controller.unbindProjectWorkspace,
      bindSessionWorkspace: controller.bindSessionWorkspace,
      unbindSessionWorkspace: controller.unbindSessionWorkspace,
      refreshSessionWorkspace: controller.refreshSessionWorkspace,
      refreshActiveWorkspace: controller.refreshActiveWorkspace,
      isManagedWorktreeSession: controller.isManagedWorktreeSession,
      refreshSessionWorktreeStatus: controller.refreshSessionWorktreeStatus,
      createSessionWorktree: controller.createSessionWorktree,
      removeSessionWorktree: controller.removeSessionWorktree,
      workspaceDialogTarget,
      openWorkspaceBinding,
      closeWorkspaceBinding,
      setSessionModel: controller.setSessionModel,
      setSessionThinkingLevel: controller.setSessionThinkingLevel,
      setSessionModelAndThinking: controller.setSessionModelAndThinking,
      inboxPausedBySession: live.inboxPausedBySession,
      toggleSessionPause: controller.toggleSessionPause,
      messagesBySession: live.messagesBySession,
      activeMessages: live.activeMessages,
      initialLoading: live.initialLoading,
      sessionLoading: live.sessionLoading,
      resyncing: live.resyncing,
      isRunActive: live.isRunActive,
      isRunPaused: live.isRunPaused,
      runStateBySession: live.runStateBySession,
      queuedSteers: live.queuedSteers,
      cancelQueuedSteer: controller.cancelQueuedSteer,
      flushQueuedSteerNow: controller.expediteQueuedSteer,
      abortActiveRun: controller.abortActiveRun,
      resumeActiveRun,
      sendUserMessage: controller.sendUserMessage,
      resolveUnknownAction,
      forkSessionFromStep: controller.forkSessionFromStep,
      forkSessionAtMessage: controller.forkSessionAtMessage,
      packs,
      enabledPacks,
      togglePack,
      applyPackPreset,
      sidebarPrefs,
      setSidebarViewVisible,
      moveSidebarView,
      rightSidebarCollapsed,
      setRightSidebarCollapsed: handleSetRightSidebarCollapsed,
      activeSidebarTabId,
      setActiveSidebarTabId,
      focusedDiffActionId,
      focusedFilePath,
      filesInspectRequest,
      consumeFilesInspectRequest,
      setFocusedDiffActionId,
      inspectActionInFiles,
      activeStageMode,
      setActiveStageMode,
      settingsOpen,
      settingsInitialTab,
      openSettings,
      closeSettings,
      runtimeCapabilities: live.runtimeCapabilities,
      runtimeConnected: live.runtimeConnected,
      toastMessage,
      notify,
    }),
    [
      theme,
      setTheme,
      toggleTheme,
      live,
      controller,
      workspaceDialogTarget,
      openWorkspaceBinding,
      closeWorkspaceBinding,
      resumeActiveRun,
      resolveUnknownAction,
      packs,
      enabledPacks,
      togglePack,
      applyPackPreset,
      sidebarPrefs,
      setSidebarViewVisible,
      moveSidebarView,
      rightSidebarCollapsed,
      handleSetRightSidebarCollapsed,
      activeSidebarTabId,
      focusedDiffActionId,
      focusedFilePath,
      filesInspectRequest,
      consumeFilesInspectRequest,
      inspectActionInFiles,
      activeStageMode,
      settingsOpen,
      settingsInitialTab,
      openSettings,
      closeSettings,
      toastMessage,
      notify,
    ]
  );

  return (
    <WorkbenchStateContext.Provider value={contextValue}>
      {children}
    </WorkbenchStateContext.Provider>
  );
}

export default function App() {
  return (
    <WorkbenchProvider>
      <AppShell />
    </WorkbenchProvider>
  );
}
