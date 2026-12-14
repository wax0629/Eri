import type { AuthInput, ThinkingLevel, WireAPI } from '../../api/types';

export const MODELS_CHANGED_EVENT = 'eri:models-changed';

export interface WireApiMeta {
  value: WireAPI;
  label: string;
  defaultAuthType: AuthInput['type'];
  defaultHeader: string;
  defaultBaseUrl: string;
  defaultEnvVar: string;
}

export const WIRE_API_OPTIONS: readonly WireApiMeta[] = [
  {
    value: 'openai-completions',
    label: 'OpenAI Completions',
    defaultAuthType: 'bearer',
    defaultHeader: '',
    defaultBaseUrl: 'https://api.openai.com/v1',
    defaultEnvVar: '${OPENAI_API_KEY}',
  },
  {
    value: 'openai-responses',
    label: 'OpenAI Responses',
    defaultAuthType: 'bearer',
    defaultHeader: '',
    defaultBaseUrl: 'https://api.openai.com/v1',
    defaultEnvVar: '${OPENAI_API_KEY}',
  },
  {
    value: 'anthropic-messages',
    label: 'Anthropic Messages',
    defaultAuthType: 'api_key',
    defaultHeader: 'x-api-key',
    defaultBaseUrl: 'https://api.anthropic.com',
    defaultEnvVar: '${ANTHROPIC_API_KEY}',
  },
  {
    value: 'google-gemini',
    label: 'Google Gemini',
    defaultAuthType: 'api_key',
    defaultHeader: 'x-goog-api-key',
    defaultBaseUrl: 'https://generativelanguage.googleapis.com/v1beta',
    defaultEnvVar: '${GEMINI_API_KEY}',
  },
];

export const THINKING_LEVEL_OPTIONS: readonly { value: '' | ThinkingLevel; label: string }[] = [
  { value: '', label: '默认（跟随模型）' },
  { value: 'off', label: '关闭 (off)' },
  { value: 'low', label: '低 (low)' },
  { value: 'medium', label: '中 (medium)' },
  { value: 'high', label: '高 (high)' },
  { value: 'xhigh', label: '极高 (xhigh)' },
  { value: 'max', label: '最大 (max)' },
  { value: 'ultra', label: '极限 (ultra)' },
];

export interface ThinkingTierMeta {
  level: ThinkingLevel;
  label: string;
  placeholder: string;
}

export const THINKING_MAP_TIERS: readonly ThinkingTierMeta[] = [
  { level: 'off', label: 'off · 关闭', placeholder: 'off / none' },
  { level: 'low', label: 'low · 低', placeholder: 'low / 2048' },
  { level: 'medium', label: 'medium · 中', placeholder: 'medium / 8192' },
  { level: 'high', label: 'high · 高', placeholder: 'high / 16384' },
  { level: 'xhigh', label: 'xhigh · 极高', placeholder: '留空不支持（如 xhigh）' },
  { level: 'max', label: 'max · 最大', placeholder: '留空不支持（如 max）' },
  { level: 'ultra', label: 'ultra · 极限', placeholder: '留空不支持（如 ultra）' },
];

const RESERVED_PROVIDER_IDS = new Set([
  '.',
  '..',
  '__proto__',
  'constructor',
  'prototype',
  'tostring',
  'valueof',
  'hasownproperty',
]);

export function getWireApiMeta(wireApi: WireAPI): WireApiMeta {
  return WIRE_API_OPTIONS.find((item) => item.value === wireApi) ?? WIRE_API_OPTIONS[0];
}

/**
 * Derives a valid, collision-free internal provider_id from a user-entered display name.
 * Non-ASCII names gracefully fall back to "api" (or "api-2", "api-3", ...).
 */
export function deriveProviderId(name: string, existingIds: Iterable<string>): string {
  const taken = new Set<string>();
  for (const id of existingIds) {
    taken.add(id.toLowerCase());
  }

  let base = name
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, '-')
    .replace(/-+/g, '-')
    .replace(/^[-_]+|[-_]+$/g, '')
    .slice(0, 48);

  if (!base || RESERVED_PROVIDER_IDS.has(base)) {
    base = 'api';
  }

  if (!taken.has(base)) {
    return base;
  }

  let suffix = 2;
  while (taken.has(`${base}-${suffix}`)) {
    suffix += 1;
  }
  return `${base}-${suffix}`;
}

export function formatTokenCount(tokens?: number): string | null {
  if (!tokens || tokens <= 0) return null;
  if (tokens >= 1_000_000 && tokens % 1_000_000 === 0) {
    return `${tokens / 1_000_000}M`;
  }
  if (tokens >= 1_000) {
    const k = tokens / 1_000;
    return Number.isInteger(k) ? `${k}K` : `${k.toFixed(1)}K`;
  }
  return String(tokens);
}

export function dispatchModelsChanged(onModelsChanged?: () => void): void {
  onModelsChanged?.();
  if (typeof window !== 'undefined' && typeof window.dispatchEvent === 'function') {
    window.dispatchEvent(new CustomEvent(MODELS_CHANGED_EVENT));
  }
}
