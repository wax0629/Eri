import { useEffect, useState } from 'react';
import { ChevronDown, RefreshCw, Trash2, X } from 'lucide-react';
import type { AuthCredentialView, Provider, WireAPI } from '../../api/types';
import { WIRE_API_OPTIONS, getWireApiMeta } from './constants';
import type { ConnectionFormDraft, SettingsBusyAction } from './controller';
import type { SettingsErrorInfo } from './errors';

export interface ProviderConnectionFormProps {
  isCreating: boolean;
  provider: Provider | null;
  auth?: AuthCredentialView;
  draft: ConnectionFormDraft;
  busyAction: SettingsBusyAction;
  error: SettingsErrorInfo | null;
  notice: string | null;
  confirmDeleteProvider: boolean;
  confirmDeleteAuth: boolean;
  onChangeDraft: (patch: Partial<ConnectionFormDraft>) => void;
  onSubmit: () => void;
  onDismissFeedback: () => void;
  onRequestDeleteProvider: (open: boolean) => void;
  onConfirmDeleteProvider: () => void;
  onRequestDeleteAuth: (open: boolean) => void;
  onConfirmDeleteAuth: () => void;
}

function formatMaskedAuth(auth: AuthCredentialView): {
  text: string;
  tone: 'success' | 'warning';
} {
  const envSuffix =
    auth.env_vars && auth.env_vars.length > 0
      ? ` (${auth.env_vars.map((v) => `\${${v}}`).join(', ')})`
      : '';

  if (auth.configured) {
    return {
      text: `已保存 · ${auth.masked_value ?? '****'}${envSuffix}`,
      tone: 'success',
    };
  }
  if (auth.env_vars && auth.env_vars.length > 0) {
    return {
      text: `环境变量未生效 · ${auth.env_vars.map((v) => `\${${v}}`).join(', ')}`,
      tone: 'warning',
    };
  }
  return { text: '凭据未就绪', tone: 'warning' };
}

export function ProviderConnectionForm({
  isCreating,
  provider,
  auth,
  draft,
  busyAction,
  error,
  notice,
  confirmDeleteProvider,
  confirmDeleteAuth,
  onChangeDraft,
  onSubmit,
  onDismissFeedback,
  onRequestDeleteProvider,
  onConfirmDeleteProvider,
  onRequestDeleteAuth,
  onConfirmDeleteAuth,
}: ProviderConnectionFormProps) {
  const [detailExpanded, setDetailExpanded] = useState(false);

  useEffect(() => {
    setDetailExpanded(false);
  }, [error]);

  const isBusy = busyAction !== null;
  const isSubmitting = busyAction === 'save-provider' || busyAction === 'discover';
  const wireMeta = getWireApiMeta(draft.wire_api);
  const authBadge = auth ? formatMaskedAuth(auth) : null;
  const showSecretAsText = /^\$\{[A-Za-z0-9_]*\}?$/.test(draft.secret);

  const submitLabel =
    busyAction === 'save-provider'
      ? '保存配置中…'
      : busyAction === 'discover'
        ? '获取模型中…'
        : '保存并获取模型';

  return (
    <section className="space-y-3.5">
      <div className="flex items-center justify-between gap-3">
        <h3
          className="truncate text-[14px] font-medium tracking-[-0.01em]"
          style={{ color: 'var(--text-primary)' }}
        >
          {isCreating ? '添加 API 服务' : provider?.name || provider?.provider_id || '模型服务'}
        </h3>

        {!isCreating && provider && (
          <div className="flex shrink-0 items-center gap-1.5">
            {confirmDeleteProvider ? (
              <span className="inline-flex items-center gap-1.5 text-[12px]">
                <button
                  type="button"
                  disabled={isBusy}
                  onClick={onConfirmDeleteProvider}
                  className="eri-btn-danger-soft rounded px-2 py-0.5 text-[11.5px] font-medium"
                >
                  确认删除
                </button>
                <button
                  type="button"
                  disabled={isBusy}
                  onClick={() => onRequestDeleteProvider(false)}
                  className="eri-text-action text-[11.5px]"
                >
                  取消
                </button>
              </span>
            ) : (
              <button
                type="button"
                disabled={isBusy}
                onClick={() => onRequestDeleteProvider(true)}
                className="eri-text-action inline-flex items-center gap-1 text-[12px]"
                style={{ color: 'var(--status-danger-text)' }}
              >
                <Trash2 size={12} />
                <span>删除服务</span>
              </button>
            )}
          </div>
        )}
      </div>

      {error && (
        <div
          role="alert"
          className="rounded-md px-3 py-2 text-[12.5px]"
          style={{
            backgroundColor: 'var(--status-danger-bg)',
            border: '1px solid var(--status-danger-border)',
            color: 'var(--status-danger-text)',
          }}
        >
          <div className="flex items-start justify-between gap-2">
            <span className="min-w-0 break-words leading-relaxed">{error.summary}</span>
            <button
              type="button"
              onClick={() => {
                setDetailExpanded(false);
                onDismissFeedback();
              }}
              className="eri-pressable-icon inline-flex h-5 w-5 shrink-0 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
              aria-label="关闭提示"
            >
              <X size={14} />
            </button>
          </div>
          {error.detail && (
            <div className="mt-1.5">
              <button
                type="button"
                onClick={() => setDetailExpanded((prev) => !prev)}
                aria-expanded={detailExpanded}
                className="inline-flex items-center gap-1 text-[11.5px] opacity-85 hover:opacity-100"
              >
                <span>{detailExpanded ? '收起详情' : '查看详情'}</span>
                <ChevronDown
                  size={12}
                  className={detailExpanded ? 'eri-chevron rotate-180' : 'eri-chevron'}
                />
              </button>
              {detailExpanded && (
                <pre
                  className="eri-disclosure-enter mt-1.5 whitespace-pre-wrap break-all rounded px-2 py-1.5 font-mono text-[11px] leading-snug"
                  style={{
                    backgroundColor: 'var(--bg-canvas)',
                    color: 'var(--text-secondary)',
                    border: '1px solid var(--border-subtle)',
                  }}
                >
                  {error.detail}
                </pre>
              )}
            </div>
          )}
        </div>
      )}

      {notice && !error && (
        <div
          role="status"
          className="flex items-start justify-between gap-2 rounded-md px-3 py-2 text-[12.5px]"
          style={{
            backgroundColor: 'var(--status-success-bg)',
            border: '1px solid var(--status-success-border)',
            color: 'var(--status-success-text)',
          }}
        >
          <span className="min-w-0 break-words">{notice}</span>
          <button
            type="button"
            onClick={onDismissFeedback}
            className="eri-pressable-icon inline-flex h-5 w-5 shrink-0 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
            aria-label="关闭提示"
          >
            <X size={14} />
          </button>
        </div>
      )}

      <form
        onSubmit={(e) => {
          e.preventDefault();
          onSubmit();
        }}
        className="space-y-3"
      >
        <label className="block space-y-1">
          <span className="text-[12px] font-medium" style={{ color: 'var(--text-secondary)' }}>
            名称
          </span>
          <input
            type="text"
            value={draft.name}
            disabled={isBusy}
            onChange={(e) => onChangeDraft({ name: e.target.value })}
            placeholder="如 OpenAI、DeepSeek 或本地 Ollama"
            className="eri-search-input h-8 w-full rounded-md px-2.5 text-[12.5px] focus:outline-none"
          />
        </label>

        <div className="space-y-1">
          <span className="block text-[12px] font-medium" style={{ color: 'var(--text-secondary)' }}>
            协议
          </span>
          <div
            role="radiogroup"
            aria-label="协议"
            className="grid grid-cols-2 gap-1.5"
          >
            {WIRE_API_OPTIONS.map((opt) => {
              const selected = draft.wire_api === opt.value;
              return (
                <button
                  key={opt.value}
                  type="button"
                  role="radio"
                  aria-checked={selected}
                  disabled={isBusy}
                  onClick={() => onChangeDraft({ wire_api: opt.value as WireAPI })}
                  className="eri-pressable flex h-8 items-center justify-between rounded-md px-2.5 text-left text-[12px] hover:bg-[var(--bg-hover)]"
                  style={{
                    backgroundColor: selected ? 'var(--bg-active)' : 'var(--bg-input)',
                    border: `1px solid ${selected ? 'var(--border-strong)' : 'var(--border-subtle)'}`,
                    color: selected ? 'var(--text-primary)' : 'var(--text-secondary)',
                    fontWeight: selected ? 500 : 400,
                  }}
                >
                  <span className="truncate">{opt.label}</span>
                  <span
                    className="h-1.5 w-1.5 shrink-0 rounded-full"
                    style={{
                      backgroundColor: selected ? 'var(--accent-primary)' : 'transparent',
                    }}
                    aria-hidden="true"
                  />
                </button>
              );
            })}
          </div>
        </div>

        <label className="block space-y-1">
          <span className="text-[12px] font-medium" style={{ color: 'var(--text-secondary)' }}>
            URL
          </span>
          <input
            type="url"
            value={draft.base_url}
            disabled={isBusy}
            onChange={(e) => onChangeDraft({ base_url: e.target.value })}
            placeholder={wireMeta.defaultBaseUrl}
            className="eri-search-input h-8 w-full rounded-md px-2.5 font-mono text-[12px] focus:outline-none"
          />
        </label>

        <div className="space-y-1">
          <div className="flex items-center justify-between gap-2">
            <label
              htmlFor="eri-provider-key-input"
              className="text-[12px] font-medium"
              style={{ color: 'var(--text-secondary)' }}
            >
              Key
            </label>

            {!isCreating && auth && authBadge && (
              <div className="flex min-w-0 items-center gap-2 text-[11.5px]">
                <span
                  className="truncate font-mono"
                  style={{
                    color:
                      authBadge.tone === 'success'
                        ? 'var(--status-success-text)'
                        : 'var(--status-warning-text)',
                  }}
                >
                  {authBadge.text}
                </span>
                {confirmDeleteAuth ? (
                  <span className="inline-flex shrink-0 items-center gap-1.5">
                    <button
                      type="button"
                      disabled={isBusy}
                      onClick={onConfirmDeleteAuth}
                      className="eri-btn-danger-soft rounded px-1.5 py-0.5 text-[11px] font-medium"
                    >
                      确认清除
                    </button>
                    <button
                      type="button"
                      disabled={isBusy}
                      onClick={() => onRequestDeleteAuth(false)}
                      className="eri-text-action text-[11px]"
                    >
                      取消
                    </button>
                  </span>
                ) : (
                  <button
                    type="button"
                    disabled={isBusy}
                    onClick={() => onRequestDeleteAuth(true)}
                    className="eri-text-action shrink-0 text-[11.5px]"
                  >
                    清除
                  </button>
                )}
              </div>
            )}
          </div>

          <input
            id="eri-provider-key-input"
            type={showSecretAsText ? 'text' : 'password'}
            autoComplete="new-password"
            spellCheck={false}
            value={draft.secret}
            disabled={isBusy}
            onChange={(e) => onChangeDraft({ secret: e.target.value })}
            placeholder={
              !isCreating && auth
                ? '留空保留当前 Key，输入新值可更换'
                : `API Key 或 ${wireMeta.defaultEnvVar}（本地服务可留空）`
            }
            className="eri-search-input h-8 w-full rounded-md px-2.5 font-mono text-[12px] focus:outline-none"
          />
        </div>

        <div className="flex items-center justify-between gap-3 pt-1">
          <span className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
            支持明文或 <code className="font-mono">${'{ENV_VAR}'}</code>，本地免鉴权可留空
          </span>
          <button
            type="submit"
            disabled={isBusy}
            className="eri-btn-primary inline-flex h-8 shrink-0 items-center gap-1.5 rounded-md px-3.5 text-[12.5px] font-medium"
          >
            {isSubmitting && <RefreshCw size={12} className="eri-run-ring" />}
            <span>{submitLabel}</span>
          </button>
        </div>
      </form>
    </section>
  );
}
