import { useEffect, useRef, useState } from 'react';
import * as Dialog from '@radix-ui/react-dialog';
import { BookOpen, Clock, Cpu, SlidersHorizontal, X } from 'lucide-react';
import type { KnowledgeApi } from '../api/knowledge';
import { isPackReady } from '../modules/packAvailability';
import { useWorkbench, type PackDefinition } from '../types/eri';
import { KnowledgeSettingsTab } from './settings/KnowledgeSettingsTab';
import { ModelsSettingsTab } from './settings/ModelsSettingsTab';
import { StorageSettingsTab } from './settings/StorageSettingsTab';
import type { RuntimeProbeClient, SettingsApi } from './settings/controller';

function AutomationSettingsView() {
  return (
    <div className="space-y-2">
      <h3 className="text-[14px] font-medium" style={{ color: 'var(--text-primary)' }}>
        自动化与定时任务
      </h3>
      <p className="text-[12.5px]" style={{ color: 'var(--text-muted)' }}>
        自动化计划与外部通道配置将在后续版本开放。
      </p>
    </div>
  );
}

export const automationPack: PackDefinition = {
  id: 'automation',
  name: 'Automation Pack',
  tagline: '定时任务、记忆整理与外部通道',
  description: '提供定时任务与外部消息通道配置。',
  category: 'builtin',
  backendModules: ['pkg/modules/automation'],
  contributedSlots: ['settings'],
  settingsTab: {
    id: 'automation-timers',
    title: '自动化',
    render: () => <AutomationSettingsView />,
  },
};

export interface SettingsModalProps {
  onModelsChanged?: () => void;
  apiClient?: SettingsApi;
  probeClient?: RuntimeProbeClient;
  knowledgeClient?: KnowledgeApi;
}

export function SettingsModal({
  onModelsChanged,
  apiClient,
  probeClient,
  knowledgeClient,
}: SettingsModalProps = {}) {
  const {
    theme,
    settingsOpen,
    settingsInitialTab,
    closeSettings,
    packs,
    enabledPacks,
    projects = [],
    activeSessionId = '',
    activeSession,
    draftProjectId = '',
    draftWorkspaceTarget,
    runtimeCapabilities,
    runtimeConnected,
    notify,
  } = useWorkbench();

  const contentRef = useRef<HTMLDivElement | null>(null);
  const brandMarkSrc =
    theme === 'dark' ? '/brand/svg/eri-icon-macos.svg' : '/brand/svg/eri-mark.svg';

  const packSettingsTabs = packs
    .filter((p) => enabledPacks[p.id] && isPackReady(p, runtimeCapabilities?.modules) && p.settingsTab)
    .map((p) => ({ packName: p.name, ...p.settingsTab! }));

  const [activeTab, setActiveTab] = useState<string>('models');

  useEffect(() => {
    if (settingsOpen) {
      const normalized = settingsInitialTab === 'general' ? 'storage' : settingsInitialTab;
      const validIds = ['models', 'storage', 'knowledge', ...packSettingsTabs.map((t) => t.id)];
      setActiveTab(validIds.includes(normalized) ? normalized : 'models');
    }
  }, [settingsOpen, settingsInitialTab, packSettingsTabs.length]);

  return (
    <Dialog.Root open={settingsOpen} onOpenChange={(open) => !open && closeSettings()}>
      <Dialog.Portal>
        <Dialog.Overlay
          className="eri-dialog-overlay fixed inset-0 z-40"
          style={{ backgroundColor: 'var(--bg-overlay)' }}
        />
        <Dialog.Content
          ref={contentRef}
          tabIndex={-1}
          onOpenAutoFocus={(e) => {
            e.preventDefault();
            contentRef.current?.focus();
          }}
          className="eri-dialog-content fixed left-1/2 top-1/2 z-50 flex h-[600px] max-h-[86vh] w-[840px] max-w-[94vw] -translate-x-1/2 -translate-y-1/2 flex-col overflow-hidden rounded-xl focus:outline-none"
          style={{
            backgroundColor: 'var(--bg-elevated)',
            border: '1px solid var(--border-default)',
            boxShadow: 'var(--shadow-popover)',
          }}
        >
          <div className="flex shrink-0 items-center justify-between px-5 py-3 eri-hairline-b">
            <div className="flex items-center gap-2.5">
              <img
                src={brandMarkSrc}
                alt="Eri"
                width={24}
                height={24}
                className="h-[24px] w-[24px] shrink-0 bg-transparent object-contain"
              />
              <Dialog.Title
                className="text-[14px] font-medium tracking-[-0.012em]"
                style={{ color: 'var(--text-primary)' }}
              >
                工作台设置
              </Dialog.Title>
              <Dialog.Description className="sr-only">
                管理模型服务、连接状态与工作台基础设置
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-muted)' }}
                aria-label="关闭设置"
              >
                <X size={16} />
              </button>
            </Dialog.Close>
          </div>

          <div className="flex min-h-0 flex-1 overflow-hidden">
            <nav
              aria-label="设置分类"
              className="w-[152px] shrink-0 space-y-0.5 overflow-y-auto p-2.5 eri-hairline-r"
              style={{ backgroundColor: 'var(--bg-panel)' }}
            >
              <button
                type="button"
                onClick={() => setActiveTab('models')}
                data-selected={activeTab === 'models' ? 'true' : undefined}
                className="eri-pressable eri-selectable-row flex h-8 w-full items-center gap-2 rounded-lg px-2.5 text-left text-[13px]"
                style={{
                  color: activeTab === 'models' ? 'var(--text-primary)' : 'var(--text-secondary)',
                  fontWeight: activeTab === 'models' ? 500 : 400,
                }}
              >
                <Cpu size={14} className="shrink-0" />
                <span className="leading-none">模型服务</span>
              </button>
              <button
                type="button"
                onClick={() => setActiveTab('storage')}
                data-selected={activeTab === 'storage' ? 'true' : undefined}
                className="eri-pressable eri-selectable-row flex h-8 w-full items-center gap-2 rounded-lg px-2.5 text-left text-[13px]"
                style={{
                  color: activeTab === 'storage' ? 'var(--text-primary)' : 'var(--text-secondary)',
                  fontWeight: activeTab === 'storage' ? 500 : 400,
                }}
              >
                <SlidersHorizontal size={14} className="shrink-0" />
                <span className="leading-none">常规与连接</span>
              </button>
              <button
                type="button"
                onClick={() => setActiveTab('knowledge')}
                data-selected={activeTab === 'knowledge' ? 'true' : undefined}
                className="eri-pressable eri-selectable-row flex h-8 w-full items-center gap-2 rounded-lg px-2.5 text-left text-[13px]"
                style={{
                  color:
                    activeTab === 'knowledge' ? 'var(--text-primary)' : 'var(--text-secondary)',
                  fontWeight: activeTab === 'knowledge' ? 500 : 400,
                }}
              >
                <BookOpen size={14} className="shrink-0" />
                <span className="leading-none">记忆与技能</span>
              </button>

              {packSettingsTabs.map((tab) => (
                <button
                  key={tab.id}
                  type="button"
                  onClick={() => setActiveTab(tab.id)}
                  data-selected={activeTab === tab.id ? 'true' : undefined}
                  className="eri-pressable eri-selectable-row flex h-8 w-full items-center gap-2 rounded-lg px-2.5 text-left text-[13px]"
                  style={{
                    color: activeTab === tab.id ? 'var(--text-primary)' : 'var(--text-secondary)',
                    fontWeight: activeTab === tab.id ? 500 : 400,
                  }}
                >
                  <Clock size={14} className="shrink-0" />
                  <span className="truncate leading-none">{tab.title}</span>
                </button>
              ))}
            </nav>

            <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
              {activeTab === 'models' && (
                <ModelsSettingsTab
                  open={settingsOpen}
                  apiClient={apiClient}
                  onModelsChanged={onModelsChanged}
                  notify={notify}
                />
              )}

              {activeTab === 'storage' && (
                <div className="flex-1 overflow-y-auto px-6 py-5">
                  <StorageSettingsTab
                    open={settingsOpen}
                    initialCapabilities={runtimeCapabilities}
                    initialConnected={runtimeConnected}
                    probeClient={probeClient}
                  />
                </div>
              )}

              {activeTab === 'knowledge' && (
                <KnowledgeSettingsTab
                  open={settingsOpen}
                  activeSessionId={activeSessionId}
                  activeSessionTitle={activeSession?.title}
                  activeProjectId={
                    activeSession?.projectId ||
                    draftProjectId ||
                    draftWorkspaceTarget?.projectId ||
                    ''
                  }
                  projects={projects}
                  runtimeCapabilities={runtimeCapabilities}
                  knowledgeClient={knowledgeClient}
                  notify={notify}
                />
              )}

              {packSettingsTabs.map(
                (tab) =>
                  activeTab === tab.id && (
                    <div key={tab.id} className="flex-1 overflow-y-auto px-6 py-5">
                      {tab.render()}
                    </div>
                  ),
              )}
            </div>
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
