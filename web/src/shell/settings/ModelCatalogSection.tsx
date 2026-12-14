import { ChevronDown, Search, X } from 'lucide-react';
import type { ModelConfig } from '../../api/types';
import { formatTokenCount } from './constants';
import {
  modelSupportsImage,
  type ModelFormDraft,
  type ModelListEntry,
  type SettingsBusyAction,
} from './controller';
import { ModelInlineEditor } from './ModelInlineEditor';

export interface ModelCatalogSectionProps {
  isCreating: boolean;
  entries: ModelListEntry[];
  searchQuery: string;
  expandedModelId: string | null;
  modelDraft: ModelFormDraft | null;
  modelFormError?: string | null;
  busyAction: SettingsBusyAction;
  busyModelId: string | null;
  onSearchChange: (query: string) => void;
  onToggleModel: (entry: ModelListEntry) => void;
  onToggleExpand: (model: ModelConfig) => void;
  onChangeModelDraft: (patch: Partial<ModelFormDraft>) => void;
  onSaveModel: () => void;
  onCancelModelEdit: () => void;
}

function formatCompactMeta(model: ModelConfig): string {
  const parts: string[] = [];
  const ctx = formatTokenCount(model.context_window);
  const maxOut = formatTokenCount(model.max_output);
  if (ctx) parts.push(`${ctx} 上下文`);
  if (maxOut) parts.push(`输出 ${maxOut}`);
  if (model.supports_tools) parts.push('工具');
  if (model.reasoning) {
    parts.push(model.default_thinking ? `推理·${model.default_thinking}` : '推理');
  }
  if (modelSupportsImage(model)) parts.push('图片');
  return parts.join(' · ');
}

export function ModelCatalogSection({
  isCreating,
  entries,
  searchQuery,
  expandedModelId,
  modelDraft,
  modelFormError = null,
  busyAction,
  busyModelId,
  onSearchChange,
  onToggleModel,
  onToggleExpand,
  onChangeModelDraft,
  onSaveModel,
  onCancelModelEdit,
}: ModelCatalogSectionProps) {
  const isBusy = busyAction !== null;
  const enabledCount = entries.filter((entry) => entry.enabled).length;
  const normalizedQuery = searchQuery.trim().toLowerCase();
  const filteredEntries = normalizedQuery
    ? entries.filter((entry) => {
        const idMatch = entry.id.toLowerCase().includes(normalizedQuery);
        const nameMatch = (entry.config.display_name ?? '').toLowerCase().includes(normalizedQuery);
        return idMatch || nameMatch;
      })
    : entries;

  return (
    <section className="mt-5 pt-4 eri-hairline-t">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-baseline gap-2">
          <h4 className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
            可用模型
          </h4>
          {!isCreating && entries.length > 0 && (
            <span className="tabular-nums text-[11.5px]" style={{ color: 'var(--text-muted)' }}>
              已启用 {enabledCount} / {entries.length}
            </span>
          )}
        </div>

        {!isCreating && entries.length > 0 && (
          <div className="relative w-[196px]">
            <Search
              size={12}
              className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2"
              style={{ color: 'var(--text-muted)' }}
            />
            <input
              type="text"
              value={searchQuery}
              onChange={(e) => onSearchChange(e.target.value)}
              placeholder="搜索模型…"
              aria-label="搜索模型"
              className="eri-search-input h-7 w-full rounded-md pl-7 pr-7 text-[12px] focus:outline-none"
            />
            {searchQuery && (
              <button
                type="button"
                onClick={() => onSearchChange('')}
                aria-label="清空搜索"
                className="eri-pressable-icon absolute right-0.5 top-1/2 inline-flex h-6 w-6 -translate-y-1/2 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]"
                style={{ color: 'var(--text-muted)' }}
              >
                <X size={12} />
              </button>
            )}
          </div>
        )}
      </div>

      {isCreating ? (
        <p className="mt-2.5 text-[12px]" style={{ color: 'var(--text-muted)' }}>
          填写上方信息并点击「保存并获取模型」，即可在此直接勾选需要启用的模型。
        </p>
      ) : entries.length === 0 ? (
        <p className="mt-2.5 text-[12px]" style={{ color: 'var(--text-muted)' }}>
          尚未获取或启用模型。点击上方「保存并获取模型」拉取当前服务的可用列表。
        </p>
      ) : filteredEntries.length === 0 ? (
        <p className="mt-2.5 text-[12px]" style={{ color: 'var(--text-muted)' }}>
          没有匹配「{searchQuery.trim()}」的模型。
        </p>
      ) : (
        <div
          className="mt-2.5 divide-y"
          style={{
            borderTop: '1px solid var(--border-subtle)',
            borderBottom: '1px solid var(--border-subtle)',
          }}
        >
          {filteredEntries.map((entry) => {
            const isExpanded = entry.enabled && expandedModelId === entry.id;
            const rowBusy = isBusy && busyModelId === entry.id;
            const metaText = formatCompactMeta(entry.config);
            const hasDistinctDisplayName =
              Boolean(entry.config.display_name) && entry.config.display_name !== entry.id;

            return (
              <div key={entry.id}>
                <div
                  data-selected={isExpanded ? 'soft' : undefined}
                  className="group eri-selectable-row flex items-center gap-2.5 px-1.5 py-2"
                >
                  <input
                    type="checkbox"
                    checked={entry.enabled}
                    disabled={isBusy}
                    onChange={() => onToggleModel(entry)}
                    aria-label={entry.enabled ? `取消启用 ${entry.id}` : `启用 ${entry.id}`}
                    className="h-3.5 w-3.5 shrink-0 cursor-pointer accent-[var(--btn-primary-bg)]"
                  />

                  {entry.enabled ? (
                    <button
                      type="button"
                      disabled={rowBusy}
                      onClick={() => onToggleExpand(entry.config)}
                      aria-expanded={isExpanded}
                      className="flex min-w-0 flex-1 items-center justify-between gap-2 text-left"
                    >
                      <div className="min-w-0">
                        <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
                          <span
                            className="truncate text-[12.5px] font-medium"
                            style={{ color: 'var(--text-primary)' }}
                          >
                            {entry.config.display_name || entry.id}
                          </span>
                          {hasDistinctDisplayName && (
                            <code
                              className={
                                isExpanded
                                  ? 'truncate font-mono text-[11px] text-[var(--text-secondary)]'
                                  : 'truncate font-mono text-[11px] text-[var(--text-muted)] group-hover:text-[var(--text-secondary)]'
                              }
                            >
                              {entry.id}
                            </code>
                          )}
                        </div>
                        {metaText && (
                          <div
                            className={
                              isExpanded
                                ? 'mt-0.5 truncate text-[11px] text-[var(--text-secondary)]'
                                : 'mt-0.5 truncate text-[11px] text-[var(--text-muted)] group-hover:text-[var(--text-secondary)]'
                            }
                          >
                            {metaText}
                          </div>
                        )}
                      </div>
                      <ChevronDown
                        size={14}
                        className={
                          isExpanded
                            ? 'eri-chevron shrink-0 rotate-180'
                            : 'eri-chevron shrink-0'
                        }
                        style={{ color: 'var(--text-muted)' }}
                      />
                    </button>
                  ) : (
                    <button
                      type="button"
                      disabled={isBusy}
                      onClick={() => onToggleModel(entry)}
                      className="flex min-w-0 flex-1 items-center justify-between gap-2 text-left"
                    >
                      <div className="min-w-0">
                        <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
                          <span
                            className="truncate text-[12.5px]"
                            style={{ color: 'var(--text-secondary)' }}
                          >
                            {entry.config.display_name || entry.id}
                          </span>
                          {hasDistinctDisplayName && (
                            <code className="truncate font-mono text-[11px] text-[var(--text-muted)] group-hover:text-[var(--text-secondary)]">
                              {entry.id}
                            </code>
                          )}
                        </div>
                        {metaText && (
                          <div className="mt-0.5 truncate text-[11px] text-[var(--text-muted)] group-hover:text-[var(--text-secondary)]">
                            {metaText}
                          </div>
                        )}
                      </div>
                    </button>
                  )}
                </div>

                {isExpanded && modelDraft && (
                  <ModelInlineEditor
                    draft={modelDraft}
                    saving={busyAction === 'save-model' && busyModelId === entry.id}
                    disabled={isBusy && busyAction !== 'save-model'}
                    error={modelFormError}
                    onChange={onChangeModelDraft}
                    onSave={onSaveModel}
                    onCancel={onCancelModelEdit}
                  />
                )}
              </div>
            );
          })}
        </div>
      )}
    </section>
  );
}
