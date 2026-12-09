import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  WorkbenchStateContext,
  type Message,
  type PackId,
  type Session,
  type SidebarViewPref,
  type ThemeMode,
  type WorkbenchStateContextValue,
  type WorkspaceBindingMode,
} from './types/eri';
import {
  DEFAULT_SIDEBAR_PREFS,
  MOCK_MESSAGES_BY_SESSION,
  MOCK_MODELS,
  MOCK_PROJECTS,
  MOCK_SESSIONS,
} from './mock/data';
import { AppShell } from './shell/AppShell';
import { automationPack } from './shell/SettingsModal';
import { codingPack } from './modules/coding';
import { inspectorPack } from './modules/inspector';
import { fetchCapabilities, type RuntimeCapabilities } from './api/client';

export default function App() {
  const [theme, setThemeState] = useState<ThemeMode>('light');
  const [sessions, setSessions] = useState<Session[]>(MOCK_SESSIONS);
  const [activeSessionId, setActiveSessionId] = useState<string>(MOCK_SESSIONS[0].id);
  const [messagesBySession, setMessagesBySession] =
    useState<Record<string, Message[]>>(MOCK_MESSAGES_BY_SESSION);
  const [runtimeCapabilities, setRuntimeCapabilities] =
    useState<RuntimeCapabilities | null>(null);
  const [runtimeConnected, setRuntimeConnected] = useState<boolean>(false);

  const packs = useMemo(
    () => [codingPack, inspectorPack, automationPack],
    []
  );

  const [enabledPacks, setEnabledPacks] = useState<Record<PackId, boolean>>({
    coding: true,
    inspector: true,
    automation: true,
  });

  const [sidebarPrefs, setSidebarPrefs] = useState<SidebarViewPref[]>(DEFAULT_SIDEBAR_PREFS);
  const [rightSidebarCollapsed, setRightSidebarCollapsed] = useState<boolean>(false);
  const [activeSidebarTabId, setActiveSidebarTabId] = useState<string | null>('files');

  const [focusedDiffActionId, setFocusedDiffActionId] = useState<string | null>(null);
  const [focusedFilePath, setFocusedFilePath] = useState<string | null>(
    'pkg/core/loop/runner.go'
  );

  const [activeStageMode, setActiveStageMode] = useState<'dialogue' | string>('dialogue');

  const [settingsOpen, setSettingsOpen] = useState<boolean>(false);
  const [settingsInitialTab, setSettingsInitialTab] = useState<string>('models');
  const [toastMessage, setToastMessage] = useState<string | null>(null);
  const toastTimerRef = useRef<number | null>(null);

  useEffect(() => {
    document.documentElement.setAttribute('data-theme', theme);
  }, [theme]);

  useEffect(() => {
    const controller = new AbortController();
    fetchCapabilities(controller.signal)
      .then((caps) => {
        setRuntimeCapabilities(caps);
        setRuntimeConnected(true);
      })
      .catch(() => {
        if (!controller.signal.aborted) {
          setRuntimeConnected(false);
        }
      });
    return () => controller.abort();
  }, []);

  const notify = useCallback((message: string) => {
    setToastMessage(message);
    if (toastTimerRef.current !== null) {
      window.clearTimeout(toastTimerRef.current);
    }
    toastTimerRef.current = window.setTimeout(() => {
      setToastMessage(null);
    }, 3000);
  }, []);

  const setTheme = useCallback((next: ThemeMode) => {
    setThemeState(next);
  }, []);

  const toggleTheme = useCallback(() => {
    setThemeState((prev) => (prev === 'dark' ? 'light' : 'dark'));
  }, []);

  const activeSession = useMemo(
    () => sessions.find((s) => s.id === activeSessionId) ?? sessions[0],
    [sessions, activeSessionId]
  );

  const activeMessages = useMemo(
    () => messagesBySession[activeSession.id] ?? [],
    [messagesBySession, activeSession.id]
  );

  const isRunActive = activeSession.status === 'running';

  const abortActiveRun = useCallback(() => {
    setSessions((prev) =>
      prev.map((s) => (s.id === activeSession.id ? { ...s, status: 'idle' } : s))
    );
    notify('已在当前步骤边界安全停止运行');
  }, [activeSession.id, notify]);

  const selectSession = useCallback((sessionId: string) => {
    setActiveSessionId(sessionId);
  }, []);

  const setSessionBindingMode = useCallback(
    (sessionId: string, mode: WorkspaceBindingMode) => {
      setSessions((prev) =>
        prev.map((s) => {
          if (s.id !== sessionId) return s;
          if (mode === 'bound_repo') {
            return {
              ...s,
              bindingMode: mode,
              localDir: '/Users/dev/src/eri',
              worktreePath: '/Users/dev/src/eri/.worktrees/fix-len',
              workspaceTrusted: true,
            };
          }
          if (mode === 'worktree_missing') {
            return {
              ...s,
              bindingMode: mode,
              localDir: '/Users/dev/src/eri',
              worktreePath: '/worktrees/fix-len',
              workspaceTrusted: true,
            };
          }
          return {
            ...s,
            bindingMode: 'unbound_chat',
            localDir: null,
            worktreePath: null,
            workspaceTrusted: false,
          };
        })
      );
      const label =
        mode === 'bound_repo'
          ? '已绑定独立 Worktree (.worktrees/fix-len)'
          : mode === 'worktree_missing'
          ? '已模拟 Worktree 缺失（拒绝静默回退至仓库根目录）'
          : '已切换为纯对话模式（未关联本地目录）';
      notify(label);
    },
    [notify]
  );

  const setSessionModel = useCallback(
    (sessionId: string, modelId: string) => {
      const model = MOCK_MODELS.find((m) => m.id === modelId);
      setSessions((prev) =>
        prev.map((s) => (s.id === sessionId ? { ...s, modelId } : s))
      );
      if (model) {
        notify(`已切换至 ${model.label}，已通过 TransformMessages 完成无损消息规整`);
      }
    },
    [notify]
  );

  const toggleSessionPause = useCallback(
    (sessionId: string) => {
      setSessions((prev) =>
        prev.map((s) => {
          if (s.id !== sessionId) return s;
          const nextStatus = s.status === 'paused' ? 'idle' : 'paused';
          notify(
            nextStatus === 'paused'
              ? '会话已暂停，后续 Cron 与通道消息将暂存于 WAL Inbox'
              : '会话已恢复，Inbox 待处理事件已解锁'
          );
          return { ...s, status: nextStatus };
        })
      );
    },
    [notify]
  );

  const sendUserMessage = useCallback(
    (content: string, mode: 'send' | 'steer' = 'send') => {
      const trimmed = content.trim();
      if (!trimmed) return;

      const currentMsgs = messagesBySession[activeSession.id] ?? [];
      const nextStep =
        currentMsgs.length > 0 ? currentMsgs[currentMsgs.length - 1].stepNumber + 1 : 1;
      const model =
        MOCK_MODELS.find((m) => m.id === activeSession.modelId) ?? MOCK_MODELS[0];

      if (mode === 'steer') {
        const steerMsg: Message = {
          id: `msg_steer_${Date.now()}`,
          sessionId: activeSession.id,
          role: 'user',
          stepNumber: nextStep,
          timestamp: '刚刚',
          content: `[Steer 插话] ${trimmed}`,
        };
        setMessagesBySession((prev) => ({
          ...prev,
          [activeSession.id]: [...(prev[activeSession.id] ?? []), steerMsg],
        }));
        notify('已将 Steer 引导注入 Layer 4 动态尾部，未破坏 Layer 1 KV Cache');
        return;
      }

      const userMsg: Message = {
        id: `msg_u_${Date.now()}`,
        sessionId: activeSession.id,
        role: 'user',
        stepNumber: nextStep,
        timestamp: '刚刚',
        content: trimmed,
      };
      const assistantMsg: Message = {
        id: `msg_a_${Date.now() + 1}`,
        sessionId: activeSession.id,
        role: 'assistant',
        stepNumber: nextStep + 1,
        timestamp: '刚刚',
        modelLabel: model.label,
        provider: model.provider,
        thinking: {
          durationSec: 1.1,
          content: `通过 ${model.wireProtocol} 协议处理请求，Layer 1 静态前缀保持 SHA-256 一致。`,
        },
        content: `已由 **${model.label}** 处理。Layer 1 静态前缀保持字节级一致，历史 KV Cache 可直接命中。`,
        metrics: {
          latencyMs: 640,
          ttftMs: 195,
          tokensIn: 23240,
          tokensOut: 94,
          costUsd: 0.0084,
        },
      };

      setMessagesBySession((prev) => ({
        ...prev,
        [activeSession.id]: [...(prev[activeSession.id] ?? []), userMsg, assistantMsg],
      }));
    },
    [activeSession.id, activeSession.modelId, messagesBySession, notify]
  );

  const resolveUnknownAction = useCallback(
    (
      sessionId: string,
      actionId: string,
      resolution: 'verified_accepted' | 'discard_blocked'
    ) => {
      const nextState = resolution === 'verified_accepted' ? 'ACCEPTED' : 'BLOCKED';
      setMessagesBySession((prev) => {
        const list = prev[sessionId] ?? [];
        return {
          ...prev,
          [sessionId]: list.map((msg) => ({
            ...msg,
            actions: msg.actions?.map((act) => {
              if (act.id !== actionId) return act;
              return {
                ...act,
                state: nextState,
                outputPreview:
                  resolution === 'verified_accepted'
                    ? '已核对本地磁盘与 WAL 状态正常，标记为 ACCEPTED。'
                    : '已放弃该 UNKNOWN 步骤并标记为 BLOCKED（未重新执行）。',
                policyReason:
                  resolution === 'discard_blocked'
                    ? '已在崩溃恢复核对时手动跳过，未重复执行 side_effect。'
                    : act.policyReason,
              };
            }),
          })),
        };
      });

      setSessions((prev) =>
        prev.map((s) =>
          s.id === sessionId && s.status === 'attention_unknown'
            ? { ...s, status: 'idle' }
            : s
        )
      );

      notify(
        resolution === 'verified_accepted'
          ? '已核对本地状态正常，SQLite WAL 已更新为 ACCEPTED'
          : '已放弃并跳过该步骤（未重复执行）'
      );
    },
    [notify]
  );

  const forkSessionFromStep = useCallback(
    (stepNumber: number): Session => {
      const sourceMessages = (messagesBySession[activeSession.id] ?? []).filter(
        (m) => m.stepNumber <= stepNumber
      );
      const forkId = `sess-fork-${Date.now().toString().slice(-4)}`;
      const forked: Session = {
        ...activeSession,
        id: forkId,
        title: `${activeSession.title} (Fork #${stepNumber})`,
        updatedAt: '刚刚',
        status: 'idle',
        parentSessionId: activeSession.id,
        forkedFromStep: stepNumber,
      };
      setSessions((prev) => [forked, ...prev]);
      setMessagesBySession((prev) => ({
        ...prev,
        [forkId]: sourceMessages.map((m) => ({ ...m, sessionId: forkId })),
      }));
      setActiveSessionId(forkId);
      notify(`已从 Step #${stepNumber} Fork 出新会话`);
      return forked;
    },
    [activeSession, messagesBySession, notify]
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
        inspector: true,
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
      setEnabledPacks((prev) => (prev.coding ? prev : { ...prev, coding: true }));
      setSidebarPrefs((prev) =>
        prev.map((p) => (p.viewId === 'files' ? { ...p, visible: true } : p))
      );
      setRightSidebarCollapsed(false);
      setActiveStageMode('dialogue');
      setActiveSidebarTabId('files');
      setFocusedDiffActionId(actionId);
      if (filePath) {
        setFocusedFilePath(filePath);
      }
      notify(`已在 Files 面板打开 ${actionId} 的 Action Diff`);
    },
    [notify]
  );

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
      models: MOCK_MODELS,
      projects: MOCK_PROJECTS,
      sessions,
      activeSessionId: activeSession.id,
      activeSession,
      selectSession,
      setSessionBindingMode,
      setSessionModel,
      toggleSessionPause,
      messagesBySession,
      activeMessages,
      isRunActive,
      abortActiveRun,
      sendUserMessage,
      resolveUnknownAction,
      forkSessionFromStep,
      packs,
      enabledPacks,
      togglePack,
      applyPackPreset,
      sidebarPrefs,
      setSidebarViewVisible,
      moveSidebarView,
      rightSidebarCollapsed,
      setRightSidebarCollapsed,
      activeSidebarTabId,
      setActiveSidebarTabId,
      focusedDiffActionId,
      focusedFilePath,
      inspectActionInFiles,
      activeStageMode,
      setActiveStageMode,
      settingsOpen,
      settingsInitialTab,
      openSettings,
      closeSettings,
      runtimeCapabilities,
      runtimeConnected,
      toastMessage,
      notify,
    }),
    [
      theme,
      setTheme,
      toggleTheme,
      sessions,
      activeSession,
      selectSession,
      setSessionBindingMode,
      setSessionModel,
      toggleSessionPause,
      messagesBySession,
      activeMessages,
      isRunActive,
      abortActiveRun,
      sendUserMessage,
      resolveUnknownAction,
      forkSessionFromStep,
      packs,
      enabledPacks,
      togglePack,
      applyPackPreset,
      sidebarPrefs,
      setSidebarViewVisible,
      moveSidebarView,
      rightSidebarCollapsed,
      activeSidebarTabId,
      focusedDiffActionId,
      focusedFilePath,
      inspectActionInFiles,
      activeStageMode,
      settingsOpen,
      settingsInitialTab,
      openSettings,
      closeSettings,
      runtimeCapabilities,
      runtimeConnected,
      toastMessage,
      notify,
    ]
  );

  return (
    <WorkbenchStateContext.Provider value={contextValue}>
      <AppShell />
    </WorkbenchStateContext.Provider>
  );
}
