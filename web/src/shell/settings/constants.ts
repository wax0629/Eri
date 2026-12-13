import type { AuthInput, ThinkingLevel, WireAPI } from '../../api/types';

export const MODELS_CHANGED_EVENT = 'eri:models-changed';

export interface WireApiMeta {
  value: WireAPI;
  label: string;
  shortLabel: string;
  defaultAuthType: AuthInput['type'];
  defaultHeader: string;
  defaultBaseUrl: string;
  defaultEnvVar: string;
}

export const WIRE_API_OPTIONS: readonly WireApiMeta[] = [
  {
    value: 'anthropic-messages',
    label: 'Anthropic Messages',
    shortLabel: 'anthropic-messages',
    defaultAuthType: 'api_key',
    defaultHeader: 'x-api-key',
    defaultBaseUrl: 'https://api.anthropic.com',
    defaultEnvVar: '${ANTHROPIC_API_KEY}',
  },
  {
    value: 'openai-responses',
    label: 'OpenAI Responses',
    shortLabel: 'openai-responses',
    defaultAuthType: 'bearer',
    defaultHeader: '',
    defaultBaseUrl: 'https://api.openai.com/v1',
    defaultEnvVar: '${OPENAI_API_KEY}',
  },
  {
    value: 'openai-completions',
    label: 'OpenAI Completions (兼容协议)',
    shortLabel: 'openai-completions',
    defaultAuthType: 'bearer',
    defaultHeader: '',
    defaultBaseUrl: 'https://api.openai.com/v1',
    defaultEnvVar: '${OPENAI_API_KEY}',
  },
  {
    value: 'google-gemini',
    label: 'Google Gemini',
    shortLabel: 'google-gemini',
    defaultAuthType: 'api_key',
    defaultHeader: 'x-goog-api-key',
    defaultBaseUrl: 'https://generativelanguage.googleapis.com/v1beta',
    defaultEnvVar: '${GEMINI_API_KEY}',
  },
];

export interface ProviderTemplate {
  key: string;
  label: string;
  provider_id: string;
  name: string;
  wire_api: WireAPI;
  base_url: string;
  auth_type: AuthInput['type'];
  auth_header: string;
  env_placeholder: string;
}

export const PROVIDER_TEMPLATES: readonly ProviderTemplate[] = [
  {
    key: 'anthropic',
    label: 'Anthropic',
    provider_id: 'anthropic',
    name: 'Anthropic',
    wire_api: 'anthropic-messages',
    base_url: 'https://api.anthropic.com',
    auth_type: 'api_key',
    auth_header: 'x-api-key',
    env_placeholder: '${ANTHROPIC_API_KEY}',
  },
  {
    key: 'openai',
    label: 'OpenAI',
    provider_id: 'openai',
    name: 'OpenAI',
    wire_api: 'openai-responses',
    base_url: 'https://api.openai.com/v1',
    auth_type: 'bearer',
    auth_header: '',
    env_placeholder: '${OPENAI_API_KEY}',
  },
  {
    key: 'gemini',
    label: 'Google Gemini',
    provider_id: 'gemini',
    name: 'Google Gemini',
    wire_api: 'google-gemini',
    base_url: 'https://generativelanguage.googleapis.com/v1beta',
    auth_type: 'api_key',
    auth_header: 'x-goog-api-key',
    env_placeholder: '${GEMINI_API_KEY}',
  },
  {
    key: 'openai-compat',
    label: 'OpenAI 兼容端点',
    provider_id: 'openrouter',
    name: 'OpenRouter',
    wire_api: 'openai-completions',
    base_url: 'https://openrouter.ai/api/v1',
    auth_type: 'bearer',
    auth_header: '',
    env_placeholder: '${OPENROUTER_API_KEY}',
  },
];

export const THINKING_LEVEL_OPTIONS: readonly { value: '' | ThinkingLevel; label: string }[] = [
  { value: '', label: '默认（未指定）' },
  { value: 'off', label: 'off（关闭）' },
  { value: 'low', label: 'low' },
  { value: 'medium', label: 'medium' },
  { value: 'high', label: 'high' },
  { value: 'xhigh', label: 'xhigh' },
  { value: 'max', label: 'max' },
  { value: 'ultra', label: 'ultra' },
];

export function getWireApiMeta(wireApi: WireAPI): WireApiMeta {
  return WIRE_API_OPTIONS.find((item) => item.value === wireApi) ?? WIRE_API_OPTIONS[1];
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
