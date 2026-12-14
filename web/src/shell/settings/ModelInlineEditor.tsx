import { useState } from 'react';
import { ChevronRight } from 'lucide-react';
import type { ThinkingLevel } from '../../api/types';
import { THINKING_LEVEL_OPTIONS, THINKING_MAP_TIERS } from './constants';
import {
  createDefaultReasoningThinkingMapDraft,
  hasActiveThinkingTier,
  type ModelFormDraft,
} from './controller';

export interface ModelInlineEditorProps {
  draft: ModelFormDraft;
  saving: boolean;
  disabled?: boolean;
  error?: string | null;
  defaultThinkingMapOpen?: boolean;
  onChange: (patch: Partial<ModelFormDraft>) => void;
  onSave: () => void;
  onCancel: () => void;
}

export function ModelInlineEditor({
  draft,
  saving,
  disabled = false,
  error = null,
  defaultThinkingMapOpen = false,
  onChange,
  onSave,
  onCancel,
}: ModelInlineEditorProps) {
  const [thinkingMapOpen, setThinkingMapOpen] = useState(defaultThinkingMapOpen);
  const locked = saving || disabled;

  const activeTierCount = THINKING_MAP_TIERS.filter(
    (tier) => tier.level !== 'off' && draft.thinking_level_map[tier.level].trim().length > 0,
  ).length;

  const sourceLabel = draft.thinking_map_dirty
    ? '已修改 · 保存后锁定'
    : draft.thinking_map_source === 'user'
      ? '手动锁定'
      : '自动推断';

  const handleToggleReasoning = (checked: boolean) => {
    if (checked && !hasActiveThinkingTier(draft.thinking_level_map)) {
      onChange({
        reasoning: true,
        default_thinking: draft.default_thinking || 'medium',
        thinking_level_map: createDefaultReasoningThinkingMapDraft(),
        thinking_map_dirty: true,
      });
      return;
    }
    onChange({ reasoning: checked });
  };

  const handleThinkingTierChange = (level: ThinkingLevel, value: string) => {
    onChange({
      thinking_level_map: {
        ...draft.thinking_level_map,
        [level]: value,
      },
      thinking_map_dirty: true,
    });
  };

  return (
    <div
      className="eri-disclosure-enter space-y-3 px-3 py-3 eri-hairline-t"
      style={{ backgroundColor: 'var(--bg-code)' }}
    >
      <label className="block space-y-1">
        <span className="text-[11.5px]" style={{ color: 'var(--text-secondary)' }}>
          显示名称（可选）
        </span>
        <input
          type="text"
          value={draft.display_name}
          disabled={locked}
          onChange={(e) => onChange({ display_name: e.target.value })}
          placeholder={draft.id}
          className="eri-search-input h-7 w-full rounded-md px-2 text-[12px] focus:outline-none"
        />
      </label>

      <div className="grid grid-cols-2 gap-2.5">
        <label className="block space-y-1">
          <span className="text-[11.5px]" style={{ color: 'var(--text-secondary)' }}>
            上下文窗口
          </span>
          <input
            type="text"
            inputMode="numeric"
            value={draft.context_window}
            disabled={locked}
            onChange={(e) => onChange({ context_window: e.target.value })}
            placeholder="如 200000"
            className="eri-search-input h-7 w-full rounded-md px-2 font-mono text-[12px] focus:outline-none"
          />
        </label>
        <label className="block space-y-1">
          <span className="text-[11.5px]" style={{ color: 'var(--text-secondary)' }}>
            最大输出
          </span>
          <input
            type="text"
            inputMode="numeric"
            value={draft.max_output}
            disabled={locked}
            onChange={(e) => onChange({ max_output: e.target.value })}
            placeholder="如 64000"
            className="eri-search-input h-7 w-full rounded-md px-2 font-mono text-[12px] focus:outline-none"
          />
        </label>
      </div>

      <div
        className="flex flex-wrap items-center gap-x-4 gap-y-2 text-[12px]"
        style={{ color: 'var(--text-secondary)' }}
      >
        <label className="inline-flex cursor-pointer items-center gap-1.5">
          <input
            type="checkbox"
            checked={draft.supports_tools}
            disabled={locked}
            onChange={(e) => onChange({ supports_tools: e.target.checked })}
            className="h-3.5 w-3.5 cursor-pointer accent-[var(--btn-primary-bg)]"
          />
          <span>工具调用</span>
        </label>
        <label className="inline-flex cursor-pointer items-center gap-1.5">
          <input
            type="checkbox"
            checked={draft.reasoning}
            disabled={locked}
            onChange={(e) => handleToggleReasoning(e.target.checked)}
            className="h-3.5 w-3.5 cursor-pointer accent-[var(--btn-primary-bg)]"
          />
          <span>推理思考</span>
        </label>
        <label className="inline-flex cursor-pointer items-center gap-1.5">
          <input
            type="checkbox"
            checked={draft.supports_image}
            disabled={locked}
            onChange={(e) => onChange({ supports_image: e.target.checked })}
            className="h-3.5 w-3.5 cursor-pointer accent-[var(--btn-primary-bg)]"
          />
          <span>图片输入</span>
        </label>
      </div>

      {draft.reasoning && (
        <div className="space-y-2.5">
          <label className="block space-y-1">
            <span className="text-[11.5px]" style={{ color: 'var(--text-secondary)' }}>
              默认思考档位
            </span>
            <select
              value={draft.default_thinking}
              disabled={locked}
              onChange={(e) =>
                onChange({ default_thinking: e.target.value as '' | ThinkingLevel })
              }
              className="eri-search-input h-7 w-full rounded-md px-2 text-[12px] focus:outline-none"
            >
              {THINKING_LEVEL_OPTIONS.map((opt) => {
                const unmapped =
                  opt.value !== '' &&
                  opt.value !== 'off' &&
                  draft.thinking_level_map[opt.value].trim().length === 0;
                return (
                  <option key={opt.value || 'default'} value={opt.value}>
                    {unmapped ? `${opt.label}（未映射）` : opt.label}
                  </option>
                );
              })}
            </select>
          </label>

          <div className="pt-0.5">
            <button
              type="button"
              onClick={() => setThinkingMapOpen((prev) => !prev)}
              aria-expanded={thinkingMapOpen}
              className="eri-disclosure-trigger-muted inline-flex items-center gap-1 text-[11.5px]"
            >
              <ChevronRight
                size={12}
                className={thinkingMapOpen ? 'eri-chevron rotate-90' : 'eri-chevron'}
              />
              <span>
                思考档位映射（已启用 {activeTierCount} 档 · {sourceLabel}）
              </span>
            </button>

            {thinkingMapOpen && (
              <div className="eri-disclosure-enter mt-2 space-y-2 pt-2 eri-hairline-t">
                <p className="text-[11.5px] leading-relaxed" style={{ color: 'var(--text-muted)' }}>
                  填写各档位传给上游的参数值（如 <code className="font-mono">xhigh</code>、
                  <code className="font-mono">adaptive:high</code> 或整数 budget），留空表示该档位不支持；修改保存后自动锁定，后续模型发现不会覆盖。
                </p>

                <div className="grid grid-cols-2 gap-x-2.5 gap-y-2">
                  {THINKING_MAP_TIERS.map((tier) => (
                    <label key={tier.level} className="block space-y-0.5">
                      <span
                        className="block font-mono text-[11px]"
                        style={{ color: 'var(--text-secondary)' }}
                      >
                        {tier.label}
                      </span>
                      <input
                        type="text"
                        value={draft.thinking_level_map[tier.level]}
                        disabled={locked}
                        spellCheck={false}
                        onChange={(e) => handleThinkingTierChange(tier.level, e.target.value)}
                        placeholder={tier.placeholder}
                        aria-label={`思考档位映射 ${tier.level}`}
                        className="eri-search-input h-7 w-full rounded-md px-2 font-mono text-[11.5px] focus:outline-none"
                      />
                    </label>
                  ))}
                </div>
              </div>
            )}
          </div>
        </div>
      )}

      {error && (
        <div
          role="alert"
          className="rounded px-2.5 py-1.5 text-[11.5px]"
          style={{
            backgroundColor: 'var(--status-danger-bg)',
            border: '1px solid var(--status-danger-border)',
            color: 'var(--status-danger-text)',
          }}
        >
          {error}
        </div>
      )}

      <div className="flex items-center justify-end gap-2 pt-0.5">
        <button
          type="button"
          disabled={locked}
          onClick={onCancel}
          className="eri-pressable rounded-md px-2.5 py-1 text-[12px] hover:bg-[var(--bg-hover)]"
          style={{
            color: 'var(--text-secondary)',
            border: '1px solid var(--border-default)',
          }}
        >
          取消
        </button>
        <button
          type="button"
          disabled={locked}
          onClick={onSave}
          className="eri-btn-primary rounded-md px-3 py-1 text-[12px] font-medium"
        >
          {saving ? '保存中…' : '保存参数'}
        </button>
      </div>
    </div>
  );
}
