import { Plus } from 'lucide-react';
import type { AuthCredentialView, Provider } from '../../api/types';
import { getAuthCredential } from './controller';

export interface ProviderSidebarProps {
  providers: Provider[];
  authByProvider: Record<string, AuthCredentialView>;
  selectedProviderId: string | null;
  isCreating: boolean;
  disabled?: boolean;
  onSelectProvider: (providerId: string) => void;
  onStartCreate: () => void;
}

function getStatusDotColor(provider: Provider, auth?: AuthCredentialView): {
  color: string;
  label: string;
} {
  if (auth) {
    if (auth.configured) {
      return { color: 'var(--status-success)', label: '已就绪' };
    }
    return { color: 'var(--status-warning)', label: '凭据未生效' };
  }
  if (provider.models.length > 0) {
    return { color: 'var(--status-success)', label: '已就绪' };
  }
  return { color: 'var(--text-faint)', label: '待配置' };
}

export function ProviderSidebar({
  providers,
  authByProvider,
  selectedProviderId,
  isCreating,
  disabled = false,
  onSelectProvider,
  onStartCreate,
}: ProviderSidebarProps) {
  return (
    <aside
      aria-label="模型服务列表"
      className="flex w-[196px] shrink-0 flex-col overflow-y-auto px-2.5 py-3.5 eri-hairline-r"
      style={{ backgroundColor: 'var(--bg-canvas)' }}
    >
      <div>
        <div
          className="px-2 pb-1.5 text-[11.5px] font-medium"
          style={{ color: 'var(--text-muted)' }}
        >
          API
        </div>

        {providers.length > 0 && (
          <div className="space-y-0.5">
            {providers.map((provider) => {
              const isSelected = !isCreating && provider.provider_id === selectedProviderId;
              const auth = getAuthCredential(authByProvider, provider.provider_id);
              const dot = getStatusDotColor(provider, auth);
              return (
                <button
                  key={provider.provider_id}
                  type="button"
                  disabled={disabled}
                  onClick={() => onSelectProvider(provider.provider_id)}
                  aria-current={isSelected ? 'true' : undefined}
                  className="eri-pressable flex w-full items-center justify-between gap-2 rounded-md px-2 py-1.5 text-left hover:bg-[var(--bg-hover)]"
                  style={{
                    backgroundColor: isSelected ? 'var(--bg-active)' : 'transparent',
                    color: isSelected ? 'var(--text-primary)' : 'var(--text-secondary)',
                    fontWeight: isSelected ? 500 : 400,
                  }}
                >
                  <span className="flex min-w-0 items-center gap-2">
                    <span
                      className="h-1.5 w-1.5 shrink-0 rounded-full"
                      style={{ backgroundColor: dot.color }}
                      title={dot.label}
                      aria-hidden="true"
                    />
                    <span className="truncate text-[13px]">
                      {provider.name || provider.provider_id}
                    </span>
                  </span>
                  <span
                    className="shrink-0 tabular-nums text-[11.5px]"
                    style={{ color: 'var(--text-muted)' }}
                    title={`已启用 ${provider.models.length} 个模型`}
                  >
                    {provider.models.length}
                  </span>
                </button>
              );
            })}
          </div>
        )}

        <button
          type="button"
          disabled={disabled}
          onClick={onStartCreate}
          aria-current={isCreating ? 'true' : undefined}
          className="eri-pressable mt-1 flex h-8 w-full items-center gap-1.5 rounded-md px-2 text-left text-[12.5px] hover:bg-[var(--bg-hover)]"
          style={{
            backgroundColor: isCreating ? 'var(--bg-active)' : 'transparent',
            color: isCreating ? 'var(--text-primary)' : 'var(--text-secondary)',
            fontWeight: isCreating ? 500 : 400,
          }}
        >
          <Plus size={14} className="shrink-0" />
          <span className="leading-none">添加 API</span>
        </button>
      </div>

      <div className="mt-5 pt-3.5 eri-hairline-t">
        <div
          className="px-2 pb-1 text-[11.5px] font-medium"
          style={{ color: 'var(--text-muted)' }}
        >
          订阅
        </div>
        <p className="px-2 py-1 text-[12px]" style={{ color: 'var(--text-faint)' }}>
          暂未开放，后续支持
        </p>
      </div>
    </aside>
  );
}
