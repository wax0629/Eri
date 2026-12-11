import { useEffect, useState } from 'react';
import * as Dialog from '@radix-ui/react-dialog';
import * as Switch from '@radix-ui/react-switch';
import { Clock, Cpu, Database, X } from 'lucide-react';
import { useWorkbench, type PackDefinition } from '../types/eri';

function AutomationSettingsView() {
  const [dreamEnabled, setDreamEnabled] = useState(true);
  const [raceCronEnabled, setRaceCronEnabled] = useState(true);
  const [telegramEnabled, setTelegramEnabled] = useState(false);

  const items = [
    {
      id: 'dream',
      title: '夜间 Dream 记忆整理',
      schedule: 'cron: 0 3 * * * · 空闲窗口执行',
      desc: '将已完成会话的经验沉淀为可直接编辑的 MEMORY.md 条目。',
      checked: dreamEnabled,
      onChange: setDreamEnabled,
    },
    {
      id: 'race',
      title: 'Go Race Detector 定时巡检',
      schedule: 'every 30m · 会话暂停时自动挂起',
      desc: '后台运行只读 go test -race 并将异常投递至当前会话 WAL Inbox。',
      checked: raceCronEnabled,
      onChange: setRaceCronEnabled,
    },
    {
      id: 'im',
      title: 'Telegram / Webhook IM 桥接',
      schedule: 'loopback 本机鉴权',
      desc: '允许通过已授权移动端通道向指定非特权会话投递消息。',
      checked: telegramEnabled,
      onChange: setTelegramEnabled,
    },
  ];

  return (
    <div className="space-y-4">
      <div>
        <h3 className="text-[14px] font-medium" style={{ color: 'var(--text-primary)' }}>
          Cron 定时任务与 IM 通道
        </h3>
        <p className="mt-1 text-[12.5px]" style={{ color: 'var(--text-muted)' }}>
          由 Automation Pack 提供，所有触发事件统一进入本地 SQLite WAL Inbox 并遵循会话暂停锁。
        </p>
      </div>

      <div className="divide-y" style={{ borderTop: '1px solid var(--border-subtle)' }}>
        {items.map((item) => (
          <div key={item.id} className="flex items-center justify-between gap-4 py-3.5">
            <div className="min-w-0">
              <div className="flex items-center gap-2.5">
                <span className="text-[13.5px] font-medium" style={{ color: 'var(--text-primary)' }}>
                  {item.title}
                </span>
                <span className="text-[12px] font-mono" style={{ color: 'var(--text-muted)' }}>
                  {item.schedule}
                </span>
              </div>
              <p className="mt-0.5 text-[12.5px]" style={{ color: 'var(--text-secondary)' }}>
                {item.desc}
              </p>
            </div>
            <Switch.Root
              checked={item.checked}
              onCheckedChange={item.onChange}
              className="eri-switch-root relative h-5 w-9 shrink-0 rounded-full"
              style={{
                backgroundColor: item.checked ? 'var(--btn-primary-bg)' : 'var(--bg-subtle)',
                border: '1px solid var(--border-default)',
              }}
            >
              <Switch.Thumb
                className="eri-switch-thumb block h-3.5 w-3.5 rounded-full"
                style={{
                  backgroundColor: item.checked ? 'var(--btn-primary-text)' : 'var(--text-muted)',
                  transform: item.checked ? 'translateX(17px)' : 'translateX(2px)',
                }}
              />
            </Switch.Root>
          </div>
        ))}
      </div>
    </div>
  );
}

export const automationPack: PackDefinition = {
  id: 'automation',
  name: 'Automation Pack',
  tagline: 'Cron 定时巡检、夜间 Dream 记忆整理与外部 IM 通道',
  description: '提供 Cron 定时任务与外部 IM 通道配置，零跨包依赖。',
  category: 'builtin',
  backendModules: ['pkg/ext/automation'],
  contributedSlots: ['settings'],
  settingsTab: {
    id: 'automation-timers',
    title: 'Cron 与通道',
    render: () => <AutomationSettingsView />,
  },
};

export function SettingsModal() {
  const {
    theme,
    settingsOpen,
    settingsInitialTab,
    closeSettings,
    models,
    packs,
    enabledPacks,
    runtimeCapabilities,
    runtimeConnected,
  } = useWorkbench();

  const brandMarkSrc =
    theme === 'dark' ? '/brand/svg/eri-icon-macos.svg' : '/brand/svg/eri-mark.svg';

  const packSettingsTabs = packs
    .filter((p) => enabledPacks[p.id] && p.settingsTab)
    .map((p) => ({ packName: p.name, ...p.settingsTab! }));

  const [activeTab, setActiveTab] = useState<string>('models');

  useEffect(() => {
    if (settingsOpen) {
      const validIds = ['models', 'storage', ...packSettingsTabs.map((t) => t.id)];
      setActiveTab(validIds.includes(settingsInitialTab) ? settingsInitialTab : 'models');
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
          className="eri-dialog-content fixed left-1/2 top-1/2 z-50 w-[640px] max-w-[94vw] -translate-x-1/2 -translate-y-1/2 overflow-hidden rounded-xl focus:outline-none"
          style={{
            backgroundColor: 'var(--bg-elevated)',
            border: '1px solid var(--border-default)',
            boxShadow: 'var(--shadow-popover)',
          }}
        >
          <div className="flex items-center justify-between px-5 py-3.5 eri-hairline-b">
            <div className="flex items-center gap-2.5">
              <img
                src={brandMarkSrc}
                alt="Eri"
                width={24}
                height={24}
                className="w-[24px] h-[24px] object-contain bg-transparent shrink-0"
              />
              <div>
                <Dialog.Title
                  className="text-[14px] font-medium tracking-[-0.012em]"
                  style={{ color: 'var(--text-primary)' }}
                >
                  工作台设置
                </Dialog.Title>
                <Dialog.Description
                  className="text-[12px]"
                  style={{ color: 'var(--text-muted)' }}
                >
                  Wire 协议适配、SQLite WAL 本地存储与已启用的 Pack 扩展项
                </Dialog.Description>
              </div>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-muted)' }}
                aria-label="关闭设置"
              >
                <X size={15} />
              </button>
            </Dialog.Close>
          </div>

          <div className="flex min-h-[340px]">
            <nav
              className="w-[168px] shrink-0 p-3 space-y-1 eri-hairline-r"
              style={{ backgroundColor: 'var(--bg-panel)' }}
            >
              <button
                type="button"
                onClick={() => setActiveTab('models')}
                className="eri-pressable flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-[13px] text-left hover:bg-[var(--bg-hover)]"
                style={{
                  backgroundColor: activeTab === 'models' ? 'var(--bg-active)' : 'transparent',
                  color: activeTab === 'models' ? 'var(--text-primary)' : 'var(--text-secondary)',
                  fontWeight: activeTab === 'models' ? 500 : 400,
                }}
              >
                <Cpu size={14} />
                <span>模型与协议</span>
              </button>
              <button
                type="button"
                onClick={() => setActiveTab('storage')}
                className="eri-pressable flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-[13px] text-left hover:bg-[var(--bg-hover)]"
                style={{
                  backgroundColor: activeTab === 'storage' ? 'var(--bg-active)' : 'transparent',
                  color: activeTab === 'storage' ? 'var(--text-primary)' : 'var(--text-secondary)',
                  fontWeight: activeTab === 'storage' ? 500 : 400,
                }}
              >
                <Database size={14} />
                <span>WAL 与同步</span>
              </button>

              {packSettingsTabs.map((tab) => (
                <button
                  key={tab.id}
                  type="button"
                  onClick={() => setActiveTab(tab.id)}
                  className="eri-pressable flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-[13px] text-left hover:bg-[var(--bg-hover)]"
                  style={{
                    backgroundColor: activeTab === tab.id ? 'var(--bg-active)' : 'transparent',
                    color: activeTab === tab.id ? 'var(--text-primary)' : 'var(--text-secondary)',
                    fontWeight: activeTab === tab.id ? 500 : 400,
                  }}
                >
                  <Clock size={14} />
                  <span className="truncate">{tab.title}</span>
                </button>
              ))}
            </nav>

            <div className="flex-1 p-5 overflow-y-auto">
              {activeTab === 'models' && (
                <div className="space-y-4">
                  <div>
                    <h3
                      className="text-[14px] font-medium"
                      style={{ color: 'var(--text-primary)' }}
                    >
                      三大原生 Wire 协议适配
                    </h3>
                    <p className="mt-1 text-[12.5px]" style={{ color: 'var(--text-muted)' }}>
                      会话中途跨厂商切换模型时，自动通过 <code className="font-mono">TransformMessages</code> 无损规整历史消息。
                    </p>
                  </div>

                  <div
                    className="divide-y"
                    style={{ borderTop: '1px solid var(--border-subtle)' }}
                  >
                    {models.map((m) => (
                      <div
                        key={m.id}
                        className="flex items-center justify-between py-3"
                      >
                        <div>
                          <div
                            className="text-[13.5px] font-medium"
                            style={{ color: 'var(--text-primary)' }}
                          >
                            {m.label}
                          </div>
                          <div
                            className="mt-0.5 text-[12px]"
                            style={{ color: 'var(--text-muted)' }}
                          >
                            {m.wireProtocol} · Context Window {m.contextWindow}
                          </div>
                        </div>
                        <span
                          className="text-[12px]"
                          style={{ color: 'var(--status-success-text)' }}
                        >
                          已就绪
                        </span>
                      </div>
                    ))}
                  </div>
                </div>
              )}

              {activeTab === 'storage' && (
                <div className="space-y-4">
                  <div>
                    <h3
                      className="text-[14px] font-medium"
                      style={{ color: 'var(--text-primary)' }}
                    >
                      SQLite WAL 状态库与 eri-sync 边界
                    </h3>
                    <p className="mt-1 text-[12.5px]" style={{ color: 'var(--text-muted)' }}>
                      Project、会话与 <code className="font-mono">MEMORY.md</code> 支持跨设备同步，本机目录与 Worktree 绑定始终留在本地。
                    </p>
                  </div>

                  <div
                    className="divide-y text-[13px]"
                    style={{ borderTop: '1px solid var(--border-subtle)' }}
                  >
                    <div className="flex items-center justify-between py-3">
                      <span style={{ color: 'var(--text-secondary)' }}>Go Runtime 连接状态</span>
                      <span
                        className="font-mono text-[12px]"
                        style={{
                          color: runtimeConnected
                            ? 'var(--status-success-text)'
                            : 'var(--text-muted)',
                        }}
                      >
                        {runtimeConnected && runtimeCapabilities
                          ? `已连接 · v${runtimeCapabilities.version} (${runtimeCapabilities.modules.join(', ')})`
                          : '离线预览（未检测到本地 API）'}
                      </span>
                    </div>
                    <div className="flex items-center justify-between py-3">
                      <span style={{ color: 'var(--text-secondary)' }}>本地状态存储</span>
                      <code className="font-mono text-[12px]" style={{ color: 'var(--text-primary)' }}>
                        .runtime/state.db (SQLite WAL · 0 CGO)
                      </code>
                    </div>
                    <div className="flex items-center justify-between py-3">
                      <span style={{ color: 'var(--text-secondary)' }}>$0 Cassette 离线录制回放</span>
                      <span style={{ color: 'var(--status-success-text)' }}>已启用</span>
                    </div>
                    <div className="flex items-center justify-between py-3">
                      <span style={{ color: 'var(--text-secondary)' }}>凭据加密同步</span>
                      <span className="font-mono text-[12px]" style={{ color: 'var(--text-muted)' }}>
                        E2EE auth.json
                      </span>
                    </div>
                  </div>
                </div>
              )}

              {packSettingsTabs.map(
                (tab) => activeTab === tab.id && <div key={tab.id}>{tab.render()}</div>
              )}
            </div>
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
