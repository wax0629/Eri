import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  WorkbenchStateContext,
  type Message,
  type PackId,
  type QueuedSteer,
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
  const messagesBySessionRef = useRef(messagesBySession);
  useEffect(() => {
    messagesBySessionRef.current = messagesBySession;
  }, [messagesBySession]);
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
  const [queuedSteersBySession, setQueuedSteersBySession] = useState<
    Record<string, QueuedSteer[]>
  >({});
  const queuedSteersRef = useRef<Record<string, QueuedSteer[]>>({});
  const [runStateBySession, setRunStateBySession] = useState<
    Record<string, 'idle' | 'running' | 'paused'>
  >(() => {
    const init: Record<string, 'idle' | 'running' | 'paused'> = {};
    for (const s of MOCK_SESSIONS) {
      if (s.status === 'running') {
        init[s.id] = 'running';
      }
    }
    return init;
  });
  const runStateRef = useRef(runStateBySession);
  const [inboxPausedBySession, setInboxPausedBySession] = useState<Record<string, boolean>>(() => {
    const init: Record<string, boolean> = {};
    for (const s of MOCK_SESSIONS) {
      if (s.status === 'paused') {
        init[s.id] = true;
      }
    }
    return init;
  });
  const inboxPausedRef = useRef(inboxPausedBySession);
  const activeRunTimersRef = useRef<Record<string, number>>({});
  const forkSeqRef = useRef<number>(0);

  useEffect(() => {
    queuedSteersRef.current = queuedSteersBySession;
  }, [queuedSteersBySession]);

  useEffect(() => {
    runStateRef.current = runStateBySession;
  }, [runStateBySession]);

  useEffect(() => {
    inboxPausedRef.current = inboxPausedBySession;
  }, [inboxPausedBySession]);

  useEffect(() => {
    const timers = activeRunTimersRef.current;
    return () => {
      for (const id of Object.values(timers)) {
        window.clearTimeout(id);
      }
    };
  }, []);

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

  const isRunActive = (runStateBySession[activeSession.id] ?? 'idle') === 'running';
  const isRunPaused = (runStateBySession[activeSession.id] ?? 'idle') === 'paused';

  const queuedSteers = useMemo(
    () => queuedSteersBySession[activeSession.id] ?? [],
    [queuedSteersBySession, activeSession.id]
  );

  const scheduleMockRunCompletion = useCallback(
    (sid: string, modelId: string, delayMs: number, resumed = false) => {
      const model = MOCK_MODELS.find((m) => m.id === modelId) ?? MOCK_MODELS[0];
      if (activeRunTimersRef.current[sid] !== undefined) {
        window.clearTimeout(activeRunTimersRef.current[sid]);
      }

      activeRunTimersRef.current[sid] = window.setTimeout(() => {
        delete activeRunTimersRef.current[sid];
        const pendingSteers = queuedSteersRef.current[sid] ?? [];
        const consumedIds = new Set(pendingSteers.map((st) => st.id));
        const hasUnresolvedUnknown = (messagesBySessionRef.current[sid] ?? []).some((m) =>
          m.actions?.some((act) => act.state === 'UNKNOWN')
        );

        setMessagesBySession((prev) => {
          const list = prev[sid] ?? [];
          let cursorStep = list.length > 0 ? list[list.length - 1].stepNumber + 1 : 1;

          const injectedSteerMsgs: Message[] = pendingSteers.map((st, idx) => ({
            id: `msg_steer_${Date.now()}_${idx}`,
            sessionId: sid,
            role: 'user',
            stepNumber: cursorStep++,
            timestamp: '刚刚',
            content: `[Steer 插话] ${st.content}`,
          }));

          const assistantMsg: Message = {
            id: `msg_a_${Date.now() + 1}`,
            sessionId: sid,
            role: 'assistant',
            stepNumber: cursorStep,
            timestamp: '刚刚',
            modelLabel: model.label,
            provider: model.provider,
            thinking: {
              durationSec: resumed ? 1.1 : 1.4,
              content:
                pendingSteers.length > 0
                  ? `通过 ${model.wireProtocol} 协议${resumed ? '从暂停检查点继续' : '处理请求'}，已在步骤边界安全并入 ${pendingSteers.length} 条 Steer 插话引导，Layer 1 静态前缀保持 SHA-256 一致。`
                  : `通过 ${model.wireProtocol} 协议${resumed ? '从暂停检查点恢复并完成处理' : '处理请求'}，Layer 1 静态前缀保持 SHA-256 一致。`,
            },
            content:
              pendingSteers.length > 0
                ? `已由 **${model.label}** ${resumed ? '继续处理完成' : '完成处理'}，并已按你的 Steer 引导调整输出方向（Layer 1 KV Cache 全程未失效）。`
                : `已由 **${model.label}** ${resumed ? '恢复并处理完成' : '处理'}。Layer 1 静态前缀保持字节级一致，历史 KV Cache 可直接命中。`,
            metrics: {
              latencyMs: 640,
              ttftMs: 195,
              tokensIn: 23240,
              tokensOut: 94,
              costUsd: 0.0084,
            },
          };

          return {
            ...prev,
            [sid]: [...list, ...injectedSteerMsgs, assistantMsg],
          };
        });

        if (consumedIds.size > 0) {
          setQueuedSteersBySession((prev) => ({
            ...prev,
            [sid]: (prev[sid] ?? []).filter((st) => !consumedIds.has(st.id)),
          }));
        }

        setRunStateBySession((prev) => ({ ...prev, [sid]: 'idle' }));
        setSessions((prev) =>
          prev.map((s) => {
            if (s.id !== sid) return s;
            const nextStatus: Session['status'] = hasUnresolvedUnknown
              ? 'attention_unknown'
              : inboxPausedRef.current[sid]
                ? 'paused'
                : 'idle';
            return { ...s, status: nextStatus };
          })
        );
      }, delayMs);
    },
    []
  );

  const cancelQueuedSteer = useCallback(
    (steerId: string) => {
      setQueuedSteersBySession((prev) => ({
        ...prev,
        [activeSession.id]: (prev[activeSession.id] ?? []).filter((s) => s.id !== steerId),
      }));
    },
    [activeSession.id]
  );

  const flushQueuedSteerNow = useCallback(
    (steerId: string) => {
      const sid = activeSession.id;
      const target = (queuedSteersRef.current[sid] ?? []).find((s) => s.id === steerId);
      if (!target) return;

      setQueuedSteersBySession((prev) => ({
        ...prev,
        [sid]: (prev[sid] ?? []).filter((s) => s.id !== steerId),
      }));

      setMessagesBySession((prev) => {
        const list = prev[sid] ?? [];
        const nextStep = list.length > 0 ? list[list.length - 1].stepNumber + 1 : 1;
        const steerMsg: Message = {
          id: `msg_steer_${Date.now()}`,
          sessionId: sid,
          role: 'user',
          stepNumber: nextStep,
          timestamp: '刚刚',
          content: `[Steer 插话] ${target.content}`,
        };
        return {
          ...prev,
          [sid]: [...list, steerMsg],
        };
      });

      setRunStateBySession((prev) => ({ ...prev, [sid]: 'running' }));
      scheduleMockRunCompletion(sid, activeSession.modelId, 1100, false);
    },
    [activeSession.id, activeSession.modelId, scheduleMockRunCompletion]
  );

  const abortActiveRun = useCallback(() => {
    const sid = activeSession.id;
    if (activeRunTimersRef.current[sid] !== undefined) {
      window.clearTimeout(activeRunTimersRef.current[sid]);
      delete activeRunTimersRef.current[sid];
    }
    setRunStateBySession((prev) => ({ ...prev, [sid]: 'paused' }));
    notify('已暂停当前执行，点击右下角继续');
  }, [activeSession.id, notify]);

  const resumeActiveRun = useCallback(() => {
    const sid = activeSession.id;
    if (runStateRef.current[sid] !== 'paused') return;
    setRunStateBySession((prev) => ({ ...prev, [sid]: 'running' }));
    scheduleMockRunCompletion(sid, activeSession.modelId, 2400, true);
    notify('已继续执行');
  }, [activeSession.id, activeSession.modelId, scheduleMockRunCompletion, notify]);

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
      const nextPaused = !inboxPausedRef.current[sessionId];
      setInboxPausedBySession((prev) => ({ ...prev, [sessionId]: nextPaused }));
      setSessions((prev) =>
        prev.map((s) => {
          if (s.id !== sessionId) return s;
          if (s.status === 'attention_unknown') return s;
          return { ...s, status: nextPaused ? 'paused' : 'idle' };
        })
      );
      notify(
        nextPaused
          ? '会话已暂停，后续 Cron 与通道消息将暂存于 WAL Inbox'
          : '会话已恢复，Inbox 待处理事件已解锁'
      );
    },
    [notify]
  );

  const sendUserMessage = useCallback(
    (content: string, mode: 'send' | 'steer' = 'send') => {
      const trimmed = content.trim();
      if (!trimmed) return;

      const sid = activeSession.id;

      /* 若当前会话运行中（即使外部调用传 send 也强制走 Steer，绝不覆盖进行中的定时器） */
      if (mode === 'steer' || runStateRef.current[sid] === 'running') {
        const steerItem: QueuedSteer = {
          id: `steer_${Date.now()}_${++forkSeqRef.current}`,
          sessionId: sid,
          content: trimmed,
          createdAt: '待注入',
        };
        setQueuedSteersBySession((prev) => ({
          ...prev,
          [sid]: [...(prev[sid] ?? []), steerItem],
        }));
        return;
      }

      const currentMsgs = messagesBySession[sid] ?? [];
      const nextStep =
        currentMsgs.length > 0 ? currentMsgs[currentMsgs.length - 1].stepNumber + 1 : 1;

      const userMsg: Message = {
        id: `msg_u_${Date.now()}`,
        sessionId: sid,
        role: 'user',
        stepNumber: nextStep,
        timestamp: '刚刚',
        content: trimmed,
      };

      setMessagesBySession((prev) => ({
        ...prev,
        [sid]: [...(prev[sid] ?? []), userMsg],
      }));

      setRunStateBySession((prev) => ({ ...prev, [sid]: 'running' }));

      /* 模拟真实流式处理窗口：期间可点右下角暂停，或再发一条体验上方悬浮 Steer */
      scheduleMockRunCompletion(sid, activeSession.modelId, 4200, false);
    },
    [activeSession.id, activeSession.modelId, messagesBySession, scheduleMockRunCompletion]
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
      const forkId = `sess-fork-${Date.now()}-${++forkSeqRef.current}`;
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
      inboxPausedBySession,
      toggleSessionPause,
      messagesBySession,
      activeMessages,
      isRunActive,
      isRunPaused,
      runStateBySession,
      queuedSteers,
      cancelQueuedSteer,
      flushQueuedSteerNow,
      abortActiveRun,
      resumeActiveRun,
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
      inboxPausedBySession,
      toggleSessionPause,
      messagesBySession,
      activeMessages,
      isRunActive,
      isRunPaused,
      runStateBySession,
      queuedSteers,
      cancelQueuedSteer,
      flushQueuedSteerNow,
      abortActiveRun,
      resumeActiveRun,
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
