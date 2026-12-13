import { useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react';
import {
  ArrowDown,
  ArrowUp,
  KeyRound,
  Plus,
  RefreshCw,
  Search,
  Star,
  Trash2,
  X,
} from 'lucide-react';
import type { AuthCredentialView, ModelConfig, Provider, ThinkingLevel, WireAPI } from '../../api/types';
import {
  PROVIDER_TEMPLATES,
  THINKING_LEVEL_OPTIONS,
  WIRE_API_OPTIONS,
  formatTokenCount,
  getWireApiMeta,
  type ProviderTemplate,
} from './constants';
import {
  createEmptyModelDraft,
  createEmptyProviderDraft,
  createModelDraftFromConfig,
  createProviderDraftFromProvider,
  createSettingsController,
  getAuthCredential,
  getOrphanedAuthCredentials,
  modelRef,
  type AuthFormDraft,
  type ModelFormDraft,
  type ModelsSettingsState,
  type ProviderFormDraft,
  type SettingsApi,
  type SettingsController,
} from './controller';

export interface ModelsSettingsTabProps {
  open: boolean;
  apiClient?: SettingsApi;
  onModelsChanged?: () => void;
  notify?: (message: string) => void;
}

export interface ModelsSettingsViewProps {
  state: ModelsSettingsState;
  providerFormMode: 'create' | 'edit' | null;
  providerDraft: ProviderFormDraft;
  modelFormMode: 'create' | 'edit' | null;
  modelDraft: ModelFormDraft;
  confirmDeleteProviderId: string | null;
  confirmDeleteAuthProviderId: string | null;
  confirmDeleteModelKey: string | null;
  onRefresh: () => void;
  onDismissFeedback: () => void;
  onSelectProvider: (providerId: string) => void;
  onOpenCreateProvider: (template?: ProviderTemplate) => void;
  onOpenEditProvider: (provider: Provider) => void;
  onCancelProviderForm: () => void;
  onChangeProviderDraft: (patch: Partial<ProviderFormDraft>) => void;
  onApplyTemplate: (template: ProviderTemplate) => void;
  onSubmitProvider: () => void;
  onRequestDeleteProvider: (providerId: string | null) => void;
  onConfirmDeleteProvider: (providerId: string) => void;
  onOpenAuthEditor: () => void;
  onCloseAuthEditor: () => void;
  onChangeAuthDraft: (patch: Partial<AuthFormDraft>) => void;
  onSubmitAuth: () => void;
  onRequestDeleteAuth: (providerId: string | null) => void;
  onConfirmDeleteAuth: (providerId: string) => void;
  onDiscoverPreview: (providerId: string) => void;
  onDiscoverMerge: (providerId: string) => void;
  onCloseDiscoveryPreview: () => void;
  onOpenCreateModel: () => void;
  onOpenEditModel: (model: ModelConfig) => void;
  onCancelModelForm: () => void;
  onChangeModelDraft: (patch: Partial<ModelFormDraft>) => void;
  onSubmitModel: () => void;
  onRequestDeleteModel: (key: string | null) => void;
  onConfirmDeleteModel: (providerId: string, modelId: string) => void;
  onToggleFavorite: (ref: string) => void;
  onMoveFavorite: (ref: string, direction: 'up' | 'down') => void;
}

function formatCredentialBadge(cred?: AuthCredentialView): {
  label: string;
  tone: 'success' | 'warning' | 'muted';
} {
  if (!cred) {
    return { label: '未配置凭据', tone: 'muted' };
  }
  if (cred.configured) {
    if (cred.env_vars && cred.env_vars.length > 0) {
      return {
        label: `已就绪 · ${cred.masked_value ?? '****'} (${cred.env_vars.map((v) => `\${${v}}`).join(', ')})`,
        tone: 'success',
      };
    }
    return {
      label: `已就绪 · ${cred.masked_value ?? '****'}`,
      tone: 'success',
    };
  }
  if (cred.env_vars && cred.env_vars.length > 0) {
    return {
      label: `环境变量未生效 (${cred.env_vars.map((v) => `\${${v}}`).join(', ')})`,
      tone: 'warning',
    };
  }
  return { label: '凭据未就绪', tone: 'warning' };
}

function toneColor(tone: 'success' | 'warning' | 'muted'): string {
  if (tone === 'success') return 'var(--status-success-text)';
  if (tone === 'warning') return 'var(--status-warning-text)';
  return 'var(--text-muted)';
}

function formatModelMeta(model: ModelConfig): string {
  const parts: string[] = [];
  const ctx = formatTokenCount(model.context_window);
  const maxOut = formatTokenCount(model.max_output);
  if (ctx) parts.push(`Context ${ctx}`);
  if (maxOut) parts.push(`输出 ${maxOut}`);
  if (model.supports_tools) parts.push('Tools');
  if (model.reasoning) parts.push('Reasoning');
  if (model.default_thinking) parts.push(`Thinking: ${model.default_thinking}`);
  return parts.length > 0 ? parts.join(' · ') : '未标注能力元数据';
}

function suggestedEnvPlaceholder(provider: Provider): string {
  const matched = PROVIDER_TEMPLATES.find((t) => t.provider_id === provider.provider_id);
  if (matched) return matched.env_placeholder;
  return getWireApiMeta(provider.wire_api).defaultEnvVar;
}

export function ModelsSettingsView(props: ModelsSettingsViewProps) {
  const {
    state,
    providerFormMode,
    providerDraft,
    modelFormMode,
    modelDraft,
    confirmDeleteProviderId,
    confirmDeleteAuthProviderId,
    confirmDeleteModelKey,
  } = props;

  const isBusy = state.busyAction !== null;
  const favoritesDisabled = isBusy || state.favoritesSyncStale;
  const selectedProvider =
    state.providers.find((p) => p.provider_id === state.selectedProviderId) ?? null;
  const selectedAuth = selectedProvider
    ? getAuthCredential(state.authByProvider, selectedProvider.provider_id)
    : undefined;
  const orphanedCredentials = getOrphanedAuthCredentials(state.providers, state.authByProvider);
  const favoriteSet = new Set(state.groupedModels.favorites.map((item) => item.ref));
  const registeredModelIds = new Set(selectedProvider?.models.map((m) => m.id) ?? []);
  const activePreview =
    selectedProvider && state.discoveryPreview?.provider_id === selectedProvider.provider_id
      ? state.discoveryPreview
      : null;

  return (
    <div className="space-y-4">
      <div className="flex items-start justify-between gap-3">
        <div>
          <h3 className="text-[14px] font-medium" style={{ color: 'var(--text-primary)' }}>
            模型与协议配置
          </h3>
          <p className="mt-1 text-[12.5px]" style={{ color: 'var(--text-muted)' }}>
            直接管理本地 <code className="font-mono">models.json</code> 与脱敏{' '}
            <code className="font-mono">auth.json</code>，支持四大 Wire 协议、免费发现与收藏置顶。
          </p>
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          <button
            type="button"
            onClick={props.onRefresh}
            disabled={state.loading || isBusy}
            className="eri-pressable inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[12px] hover:bg-[var(--bg-hover)]"
            style={{
              color: 'var(--text-secondary)',
              border: '1px solid var(--border-default)',
            }}
            aria-label="刷新模型配置"
          >
            <RefreshCw size={12} className={state.loading ? 'eri-run-ring' : undefined} />
            <span>刷新</span>
          </button>
          <button
            type="button"
            onClick={() => props.onOpenCreateProvider()}
            disabled={isBusy}
            className="eri-btn-primary inline-flex h-7 items-center gap-1 rounded-md px-2.5 text-[12px] font-medium"
          >
            <Plus size={13} />
            <span>新增 Provider</span>
          </button>
        </div>
      </div>

      {state.error && (
        <div
          role="alert"
          className="flex items-start justify-between gap-2 rounded-md px-3 py-2 text-[12.5px]"
          style={{
            backgroundColor: 'var(--status-danger-bg)',
            border: '1px solid var(--status-danger-border)',
            color: 'var(--status-danger-text)',
          }}
        >
          <span className="min-w-0 break-words">{state.error}</span>
          <button
            type="button"
            onClick={props.onDismissFeedback}
            className="eri-pressable-icon shrink-0 rounded p-0.5"
            aria-label="关闭错误提示"
          >
            <X size={13} />
          </button>
        </div>
      )}

      {state.notice && !state.error && (
        <div
          role="status"
          className="flex items-start justify-between gap-2 rounded-md px-3 py-2 text-[12.5px]"
          style={{
            backgroundColor: 'var(--status-success-bg)',
            border: '1px solid var(--status-success-border)',
            color: 'var(--status-success-text)',
          }}
        >
          <span className="min-w-0 break-words">{state.notice}</span>
          <button
            type="button"
            onClick={props.onDismissFeedback}
            className="eri-pressable-icon shrink-0 rounded p-0.5"
            aria-label="关闭状态提示"
          >
            <X size={13} />
          </button>
        </div>
      )}

      {state.groupedModels.favorites.length > 0 && (
        <section className="pt-3 eri-hairline-t">
          <div className="flex items-center justify-between">
            <span className="text-[12.5px] font-medium" style={{ color: 'var(--text-primary)' }}>
              置顶收藏 ({state.groupedModels.favorites.length})
            </span>
            <span className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
              主界面模型选择器按此顺序置顶展示
            </span>
          </div>
          <div className="mt-2 divide-y" style={{ borderTop: '1px solid var(--border-subtle)' }}>
            {state.groupedModels.favorites.map((entry, idx) => (
              <div
                key={entry.ref}
                className="flex items-center justify-between gap-2 py-2 text-[12.5px]"
              >
                <div className="min-w-0 flex items-center gap-2">
                  <Star
                    size={12}
                    fill="currentColor"
                    style={{ color: 'var(--status-warning-text)' }}
                    className="shrink-0"
                  />
                  <span className="truncate font-medium" style={{ color: 'var(--text-primary)' }}>
                    {entry.spec.display_name || entry.spec.model}
                  </span>
                  <code className="truncate font-mono text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                    {entry.ref}
                  </code>
                </div>
                <div className="flex shrink-0 items-center gap-1">
                  {state.groupedModels.favorites.length > 1 && (
                    <>
                      <button
                        type="button"
                        disabled={favoritesDisabled || idx === 0}
                        onClick={() => props.onMoveFavorite(entry.ref, 'up')}
                        className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded hover:bg-[var(--bg-hover)]"
                        style={{ color: 'var(--text-muted)' }}
                        aria-label={`上移收藏 ${entry.ref}`}
                      >
                        <ArrowUp size={12} />
                      </button>
                      <button
                        type="button"
                        disabled={favoritesDisabled || idx === state.groupedModels.favorites.length - 1}
                        onClick={() => props.onMoveFavorite(entry.ref, 'down')}
                        className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded hover:bg-[var(--bg-hover)]"
                        style={{ color: 'var(--text-muted)' }}
                        aria-label={`下移收藏 ${entry.ref}`}
                      >
                        <ArrowDown size={12} />
                      </button>
                    </>
                  )}
                  <button
                    type="button"
                    disabled={favoritesDisabled}
                    onClick={() => props.onToggleFavorite(entry.ref)}
                    className="eri-text-action px-1.5 text-[11.5px]"
                  >
                    取消置顶
                  </button>
                </div>
              </div>
            ))}
          </div>
          {state.favoritesSyncStale && (
            <div className="mt-1.5 text-[11.5px]" style={{ color: 'var(--status-warning-text)' }}>
              收藏目录尚未与服务端同步，请先点击右上角「刷新」后再调整收藏。
            </div>
          )}
        </section>
      )}

      {providerFormMode !== null && (
        <section
          className="space-y-3 py-3.5 eri-hairline-t eri-hairline-b"
          style={{ backgroundColor: 'var(--bg-code)', marginInline: '-20px', paddingInline: '20px' }}
        >
          <div className="flex items-center justify-between">
            <h4 className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
              {providerFormMode === 'create' ? '新增 Provider' : `编辑 Provider · ${providerDraft.provider_id}`}
            </h4>
            <button
              type="button"
              onClick={props.onCancelProviderForm}
              className="eri-text-action text-[12px]"
            >
              取消
            </button>
          </div>

          {providerFormMode === 'create' && (
            <div className="space-y-1.5">
              <div className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                常用官方与兼容端点快捷预填：
              </div>
              <div className="flex flex-wrap gap-1.5">
                {PROVIDER_TEMPLATES.map((tpl) => (
                  <button
                    key={tpl.key}
                    type="button"
                    onClick={() => props.onApplyTemplate(tpl)}
                    className="eri-pressable rounded-md px-2.5 py-1 text-[12px] hover:bg-[var(--bg-hover)]"
                    style={{
                      backgroundColor:
                        providerDraft.provider_id === tpl.provider_id &&
                        providerDraft.wire_api === tpl.wire_api
                          ? 'var(--bg-active)'
                          : 'var(--bg-elevated)',
                      border: '1px solid var(--border-default)',
                      color: 'var(--text-primary)',
                    }}
                  >
                    {tpl.label}
                  </button>
                ))}
              </div>
            </div>
          )}

          <div className="grid grid-cols-2 gap-3">
            <label className="block space-y-1">
              <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                Provider ID
              </span>
              <input
                type="text"
                value={providerDraft.provider_id}
                disabled={providerFormMode === 'edit' || isBusy}
                onChange={(e) => props.onChangeProviderDraft({ provider_id: e.target.value })}
                placeholder="如 anthropic / openai / openrouter"
                className="eri-search-input w-full rounded-md px-2.5 py-1.5 font-mono text-[12.5px] focus:outline-none"
              />
            </label>
            <label className="block space-y-1">
              <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                显示名称
              </span>
              <input
                type="text"
                value={providerDraft.name}
                disabled={isBusy}
                onChange={(e) => props.onChangeProviderDraft({ name: e.target.value })}
                placeholder="留空则使用 Provider ID"
                className="eri-search-input w-full rounded-md px-2.5 py-1.5 text-[12.5px] focus:outline-none"
              />
            </label>
          </div>

          <div className="grid grid-cols-2 gap-3">
            <label className="block space-y-1">
              <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                Wire 协议
              </span>
              <select
                value={providerDraft.wire_api}
                disabled={isBusy}
                onChange={(e) => {
                  const nextWire = e.target.value as WireAPI;
                  props.onChangeProviderDraft({ wire_api: nextWire });
                }}
                className="eri-search-input w-full rounded-md px-2.5 py-1.5 text-[12.5px] focus:outline-none"
              >
                {WIRE_API_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </label>
            <label className="block space-y-1">
              <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                Base URL
              </span>
              <input
                type="url"
                value={providerDraft.base_url}
                disabled={isBusy}
                onChange={(e) => props.onChangeProviderDraft({ base_url: e.target.value })}
                placeholder={getWireApiMeta(providerDraft.wire_api).defaultBaseUrl}
                className="eri-search-input w-full rounded-md px-2.5 py-1.5 font-mono text-[12.5px] focus:outline-none"
              />
            </label>
          </div>

          <div className="flex items-center justify-end gap-2 pt-1">
            <button
              type="button"
              onClick={props.onCancelProviderForm}
              disabled={isBusy}
              className="eri-pressable rounded-md px-3 py-1.5 text-[12px] hover:bg-[var(--bg-hover)]"
              style={{ color: 'var(--text-secondary)', border: '1px solid var(--border-default)' }}
            >
              取消
            </button>
            <button
              type="button"
              onClick={props.onSubmitProvider}
              disabled={isBusy}
              className="eri-btn-primary rounded-md px-3 py-1.5 text-[12px] font-medium"
            >
              {state.busyAction === 'save-provider' ? '保存中…' : '保存 Provider'}
            </button>
          </div>
        </section>
      )}

      {state.loading && !state.loaded ? (
        <div
          className="py-10 text-center text-[13px] eri-hairline-t"
          style={{ color: 'var(--text-muted)' }}
        >
          正在从本地 Runtime 加载 Provider、模型与凭据状态…
        </div>
      ) : state.providers.length === 0 ? (
        <div className="space-y-3 py-6 eri-hairline-t">
          <div className="text-[13px]" style={{ color: 'var(--text-secondary)' }}>
            尚未配置任何模型 Provider。选择一个模板快速创建，随后即可配置 API Key 或{' '}
            <code className="font-mono">${'{ENV_VAR}'}</code> 并免费拉取上游模型列表。
          </div>
          <div className="flex flex-wrap gap-2">
            {PROVIDER_TEMPLATES.map((tpl) => (
              <button
                key={tpl.key}
                type="button"
                onClick={() => props.onOpenCreateProvider(tpl)}
                className="eri-pressable inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-[12.5px] hover:bg-[var(--bg-hover)]"
                style={{
                  border: '1px solid var(--border-default)',
                  color: 'var(--text-primary)',
                }}
              >
                <Plus size={12} />
                <span>{tpl.label}</span>
              </button>
            ))}
          </div>
        </div>
      ) : (
        <div className="space-y-4">
          <section>
            <div className="mb-1.5 text-[12px]" style={{ color: 'var(--text-muted)' }}>
              已配置 Provider（{state.providers.length}）
            </div>
            <div
              className="divide-y"
              style={{
                borderTop: '1px solid var(--border-subtle)',
                borderBottom: '1px solid var(--border-subtle)',
              }}
            >
              {state.providers.map((provider) => {
                const isSelected = provider.provider_id === selectedProvider?.provider_id;
                const badge = formatCredentialBadge(
                  getAuthCredential(state.authByProvider, provider.provider_id),
                );
                return (
                  <button
                    key={provider.provider_id}
                    type="button"
                    onClick={() => props.onSelectProvider(provider.provider_id)}
                    aria-current={isSelected ? 'true' : undefined}
                    className="flex w-full items-center justify-between gap-3 px-2.5 py-2.5 text-left transition-colors hover:bg-[var(--bg-hover)]"
                    style={{
                      backgroundColor: isSelected ? 'var(--bg-active)' : 'transparent',
                    }}
                  >
                    <div className="min-w-0">
                      <div className="flex items-center gap-2">
                        <span
                          className="truncate text-[13px] font-medium"
                          style={{ color: 'var(--text-primary)' }}
                        >
                          {provider.name || provider.provider_id}
                        </span>
                        <code
                          className="text-[11.5px] font-mono"
                          style={{ color: 'var(--text-muted)' }}
                        >
                          {provider.provider_id}
                        </code>
                      </div>
                      <div className="mt-0.5 truncate text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                        <span className="font-mono">{provider.wire_api}</span>
                        {provider.base_url ? ` · ${provider.base_url}` : ''}
                      </div>
                    </div>
                    <div className="shrink-0 text-right">
                      <div className="text-[11.5px] font-mono" style={{ color: toneColor(badge.tone) }}>
                        {badge.label}
                      </div>
                      <div className="mt-0.5 text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                        {provider.models.length} 个模型
                      </div>
                    </div>
                  </button>
                );
              })}
            </div>
          </section>

          {selectedProvider && (
            <div className="space-y-4">
              <section className="space-y-2">
                <div className="flex items-center justify-between gap-2">
                  <div>
                    <div className="flex items-center gap-2">
                      <h4 className="text-[13.5px] font-medium" style={{ color: 'var(--text-primary)' }}>
                        {selectedProvider.name || selectedProvider.provider_id}
                      </h4>
                      <span
                        className="rounded px-1.5 py-0.5 font-mono text-[11px]"
                        style={{
                          backgroundColor: 'var(--bg-subtle)',
                          color: 'var(--text-secondary)',
                        }}
                      >
                        {selectedProvider.wire_api}
                      </span>
                    </div>
                    <div className="mt-0.5 font-mono text-[12px]" style={{ color: 'var(--text-muted)' }}>
                      {selectedProvider.base_url || getWireApiMeta(selectedProvider.wire_api).defaultBaseUrl}
                    </div>
                  </div>
                  <div className="flex shrink-0 items-center gap-2">
                    <button
                      type="button"
                      disabled={isBusy}
                      onClick={() => props.onOpenEditProvider(selectedProvider)}
                      className="eri-text-action text-[12px]"
                    >
                      编辑协议
                    </button>
                    {confirmDeleteProviderId === selectedProvider.provider_id ? (
                      <span className="inline-flex items-center gap-1.5 text-[12px]">
                        <button
                          type="button"
                          disabled={isBusy}
                          onClick={() => props.onConfirmDeleteProvider(selectedProvider.provider_id)}
                          className="eri-btn-danger-soft rounded px-2 py-0.5 text-[11.5px] font-medium"
                        >
                          确认删除
                        </button>
                        <button
                          type="button"
                          disabled={isBusy}
                          onClick={() => props.onRequestDeleteProvider(null)}
                          className="eri-text-action text-[11.5px]"
                        >
                          取消
                        </button>
                      </span>
                    ) : (
                      <button
                        type="button"
                        disabled={isBusy}
                        onClick={() => props.onRequestDeleteProvider(selectedProvider.provider_id)}
                        className="eri-text-action inline-flex items-center gap-1 text-[12px]"
                        style={{ color: 'var(--status-danger-text)' }}
                      >
                        <Trash2 size={12} />
                        <span>删除 Provider</span>
                      </button>
                    )}
                  </div>
                </div>
                {confirmDeleteProviderId === selectedProvider.provider_id && selectedAuth && (
                  <div className="text-[11.5px]" style={{ color: 'var(--status-warning-text)' }}>
                    删除 Provider 不会自动清除 <code className="font-mono">auth.json</code>{' '}
                    中的同名凭据；如不再复用，请在删除后于下方「未关联的孤立凭据」区清理。
                  </div>
                )}
              </section>

              <section className="space-y-2.5 pt-3 eri-hairline-t">
                <div className="flex items-center justify-between gap-2">
                  <div className="min-w-0">
                    <div className="flex items-center gap-1.5 text-[12.5px] font-medium" style={{ color: 'var(--text-primary)' }}>
                      <KeyRound size={13} />
                      <span>认证凭据</span>
                    </div>
                    <div className="mt-1 text-[12px]">
                      {selectedAuth ? (
                        <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
                          <span
                            className="font-mono"
                            style={{
                              color: selectedAuth.configured
                                ? 'var(--status-success-text)'
                                : 'var(--status-warning-text)',
                            }}
                          >
                            {selectedAuth.configured
                              ? `已就绪 · ${selectedAuth.masked_value ?? '****'}`
                              : '环境变量未生效'}
                          </span>
                          <span style={{ color: 'var(--text-muted)' }}>
                            {selectedAuth.type === 'bearer'
                              ? 'Bearer'
                              : `API Key${selectedAuth.header ? ` (${selectedAuth.header})` : ''}`}
                          </span>
                          {selectedAuth.env_vars && selectedAuth.env_vars.length > 0 && (
                            <code className="font-mono text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                              {selectedAuth.env_vars.map((v) => `\${${v}}`).join(', ')}
                            </code>
                          )}
                        </div>
                      ) : (
                        <span style={{ color: 'var(--text-muted)' }}>
                          尚未配置凭据。支持直接粘贴 API Key 或使用 <code className="font-mono">${'{ENV_VAR}'}</code> 占位符。
                        </span>
                      )}
                    </div>
                  </div>
                  <div className="flex shrink-0 items-center gap-2">
                    <button
                      type="button"
                      disabled={isBusy}
                      onClick={state.authEditorOpen ? props.onCloseAuthEditor : props.onOpenAuthEditor}
                      className="eri-pressable rounded-md px-2.5 py-1 text-[12px] hover:bg-[var(--bg-hover)]"
                      style={{
                        border: '1px solid var(--border-default)',
                        color: 'var(--text-primary)',
                      }}
                    >
                      {state.authEditorOpen ? '收起' : selectedAuth ? '更换凭据' : '配置凭据'}
                    </button>
                    {selectedAuth &&
                      (confirmDeleteAuthProviderId === selectedProvider.provider_id ? (
                        <span className="inline-flex items-center gap-1.5 text-[12px]">
                          <button
                            type="button"
                            disabled={isBusy}
                            onClick={() => props.onConfirmDeleteAuth(selectedProvider.provider_id)}
                            className="eri-btn-danger-soft rounded px-2 py-0.5 text-[11.5px] font-medium"
                          >
                            确认清除
                          </button>
                          <button
                            type="button"
                            disabled={isBusy}
                            onClick={() => props.onRequestDeleteAuth(null)}
                            className="eri-text-action text-[11.5px]"
                          >
                            取消
                          </button>
                        </span>
                      ) : (
                        <button
                          type="button"
                          disabled={isBusy}
                          onClick={() => props.onRequestDeleteAuth(selectedProvider.provider_id)}
                          className="eri-text-action text-[12px]"
                          style={{ color: 'var(--status-danger-text)' }}
                        >
                          清除凭据
                        </button>
                      ))}
                  </div>
                </div>

                {state.authEditorOpen && (
                  <div
                    className="space-y-3 py-3 eri-hairline-t eri-hairline-b"
                    style={{ backgroundColor: 'var(--bg-code)', marginInline: '-20px', paddingInline: '20px' }}
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div
                        className="inline-flex rounded-md p-0.5 text-[12px]"
                        style={{
                          backgroundColor: 'var(--bg-subtle)',
                          border: '1px solid var(--border-subtle)',
                        }}
                      >
                        <button
                          type="button"
                          aria-selected={state.authDraft.type === 'bearer'}
                          onClick={() => props.onChangeAuthDraft({ type: 'bearer' })}
                          className="eri-segment-btn rounded px-2.5 py-0.5 text-[12px]"
                        >
                          Bearer Token
                        </button>
                        <button
                          type="button"
                          aria-selected={state.authDraft.type === 'api_key'}
                          onClick={() =>
                            props.onChangeAuthDraft({
                              type: 'api_key',
                              header:
                                state.authDraft.header ||
                                getWireApiMeta(selectedProvider.wire_api).defaultHeader,
                            })
                          }
                          className="eri-segment-btn rounded px-2.5 py-0.5 text-[12px]"
                        >
                          API Key
                        </button>
                      </div>

                      <button
                        type="button"
                        disabled={isBusy}
                        onClick={() =>
                          props.onChangeAuthDraft({
                            secret: suggestedEnvPlaceholder(selectedProvider),
                          })
                        }
                        className="eri-text-action-accent font-mono text-[11.5px]"
                      >
                        填入 {suggestedEnvPlaceholder(selectedProvider)}
                      </button>
                    </div>

                    <label className="block space-y-1">
                      <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                        {state.authDraft.type === 'bearer' ? 'Bearer Token 或 ${ENV_VAR}' : 'API Key 或 ${ENV_VAR}'}
                      </span>
                      <input
                        type={/^\$\{[A-Za-z0-9_]*\}?$/.test(state.authDraft.secret) ? 'text' : 'password'}
                        autoComplete="new-password"
                        spellCheck={false}
                        value={state.authDraft.secret}
                        disabled={isBusy}
                        onChange={(e) => props.onChangeAuthDraft({ secret: e.target.value })}
                        placeholder={`输入密钥或 ${suggestedEnvPlaceholder(selectedProvider)}`}
                        className="eri-search-input w-full rounded-md px-2.5 py-1.5 font-mono text-[12.5px] focus:outline-none"
                      />
                    </label>

                    {state.authDraft.type === 'api_key' && (
                      <div className="grid grid-cols-2 gap-3">
                        <label className="block space-y-1">
                          <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                            Header 名称（可选）
                          </span>
                          <input
                            type="text"
                            value={state.authDraft.header}
                            disabled={isBusy}
                            onChange={(e) => props.onChangeAuthDraft({ header: e.target.value })}
                            placeholder={getWireApiMeta(selectedProvider.wire_api).defaultHeader || 'x-api-key'}
                            className="eri-search-input w-full rounded-md px-2.5 py-1.5 font-mono text-[12px] focus:outline-none"
                          />
                        </label>
                        <label className="block space-y-1">
                          <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                            值前缀（可选）
                          </span>
                          <input
                            type="text"
                            value={state.authDraft.prefix}
                            disabled={isBusy}
                            onChange={(e) => props.onChangeAuthDraft({ prefix: e.target.value })}
                            placeholder="留空则直接发送密钥"
                            className="eri-search-input w-full rounded-md px-2.5 py-1.5 font-mono text-[12px] focus:outline-none"
                          />
                        </label>
                      </div>
                    )}

                    <div className="flex items-center justify-between gap-2 pt-0.5">
                      <span className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                        凭据以 0600 权限本地落盘；保存成功后立即清空输入，绝不明文回显。
                      </span>
                      <div className="flex shrink-0 items-center gap-2">
                        <button
                          type="button"
                          disabled={isBusy}
                          onClick={props.onCloseAuthEditor}
                          className="eri-pressable rounded-md px-2.5 py-1 text-[12px] hover:bg-[var(--bg-hover)]"
                          style={{ color: 'var(--text-secondary)', border: '1px solid var(--border-default)' }}
                        >
                          取消
                        </button>
                        <button
                          type="button"
                          disabled={isBusy}
                          onClick={props.onSubmitAuth}
                          className="eri-btn-primary rounded-md px-3 py-1 text-[12px] font-medium"
                        >
                          {state.busyAction === 'save-auth' ? '保存中…' : '保存凭据'}
                        </button>
                      </div>
                    </div>
                  </div>
                )}
              </section>

              <section className="space-y-3 pt-3 eri-hairline-t">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div>
                    <h4 className="text-[12.5px] font-medium" style={{ color: 'var(--text-primary)' }}>
                      模型清单 ({selectedProvider.models.length})
                    </h4>
                    <p className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                      通过免费只读 <code className="font-mono">GET /models</code> 发现或手动维护单条模型（兼容含 <code className="font-mono">/</code> 的 Relay ID）。
                    </p>
                  </div>
                  <div className="flex shrink-0 items-center gap-1.5">
                    <button
                      type="button"
                      disabled={isBusy}
                      onClick={() => props.onDiscoverPreview(selectedProvider.provider_id)}
                      className="eri-pressable inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[12px] hover:bg-[var(--bg-hover)]"
                      style={{
                        border: '1px solid var(--border-default)',
                        color: 'var(--text-primary)',
                      }}
                    >
                      <Search size={12} />
                      <span>
                        {state.busyAction === 'discover-preview' ? '探测中…' : '免费发现'}
                      </span>
                    </button>
                    <button
                      type="button"
                      disabled={isBusy}
                      onClick={props.onOpenCreateModel}
                      className="eri-pressable inline-flex h-7 items-center gap-1 rounded-md px-2.5 text-[12px] hover:bg-[var(--bg-hover)]"
                      style={{
                        border: '1px solid var(--border-default)',
                        color: 'var(--text-primary)',
                      }}
                    >
                      <Plus size={12} />
                      <span>手动添加</span>
                    </button>
                  </div>
                </div>

                {activePreview && (
                  <div
                    className="space-y-2.5 py-3 eri-hairline-t eri-hairline-b"
                    style={{ backgroundColor: 'var(--bg-code)', marginInline: '-20px', paddingInline: '20px' }}
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="min-w-0">
                        <div className="text-[12.5px] font-medium" style={{ color: 'var(--text-primary)' }}>
                          免费发现预览 · {activePreview.models.length} 个模型
                        </div>
                        <div className="mt-0.5 truncate font-mono text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                          {activePreview.endpoint_url}
                          {activePreview.used_fallback ? ' · 已自动回退至 /v1/models' : ''}
                        </div>
                      </div>
                      <div className="flex shrink-0 items-center gap-1.5">
                        <button
                          type="button"
                          disabled={isBusy || activePreview.models.length === 0}
                          onClick={() => props.onDiscoverMerge(selectedProvider.provider_id)}
                          className="eri-btn-primary rounded-md px-2.5 py-1 text-[12px] font-medium"
                        >
                          {state.busyAction === 'discover-merge' ? '合并中…' : '合并落盘'}
                        </button>
                        <button
                          type="button"
                          disabled={isBusy}
                          onClick={props.onCloseDiscoveryPreview}
                          className="eri-text-action px-1.5 text-[12px]"
                        >
                          收起预览
                        </button>
                      </div>
                    </div>

                    {activePreview.models.length === 0 ? (
                      <div className="text-[12px]" style={{ color: 'var(--text-muted)' }}>
                        上游端点返回了空模型列表，可尝试手动添加模型。
                      </div>
                    ) : (
                      <div
                        className="max-h-44 divide-y overflow-y-auto"
                        style={{ borderTop: '1px solid var(--border-subtle)' }}
                      >
                        {activePreview.models.map((item) => {
                          const exists = registeredModelIds.has(item.config.id);
                          return (
                            <div
                              key={item.raw_id}
                              className="flex items-center justify-between gap-2 py-1.5 text-[12px]"
                            >
                              <div className="min-w-0">
                                <div className="flex items-center gap-2">
                                  <code className="truncate font-mono" style={{ color: 'var(--text-primary)' }}>
                                    {item.config.id}
                                  </code>
                                  {item.config.display_name && item.config.display_name !== item.config.id && (
                                    <span className="truncate" style={{ color: 'var(--text-secondary)' }}>
                                      {item.config.display_name}
                                    </span>
                                  )}
                                </div>
                                <div className="text-[11px]" style={{ color: 'var(--text-muted)' }}>
                                  {formatModelMeta(item.config)}
                                </div>
                              </div>
                              <span
                                className="shrink-0 text-[11px]"
                                style={{
                                  color: exists ? 'var(--text-muted)' : 'var(--status-success-text)',
                                }}
                              >
                                {exists ? '已存在（合并保留覆写）' : '新增'}
                              </span>
                            </div>
                          );
                        })}
                      </div>
                    )}
                  </div>
                )}

                {modelFormMode !== null && (
                  <div
                    className="space-y-3 py-3 eri-hairline-t eri-hairline-b"
                    style={{ backgroundColor: 'var(--bg-code)', marginInline: '-20px', paddingInline: '20px' }}
                  >
                    <div className="flex items-center justify-between">
                      <h5 className="text-[12.5px] font-medium" style={{ color: 'var(--text-primary)' }}>
                        {modelFormMode === 'create' ? '手动添加模型' : `编辑模型 · ${modelDraft.id}`}
                      </h5>
                      <button
                        type="button"
                        onClick={props.onCancelModelForm}
                        className="eri-text-action text-[12px]"
                      >
                        取消
                      </button>
                    </div>

                    <div className="grid grid-cols-2 gap-3">
                      <label className="block space-y-1">
                        <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                          模型 ID
                        </span>
                        <input
                          type="text"
                          value={modelDraft.id}
                          disabled={modelFormMode === 'edit' || isBusy}
                          onChange={(e) => props.onChangeModelDraft({ id: e.target.value })}
                          placeholder="如 gpt-5 或 anthropic/claude-sonnet-4"
                          className="eri-search-input w-full rounded-md px-2.5 py-1.5 font-mono text-[12px] focus:outline-none"
                        />
                      </label>
                      <label className="block space-y-1">
                        <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                          显示名称（可选）
                        </span>
                        <input
                          type="text"
                          value={modelDraft.display_name}
                          disabled={isBusy}
                          onChange={(e) => props.onChangeModelDraft({ display_name: e.target.value })}
                          placeholder="如 Claude Sonnet 4"
                          className="eri-search-input w-full rounded-md px-2.5 py-1.5 text-[12px] focus:outline-none"
                        />
                      </label>
                    </div>

                    <div className="grid grid-cols-3 gap-3">
                      <label className="block space-y-1">
                        <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                          Context Window
                        </span>
                        <input
                          type="text"
                          inputMode="numeric"
                          value={modelDraft.context_window}
                          disabled={isBusy}
                          onChange={(e) => props.onChangeModelDraft({ context_window: e.target.value })}
                          placeholder="如 200000"
                          className="eri-search-input w-full rounded-md px-2.5 py-1.5 font-mono text-[12px] focus:outline-none"
                        />
                      </label>
                      <label className="block space-y-1">
                        <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                          最大输出 Token
                        </span>
                        <input
                          type="text"
                          inputMode="numeric"
                          value={modelDraft.max_output}
                          disabled={isBusy}
                          onChange={(e) => props.onChangeModelDraft({ max_output: e.target.value })}
                          placeholder="如 64000"
                          className="eri-search-input w-full rounded-md px-2.5 py-1.5 font-mono text-[12px] focus:outline-none"
                        />
                      </label>
                      <label className="block space-y-1">
                        <span className="text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                          默认 Thinking
                        </span>
                        <select
                          value={modelDraft.default_thinking}
                          disabled={isBusy}
                          onChange={(e) =>
                            props.onChangeModelDraft({
                              default_thinking: e.target.value as '' | ThinkingLevel,
                            })
                          }
                          className="eri-search-input w-full rounded-md px-2.5 py-1.5 text-[12px] focus:outline-none"
                        >
                          {THINKING_LEVEL_OPTIONS.map((opt) => (
                            <option key={opt.value || 'none'} value={opt.value}>
                              {opt.label}
                            </option>
                          ))}
                        </select>
                      </label>
                    </div>

                    <div className="flex flex-wrap items-center justify-between gap-3">
                      <div className="flex items-center gap-4 text-[12px]" style={{ color: 'var(--text-secondary)' }}>
                        <label className="inline-flex items-center gap-1.5 cursor-pointer">
                          <input
                            type="checkbox"
                            checked={modelDraft.supports_tools}
                            disabled={isBusy}
                            onChange={(e) => props.onChangeModelDraft({ supports_tools: e.target.checked })}
                          />
                          <span>支持工具调用</span>
                        </label>
                        <label className="inline-flex items-center gap-1.5 cursor-pointer">
                          <input
                            type="checkbox"
                            checked={modelDraft.reasoning}
                            disabled={isBusy}
                            onChange={(e) => props.onChangeModelDraft({ reasoning: e.target.checked })}
                          />
                          <span>支持 Reasoning</span>
                        </label>
                      </div>

                      <div className="flex items-center gap-2">
                        <button
                          type="button"
                          disabled={isBusy}
                          onClick={props.onCancelModelForm}
                          className="eri-pressable rounded-md px-2.5 py-1 text-[12px] hover:bg-[var(--bg-hover)]"
                          style={{ color: 'var(--text-secondary)', border: '1px solid var(--border-default)' }}
                        >
                          取消
                        </button>
                        <button
                          type="button"
                          disabled={isBusy}
                          onClick={props.onSubmitModel}
                          className="eri-btn-primary rounded-md px-3 py-1 text-[12px] font-medium"
                        >
                          {state.busyAction === 'save-model' ? '保存中…' : '保存模型'}
                        </button>
                      </div>
                    </div>
                  </div>
                )}

                {selectedProvider.models.length === 0 ? (
                  <div
                    className="py-5 text-center text-[12.5px] eri-hairline-t"
                    style={{ color: 'var(--text-muted)' }}
                  >
                    该 Provider 尚未注册模型。点击上方「免费发现」从上游拉取，或「手动添加」单条模型。
                  </div>
                ) : (
                  <div
                    className="divide-y"
                    style={{ borderTop: '1px solid var(--border-subtle)' }}
                  >
                    {selectedProvider.models.map((model) => {
                      const ref = modelRef(selectedProvider.provider_id, model.id);
                      const isFav = favoriteSet.has(ref);
                      const deleteKey = ref;
                      return (
                        <div
                          key={model.id}
                          className="flex items-center justify-between gap-3 py-2.5"
                        >
                          <div className="min-w-0 flex items-start gap-2.5">
                            <button
                              type="button"
                              disabled={favoritesDisabled}
                              onClick={() => props.onToggleFavorite(ref)}
                              aria-label={isFav ? `取消收藏 ${ref}` : `收藏置顶 ${ref}`}
                              aria-pressed={isFav}
                              className="eri-pressable-icon mt-0.5 inline-flex h-5 w-5 shrink-0 items-center justify-center rounded hover:bg-[var(--bg-hover)]"
                              style={{
                                color: isFav ? 'var(--status-warning-text)' : 'var(--text-faint)',
                              }}
                            >
                              <Star size={13} fill={isFav ? 'currentColor' : 'none'} />
                            </button>
                            <div className="min-w-0">
                              <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
                                <span
                                  className="text-[13px] font-medium"
                                  style={{ color: 'var(--text-primary)' }}
                                >
                                  {model.display_name || model.id}
                                </span>
                                <code
                                  className="break-all font-mono text-[11.5px]"
                                  style={{ color: 'var(--text-muted)' }}
                                >
                                  {model.id}
                                </code>
                              </div>
                              <div className="mt-0.5 text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                                {formatModelMeta(model)}
                              </div>
                            </div>
                          </div>

                          <div className="flex shrink-0 items-center gap-2 text-[12px]">
                            <button
                              type="button"
                              disabled={isBusy}
                              onClick={() => props.onOpenEditModel(model)}
                              className="eri-text-action"
                            >
                              编辑
                            </button>
                            {confirmDeleteModelKey === deleteKey ? (
                              <span className="inline-flex items-center gap-1.5">
                                <button
                                  type="button"
                                  disabled={isBusy}
                                  onClick={() =>
                                    props.onConfirmDeleteModel(selectedProvider.provider_id, model.id)
                                  }
                                  className="eri-btn-danger-soft rounded px-2 py-0.5 text-[11.5px] font-medium"
                                >
                                  确认删除
                                </button>
                                <button
                                  type="button"
                                  disabled={isBusy}
                                  onClick={() => props.onRequestDeleteModel(null)}
                                  className="eri-text-action text-[11.5px]"
                                >
                                  取消
                                </button>
                              </span>
                            ) : (
                              <button
                                type="button"
                                disabled={isBusy}
                                onClick={() => props.onRequestDeleteModel(deleteKey)}
                                className="eri-text-action"
                                style={{ color: 'var(--status-danger-text)' }}
                              >
                                删除
                              </button>
                            )}
                          </div>
                        </div>
                      );
                    })}
                  </div>
                )}
              </section>
            </div>
          )}
        </div>
      )}

      {orphanedCredentials.length > 0 && (
        <section className="space-y-2 pt-3 eri-hairline-t">
          <div>
            <div className="flex items-center gap-1.5 text-[12.5px] font-medium" style={{ color: 'var(--text-primary)' }}>
              <KeyRound size={13} />
              <span>未关联的孤立凭据（{orphanedCredentials.length}）</span>
            </div>
            <p className="mt-0.5 text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
              以下凭据保存在 <code className="font-mono">auth.json</code> 中，但对应 Provider 已不存在；若重新创建同名 Provider 将自动继承旧凭据。
            </p>
          </div>
          <div
            className="divide-y"
            style={{
              borderTop: '1px solid var(--border-subtle)',
              borderBottom: '1px solid var(--border-subtle)',
            }}
          >
            {orphanedCredentials.map((cred) => {
              const badge = formatCredentialBadge(cred);
              return (
                <div
                  key={cred.provider}
                  className="flex items-center justify-between gap-3 py-2 text-[12px]"
                >
                  <div className="min-w-0 flex flex-wrap items-center gap-x-2 gap-y-0.5">
                    <code className="font-mono text-[12px] font-medium" style={{ color: 'var(--text-primary)' }}>
                      {cred.provider}
                    </code>
                    <span className="font-mono text-[11.5px]" style={{ color: toneColor(badge.tone) }}>
                      {cred.configured ? `已就绪 · ${cred.masked_value ?? '****'}` : '环境变量未生效'}
                    </span>
                    <span className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
                      {cred.type === 'bearer'
                        ? 'Bearer'
                        : `API Key${cred.header ? ` (${cred.header})` : ''}`}
                    </span>
                  </div>
                  <div className="flex shrink-0 items-center gap-2">
                    {confirmDeleteAuthProviderId === cred.provider ? (
                      <span className="inline-flex items-center gap-1.5">
                        <button
                          type="button"
                          disabled={isBusy}
                          onClick={() => props.onConfirmDeleteAuth(cred.provider)}
                          className="eri-btn-danger-soft rounded px-2 py-0.5 text-[11.5px] font-medium"
                        >
                          确认清除
                        </button>
                        <button
                          type="button"
                          disabled={isBusy}
                          onClick={() => props.onRequestDeleteAuth(null)}
                          className="eri-text-action text-[11.5px]"
                        >
                          取消
                        </button>
                      </span>
                    ) : (
                      <button
                        type="button"
                        disabled={isBusy}
                        onClick={() => props.onRequestDeleteAuth(cred.provider)}
                        className="eri-text-action"
                        style={{ color: 'var(--status-danger-text)' }}
                      >
                        清除凭据
                      </button>
                    )}
                  </div>
                </div>
              );
            })}
          </div>
        </section>
      )}
    </div>
  );
}

export function ModelsSettingsTab({
  open,
  apiClient,
  onModelsChanged,
  notify,
}: ModelsSettingsTabProps) {
  const callbacksRef = useRef({ onModelsChanged, notify });
  callbacksRef.current = { onModelsChanged, notify };

  const controllerRef = useRef<SettingsController | null>(null);
  if (!controllerRef.current) {
    controllerRef.current = createSettingsController({
      apiClient,
      onModelsChanged: () => callbacksRef.current.onModelsChanged?.(),
      notify: (msg) => callbacksRef.current.notify?.(msg),
    });
  }
  const controller = controllerRef.current;

  const state = useSyncExternalStore(
    controller.subscribe,
    controller.getState,
    controller.getState,
  );

  const [providerFormMode, setProviderFormMode] = useState<'create' | 'edit' | null>(null);
  const [providerDraft, setProviderDraft] = useState<ProviderFormDraft>(createEmptyProviderDraft);
  const [modelFormMode, setModelFormMode] = useState<'create' | 'edit' | null>(null);
  const [modelDraft, setModelDraft] = useState<ModelFormDraft>(createEmptyModelDraft);
  const [confirmDeleteProviderId, setConfirmDeleteProviderId] = useState<string | null>(null);
  const [confirmDeleteAuthProviderId, setConfirmDeleteAuthProviderId] = useState<string | null>(null);
  const [confirmDeleteModelKey, setConfirmDeleteModelKey] = useState<string | null>(null);
  const prevSelectedProviderIdRef = useRef<string | null>(state.selectedProviderId);

  useEffect(() => {
    if (prevSelectedProviderIdRef.current !== state.selectedProviderId) {
      prevSelectedProviderIdRef.current = state.selectedProviderId;
      setModelFormMode(null);
      setModelDraft(createEmptyModelDraft());
      setProviderFormMode((mode) => (mode === 'edit' ? null : mode));
      setConfirmDeleteProviderId(null);
      setConfirmDeleteAuthProviderId(null);
      setConfirmDeleteModelKey(null);
    }
  }, [state.selectedProviderId]);

  useEffect(() => {
    if (open) {
      void controller.load();
    } else {
      controller.clearSecretMemory();
      setProviderFormMode(null);
      setModelFormMode(null);
      setConfirmDeleteProviderId(null);
      setConfirmDeleteAuthProviderId(null);
      setConfirmDeleteModelKey(null);
    }
    return () => {
      controller.clearSecretMemory();
    };
  }, [open, controller]);

  const handlers = useMemo(
    () => ({
      onRefresh: () => {
        void controller.load();
      },
      onDismissFeedback: () => controller.clearFeedback(),
      onSelectProvider: (providerId: string) => {
        controller.selectProvider(providerId);
        setProviderFormMode(null);
        setModelFormMode(null);
        setConfirmDeleteProviderId(null);
        setConfirmDeleteAuthProviderId(null);
        setConfirmDeleteModelKey(null);
      },
      onOpenCreateProvider: (template?: ProviderTemplate) => {
        controller.clearFeedback();
        controller.closeAuthEditor();
        setModelFormMode(null);
        setConfirmDeleteProviderId(null);
        setProviderFormMode('create');
        setProviderDraft(
          template
            ? {
                provider_id: template.provider_id,
                name: template.name,
                wire_api: template.wire_api,
                base_url: template.base_url,
              }
            : createEmptyProviderDraft(),
        );
      },
      onOpenEditProvider: (provider: Provider) => {
        controller.clearFeedback();
        setModelFormMode(null);
        setConfirmDeleteProviderId(null);
        setProviderFormMode('edit');
        setProviderDraft(createProviderDraftFromProvider(provider));
      },
      onCancelProviderForm: () => {
        setProviderFormMode(null);
        controller.clearFeedback();
      },
      onChangeProviderDraft: (patch: Partial<ProviderFormDraft>) => {
        setProviderDraft((prev) => ({ ...prev, ...patch }));
      },
      onApplyTemplate: (template: ProviderTemplate) => {
        setProviderDraft({
          provider_id: template.provider_id,
          name: template.name,
          wire_api: template.wire_api,
          base_url: template.base_url,
        });
      },
      onOpenAuthEditor: () => {
        setConfirmDeleteAuthProviderId(null);
        controller.openAuthEditor();
      },
      onCloseAuthEditor: () => controller.closeAuthEditor(),
      onChangeAuthDraft: (patch: Partial<AuthFormDraft>) => controller.updateAuthDraft(patch),
      onRequestDeleteProvider: (providerId: string | null) => setConfirmDeleteProviderId(providerId),
      onRequestDeleteAuth: (providerId: string | null) => setConfirmDeleteAuthProviderId(providerId),
      onRequestDeleteModel: (key: string | null) => setConfirmDeleteModelKey(key),
      onDiscoverPreview: (providerId: string) => {
        void controller.discoverModels(providerId, false);
      },
      onDiscoverMerge: (providerId: string) => {
        void controller.discoverModels(providerId, true);
      },
      onCloseDiscoveryPreview: () => controller.clearDiscoveryPreview(),
      onOpenCreateModel: () => {
        controller.clearFeedback();
        setProviderFormMode(null);
        setConfirmDeleteModelKey(null);
        setModelFormMode('create');
        setModelDraft(createEmptyModelDraft());
      },
      onOpenEditModel: (model: ModelConfig) => {
        controller.clearFeedback();
        setProviderFormMode(null);
        setConfirmDeleteModelKey(null);
        setModelFormMode('edit');
        setModelDraft(createModelDraftFromConfig(model));
      },
      onCancelModelForm: () => {
        setModelFormMode(null);
        controller.clearFeedback();
      },
      onChangeModelDraft: (patch: Partial<ModelFormDraft>) => {
        setModelDraft((prev) => ({ ...prev, ...patch }));
      },
      onToggleFavorite: (ref: string) => {
        void controller.toggleFavorite(ref);
      },
      onMoveFavorite: (ref: string, direction: 'up' | 'down') => {
        void controller.moveFavorite(ref, direction);
      },
    }),
    [controller],
  );

  const handleSubmitProvider = async () => {
    if (!providerFormMode) return;
    const ok = await controller.saveProvider(providerDraft, providerFormMode);
    if (ok) {
      setProviderFormMode(null);
    }
  };

  const handleConfirmDeleteProvider = async (providerId: string) => {
    const ok = await controller.deleteProvider(providerId);
    if (ok) {
      setConfirmDeleteProviderId(null);
      setProviderFormMode(null);
      setModelFormMode(null);
    }
  };

  const handleSubmitAuth = async () => {
    if (!state.selectedProviderId) return;
    await controller.saveAuth(state.selectedProviderId);
  };

  const handleConfirmDeleteAuth = async (providerId: string) => {
    const ok = await controller.deleteAuth(providerId);
    if (ok) {
      setConfirmDeleteAuthProviderId(null);
    }
  };

  const handleSubmitModel = async () => {
    if (!state.selectedProviderId || !modelFormMode) return;
    const ok = await controller.saveModel(state.selectedProviderId, modelDraft, modelFormMode);
    if (ok) {
      setModelFormMode(null);
    }
  };

  const handleConfirmDeleteModel = async (providerId: string, modelId: string) => {
    const ok = await controller.deleteModel(providerId, modelId);
    if (ok) {
      setConfirmDeleteModelKey(null);
    }
  };

  return (
    <ModelsSettingsView
      state={state}
      providerFormMode={providerFormMode}
      providerDraft={providerDraft}
      modelFormMode={modelFormMode}
      modelDraft={modelDraft}
      confirmDeleteProviderId={confirmDeleteProviderId}
      confirmDeleteAuthProviderId={confirmDeleteAuthProviderId}
      confirmDeleteModelKey={confirmDeleteModelKey}
      {...handlers}
      onSubmitProvider={() => void handleSubmitProvider()}
      onConfirmDeleteProvider={(id) => void handleConfirmDeleteProvider(id)}
      onSubmitAuth={() => void handleSubmitAuth()}
      onConfirmDeleteAuth={(id) => void handleConfirmDeleteAuth(id)}
      onSubmitModel={() => void handleSubmitModel()}
      onConfirmDeleteModel={(pid, mid) => void handleConfirmDeleteModel(pid, mid)}
    />
  );
}
