import {
  api,
  fetchCapabilities,
  fetchHealthz,
  type AuthCredentialView,
  type AuthInput,
  type Discovery,
  type GroupedModels,
  type ModelConfig,
  type ModelInput,
  type Provider,
  type ProviderInput,
  type ProviderModel,
  type RuntimeCapabilities,
  type RuntimeHealth,
  type ThinkingLevel,
  type ThinkingMap,
  type WireAPI,
} from '../../api/client';
import {
  THINKING_MAP_TIERS,
  deriveProviderId,
  dispatchModelsChanged,
  getWireApiMeta,
} from './constants';
import { formatSettingsErrorInfo, type SettingsErrorInfo } from './errors';

export interface SettingsApi {
  listProviders: () => Promise<{ providers: Provider[] }>;
  getModels: () => Promise<GroupedModels>;
  listAuth: () => Promise<{ credentials: AuthCredentialView[] }>;
  putProvider: (id: string, body: ProviderInput) => Promise<Provider>;
  deleteProvider: (id: string) => Promise<{ deleted: boolean; provider_id: string }>;
  putAuth: (id: string, body: AuthInput) => Promise<AuthCredentialView>;
  deleteAuth: (id: string) => Promise<{ deleted: boolean; provider: string }>;
  discoverModels: (id: string, merge?: boolean) => Promise<Discovery>;
  putModel: (id: string, name: string, body: ModelInput) => Promise<ProviderModel>;
  deleteModel: (id: string, name: string) => Promise<{ deleted: boolean; provider_id: string; model_id: string }>;
  setThinkingMap?: (id: string, name: string, thinking_level_map: ThinkingMap) => Promise<ProviderModel>;
  setFavorites?: (favorites: string[]) => Promise<{ favorites: string[] }>;
}

export interface RuntimeProbeClient {
  fetchHealthz: (signal?: AbortSignal) => Promise<RuntimeHealth>;
  fetchCapabilities: (signal?: AbortSignal) => Promise<RuntimeCapabilities>;
}

export interface ConnectionFormDraft {
  provider_id: string;
  name: string;
  wire_api: WireAPI;
  base_url: string;
  secret: string;
}

export interface ModelFormDraft {
  id: string;
  display_name: string;
  context_window: string;
  max_output: string;
  supports_tools: boolean;
  reasoning: boolean;
  supports_image: boolean;
  default_thinking: '' | ThinkingLevel;
  thinking_level_map: Record<ThinkingLevel, string>;
  thinking_map_source?: 'auto' | 'user';
  thinking_map_dirty: boolean;
}

export interface ModelListEntry {
  id: string;
  config: ModelConfig;
  enabled: boolean;
}

export type SettingsBusyAction =
  | 'save-provider'
  | 'discover'
  | 'delete-provider'
  | 'delete-auth'
  | 'toggle-model'
  | 'save-model'
  | null;

export interface ModelsSettingsState {
  loading: boolean;
  loaded: boolean;
  busyAction: SettingsBusyAction;
  busyModelId: string | null;
  error: SettingsErrorInfo | null;
  notice: string | null;
  providers: Provider[];
  authByProvider: Record<string, AuthCredentialView>;
  selectedProviderId: string | null;
  discoveryByProvider: Record<string, Discovery>;
}

export interface RuntimeProbeState {
  loading: boolean;
  connected: boolean;
  health: RuntimeHealth | null;
  capabilities: RuntimeCapabilities | null;
  healthError: SettingsErrorInfo | null;
  capabilitiesError: SettingsErrorInfo | null;
  checkedAt: string | null;
}

export interface SaveAndDiscoverResult {
  providerSaved: boolean;
  credentialSaved: boolean;
  discovered: boolean;
  providerId: string | null;
}

export function createEmptyConnectionDraft(wireApi: WireAPI = 'openai-completions'): ConnectionFormDraft {
  return {
    provider_id: '',
    name: '',
    wire_api: wireApi,
    base_url: '',
    secret: '',
  };
}

export function createConnectionDraftFromProvider(provider: Provider): ConnectionFormDraft {
  return {
    provider_id: provider.provider_id,
    name: provider.name || provider.provider_id,
    wire_api: provider.wire_api,
    base_url: provider.base_url ?? '',
    secret: '',
  };
}

export function modelSupportsImage(model: ModelConfig): boolean {
  return Array.isArray(model.inputs) && model.inputs.includes('image');
}

export function createThinkingMapDraft(source?: ThinkingMap): Record<ThinkingLevel, string> {
  const result = {} as Record<ThinkingLevel, string>;
  for (const tier of THINKING_MAP_TIERS) {
    const raw = source?.[tier.level];
    result[tier.level] = typeof raw === 'string' ? raw : '';
  }
  return result;
}

export function createDefaultReasoningThinkingMapDraft(): Record<ThinkingLevel, string> {
  return {
    off: 'off',
    low: 'low',
    medium: 'medium',
    high: 'high',
    xhigh: '',
    max: '',
    ultra: '',
  };
}

export function hasActiveThinkingTier(map: Record<ThinkingLevel, string>): boolean {
  return THINKING_MAP_TIERS.some(
    (tier) => tier.level !== 'off' && map[tier.level].trim().length > 0,
  );
}

export function buildThinkingMapPayload(draftMap: Record<ThinkingLevel, string>): ThinkingMap {
  const payload: ThinkingMap = {};
  for (const tier of THINKING_MAP_TIERS) {
    const trimmed = draftMap[tier.level].trim();
    payload[tier.level] = trimmed.length > 0 ? trimmed : null;
  }
  return payload;
}

export function createModelDraftFromConfig(model: ModelConfig): ModelFormDraft {
  return {
    id: model.id,
    display_name: model.display_name ?? '',
    context_window: model.context_window ? String(model.context_window) : '',
    max_output: model.max_output ? String(model.max_output) : '',
    supports_tools: model.supports_tools ?? false,
    reasoning: model.reasoning ?? false,
    supports_image: modelSupportsImage(model),
    default_thinking: model.default_thinking ?? '',
    thinking_level_map: createThinkingMapDraft(model.thinking_level_map),
    thinking_map_source: model.thinking_map_source,
    thinking_map_dirty: false,
  };
}

function createEmptyRecord<T>(): Record<string, T> {
  return Object.create(null) as Record<string, T>;
}

function cloneRecord<T>(prev: Record<string, T>): Record<string, T> {
  const next = createEmptyRecord<T>();
  for (const key of Object.keys(prev)) {
    next[key] = prev[key];
  }
  return next;
}

export function createInitialModelsSettingsState(): ModelsSettingsState {
  return {
    loading: false,
    loaded: false,
    busyAction: null,
    busyModelId: null,
    error: null,
    notice: null,
    providers: [],
    authByProvider: createEmptyRecord<AuthCredentialView>(),
    selectedProviderId: null,
    discoveryByProvider: createEmptyRecord<Discovery>(),
  };
}

export function createInitialRuntimeProbeState(): RuntimeProbeState {
  return {
    loading: false,
    connected: false,
    health: null,
    capabilities: null,
    healthError: null,
    capabilitiesError: null,
    checkedAt: null,
  };
}

export function parseOptionalPositiveInt(
  raw: string,
  fieldLabel: string,
): { value?: number; error?: string } {
  const trimmed = raw.trim();
  if (!trimmed) return { value: undefined };
  if (!/^\d+$/.test(trimmed)) {
    return { error: `${fieldLabel}必须为正整数。` };
  }
  const parsed = Number(trimmed);
  if (!Number.isSafeInteger(parsed) || parsed <= 0) {
    return { error: `${fieldLabel}必须为正整数。` };
  }
  return { value: parsed };
}

export function validateConnectionDraft(draft: ConnectionFormDraft): string | null {
  if (!draft.name.trim()) {
    return '请填写服务名称。';
  }
  const baseUrl = draft.base_url.trim();
  if (baseUrl && !/^https?:\/\//i.test(baseUrl)) {
    return 'URL 必须以 http:// 或 https:// 开头。';
  }
  return null;
}

export function validateModelDraft(draft: ModelFormDraft): string | null {
  const id = draft.id.trim();
  if (!id || id === '.' || id === '..') {
    return '模型标识不合法。';
  }
  const ctx = parseOptionalPositiveInt(draft.context_window, '上下文窗口');
  if (ctx.error) return ctx.error;
  const maxOut = parseOptionalPositiveInt(draft.max_output, '最大输出');
  if (maxOut.error) return maxOut.error;
  return null;
}

export function buildAuthInputForWireApi(wireApi: WireAPI, rawSecret: string): AuthInput {
  const secret = rawSecret.trim();
  const meta = getWireApiMeta(wireApi);
  if (meta.defaultAuthType === 'bearer') {
    return { type: 'bearer', token: secret };
  }
  return {
    type: 'api_key',
    key: secret,
    ...(meta.defaultHeader ? { header: meta.defaultHeader } : {}),
  };
}

function buildUpdatedInputs(existingInputs: string[] | undefined, supportsImage: boolean): string[] {
  const base = Array.isArray(existingInputs) && existingInputs.length > 0
    ? existingInputs.filter((item) => item && item !== 'image')
    : ['text'];

  if (!base.includes('text')) {
    base.unshift('text');
  }
  return supportsImage ? [...base, 'image'] : base;
}

/**
 * Builds a ModelInput payload from the compact inline form while strictly preserving
 * untouched configuration fields such as thinking_level_map, thinking_map_source,
 * pricing, compat, wire_api, and non-image input modalities.
 */
export function buildModelInput(draft: ModelFormDraft, existing?: ModelConfig): ModelInput {
  const id = draft.id.trim();
  const displayName = draft.display_name.trim();
  const contextWindow = parseOptionalPositiveInt(draft.context_window, '上下文窗口').value;
  const maxOutput = parseOptionalPositiveInt(draft.max_output, '最大输出').value;

  const base: ModelInput = existing ? { ...existing } : {};
  base.id = id;

  if (displayName) {
    base.display_name = displayName;
  } else {
    delete base.display_name;
  }

  if (contextWindow !== undefined) {
    base.context_window = contextWindow;
  } else {
    delete base.context_window;
  }

  if (maxOutput !== undefined) {
    base.max_output = maxOutput;
  } else {
    delete base.max_output;
  }

  base.supports_tools = draft.supports_tools;
  base.reasoning = draft.reasoning;
  base.inputs = buildUpdatedInputs(existing?.inputs, draft.supports_image);

  if (draft.reasoning && draft.default_thinking) {
    base.default_thinking = draft.default_thinking;
  } else {
    delete base.default_thinking;
  }

  return base;
}

export function getAuthCredential(
  authByProvider: Record<string, AuthCredentialView>,
  providerId: string | null | undefined,
): AuthCredentialView | undefined {
  if (!providerId) return undefined;
  return Object.prototype.hasOwnProperty.call(authByProvider, providerId)
    ? authByProvider[providerId]
    : undefined;
}

export function getProviderDiscovery(
  discoveryByProvider: Record<string, Discovery>,
  providerId: string | null | undefined,
): Discovery | undefined {
  if (!providerId) return undefined;
  return Object.prototype.hasOwnProperty.call(discoveryByProvider, providerId)
    ? discoveryByProvider[providerId]
    : undefined;
}

/**
 * Merges enabled models with newly discovered candidates in stable order so toggling
 * checkboxes does not jump rows under the pointer.
 */
export function mergeProviderModels(
  provider: Provider | null,
  discovery?: Discovery,
): ModelListEntry[] {
  if (!provider) return [];

  const enabledById = new Map<string, ModelConfig>();
  for (const model of provider.models) {
    enabledById.set(model.id, model);
  }

  const discoveredIds = new Set<string>();
  const discoveredEntries: ModelListEntry[] = [];
  if (discovery) {
    for (const item of discovery.models) {
      const id = item.config.id || item.raw_id;
      if (!id || discoveredIds.has(id)) continue;
      discoveredIds.add(id);
      const saved = enabledById.get(id);
      discoveredEntries.push({
        id,
        config: saved ?? { ...item.config, id },
        enabled: Boolean(saved),
      });
    }
  }

  const savedOnlyEntries: ModelListEntry[] = [];
  for (const model of provider.models) {
    if (!discoveredIds.has(model.id)) {
      savedOnlyEntries.push({
        id: model.id,
        config: model,
        enabled: true,
      });
    }
  }

  return [...savedOnlyEntries, ...discoveredEntries];
}

function indexAuthCredentials(credentials: AuthCredentialView[]): Record<string, AuthCredentialView> {
  const map = createEmptyRecord<AuthCredentialView>();
  for (const cred of credentials) {
    map[cred.provider] = cred;
  }
  return map;
}

function isAbortError(err: unknown): boolean {
  return err instanceof Error && err.name === 'AbortError';
}

export async function probeRuntime(
  client: RuntimeProbeClient = { fetchHealthz, fetchCapabilities },
  signal?: AbortSignal,
): Promise<RuntimeProbeState> {
  const [healthRes, capRes] = await Promise.allSettled([
    client.fetchHealthz(signal),
    client.fetchCapabilities(signal),
  ]);

  if (
    signal?.aborted ||
    (healthRes.status === 'rejected' && isAbortError(healthRes.reason)) ||
    (capRes.status === 'rejected' && isAbortError(capRes.reason))
  ) {
    throw new DOMException('Aborted', 'AbortError');
  }

  const health = healthRes.status === 'fulfilled' ? healthRes.value : null;
  const capabilities = capRes.status === 'fulfilled' ? capRes.value : null;

  return {
    loading: false,
    connected: Boolean(health || capabilities),
    health,
    capabilities,
    healthError:
      healthRes.status === 'rejected'
        ? formatSettingsErrorInfo(healthRes.reason, '检查连接状态')
        : null,
    capabilitiesError:
      capRes.status === 'rejected'
        ? formatSettingsErrorInfo(capRes.reason, '获取服务信息')
        : null,
    checkedAt: new Date().toLocaleTimeString('zh-CN', { hour12: false }),
  };
}

export interface SettingsControllerOptions {
  apiClient?: SettingsApi;
  onModelsChanged?: () => void;
  notify?: (message: string) => void;
}

export interface SettingsController {
  getState: () => ModelsSettingsState;
  subscribe: (listener: () => void) => () => void;
  load: (preferredProviderId?: string | null) => Promise<boolean>;
  selectProvider: (providerId: string | null) => void;
  clearFeedback: () => void;
  saveAndDiscover: (draft: ConnectionFormDraft, isCreating: boolean) => Promise<SaveAndDiscoverResult>;
  deleteProvider: (providerId: string) => Promise<boolean>;
  deleteAuth: (providerId: string) => Promise<boolean>;
  enableModel: (providerId: string, config: ModelConfig) => Promise<boolean>;
  disableModel: (providerId: string, modelId: string) => Promise<boolean>;
  saveModel: (providerId: string, draft: ModelFormDraft) => Promise<boolean>;
}

export function createSettingsController(options: SettingsControllerOptions = {}): SettingsController {
  const client: SettingsApi = options.apiClient ?? api;
  const listeners = new Set<() => void>();
  let state: ModelsSettingsState = createInitialModelsSettingsState();
  let loadSeq = 0;

  function emit() {
    for (const listener of listeners) {
      listener();
    }
  }

  function setState(updater: (prev: ModelsSettingsState) => ModelsSettingsState) {
    state = updater(state);
    emit();
  }

  function notifySuccess(message: string) {
    options.notify?.(message);
  }

  function announceModelsChanged() {
    dispatchModelsChanged(options.onModelsChanged);
  }

  async function load(preferredProviderId?: string | null): Promise<boolean> {
    const seq = ++loadSeq;
    setState((prev) => ({ ...prev, loading: true, error: null }));
    try {
      const [providersResp, authResp] = await Promise.all([
        client.listProviders(),
        client.listAuth(),
      ]);
      if (seq !== loadSeq) return false;

      const providers = providersResp.providers ?? [];
      const authByProvider = indexAuthCredentials(authResp.credentials ?? []);
      const validIds = new Set(providers.map((p) => p.provider_id));

      setState((prev) => {
        const candidateId =
          preferredProviderId !== undefined ? preferredProviderId : prev.selectedProviderId;
        const nextSelected =
          candidateId && validIds.has(candidateId)
            ? candidateId
            : (providers[0]?.provider_id ?? null);

        const nextDiscovery = createEmptyRecord<Discovery>();
        for (const id of Object.keys(prev.discoveryByProvider)) {
          if (validIds.has(id)) {
            nextDiscovery[id] = prev.discoveryByProvider[id];
          }
        }

        return {
          ...prev,
          loading: false,
          loaded: true,
          providers,
          authByProvider,
          selectedProviderId: nextSelected,
          discoveryByProvider: nextDiscovery,
        };
      });
      return true;
    } catch (err) {
      if (seq !== loadSeq) return false;
      setState((prev) => ({
        ...prev,
        loading: false,
        error: formatSettingsErrorInfo(err, '加载模型服务配置'),
      }));
      return false;
    }
  }

  function selectProvider(providerId: string | null) {
    setState((prev) => {
      if (prev.selectedProviderId === providerId && !prev.error && !prev.notice) return prev;
      return {
        ...prev,
        selectedProviderId: providerId,
        error: null,
        notice: null,
      };
    });
  }

  function clearFeedback() {
    setState((prev) => ({ ...prev, error: null, notice: null }));
  }

  async function saveAndDiscover(
    draft: ConnectionFormDraft,
    isCreating: boolean,
  ): Promise<SaveAndDiscoverResult> {
    const validationError = validateConnectionDraft(draft);
    if (validationError) {
      setState((prev) => ({ ...prev, error: { summary: validationError }, notice: null }));
      return { providerSaved: false, credentialSaved: false, discovered: false, providerId: null };
    }

    const providerId = isCreating
      ? deriveProviderId(
          draft.name,
          state.providers.map((p) => p.provider_id),
        )
      : draft.provider_id.trim();

    if (!providerId) {
      setState((prev) => ({
        ...prev,
        error: { summary: '无法确定要保存的服务标识，请重新选择服务。' },
        notice: null,
      }));
      return { providerSaved: false, credentialSaved: false, discovered: false, providerId: null };
    }

    const existing = isCreating
      ? undefined
      : state.providers.find((p) => p.provider_id === providerId);

    const providerPayload: ProviderInput = {
      name: draft.name.trim(),
      wire_api: draft.wire_api,
      ...(draft.base_url.trim() ? { base_url: draft.base_url.trim() } : {}),
      ...(existing?.compat ? { compat: existing.compat } : {}),
      models: existing ? existing.models : [],
    };

    setState((prev) => ({
      ...prev,
      busyAction: 'save-provider',
      error: null,
      notice: null,
    }));

    // 1. Save provider configuration (strictly preserving existing models & compat).
    try {
      await client.putProvider(providerId, providerPayload);
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: formatSettingsErrorInfo(err, '保存服务配置'),
      }));
      return { providerSaved: false, credentialSaved: false, discovered: false, providerId: null };
    }

    // 2. Save credential only when the user entered a new key (empty keeps existing credential).
    let credentialSaved = false;
    const rawSecret = draft.secret.trim();
    if (rawSecret) {
      try {
        const authPayload = buildAuthInputForWireApi(draft.wire_api, rawSecret);
        const view = await client.putAuth(providerId, authPayload);
        credentialSaved = true;
        setState((prev) => {
          const nextAuth = cloneRecord(prev.authByProvider);
          nextAuth[providerId] = view;
          return { ...prev, authByProvider: nextAuth };
        });
      } catch (err) {
        await load(providerId);
        announceModelsChanged();
        setState((prev) => ({
          ...prev,
          busyAction: null,
          error: formatSettingsErrorInfo(err, '保存 Key'),
        }));
        return {
          providerSaved: true,
          credentialSaved: false,
          discovered: false,
          providerId,
        };
      }
    }

    // 3. Free read-only model discovery (merge=false) so user directly picks models via checkboxes.
    setState((prev) => ({ ...prev, busyAction: 'discover' }));
    try {
      const discovery = await client.discoverModels(providerId, false);
      setState((prev) => {
        const nextDiscovery = cloneRecord(prev.discoveryByProvider);
        nextDiscovery[providerId] = discovery;
        return { ...prev, discoveryByProvider: nextDiscovery };
      });
      await load(providerId);
      const count = discovery.models.length;
      const msg =
        count > 0
          ? `已保存并获取到 ${count} 个可用模型，勾选即可启用`
          : '已保存配置，当前服务未返回可用模型列表';
      setState((prev) => ({ ...prev, busyAction: null, notice: msg }));
      notifySuccess(msg);
      announceModelsChanged();
      return { providerSaved: true, credentialSaved, discovered: true, providerId };
    } catch (err) {
      await load(providerId);
      announceModelsChanged();
      const info = formatSettingsErrorInfo(err, '获取模型列表');
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: {
          summary: `配置已保存，但${info.summary}`,
          detail: info.detail,
        },
      }));
      return { providerSaved: true, credentialSaved, discovered: false, providerId };
    }
  }

  async function deleteProvider(providerId: string): Promise<boolean> {
    const target = state.providers.find((p) => p.provider_id === providerId);
    const label = target?.name || providerId;
    const hadAuth = Boolean(getAuthCredential(state.authByProvider, providerId));

    setState((prev) => ({ ...prev, busyAction: 'delete-provider', error: null, notice: null }));
    try {
      await client.deleteProvider(providerId);
      if (hadAuth) {
        try {
          await client.deleteAuth(providerId);
        } catch {
          // Best-effort cleanup of companion credential so removed services leave no hidden state.
        }
      }
      setState((prev) => {
        const nextDiscovery = cloneRecord(prev.discoveryByProvider);
        delete nextDiscovery[providerId];
        return { ...prev, discoveryByProvider: nextDiscovery };
      });
      await load(null);
      const msg = `已删除服务「${label}」`;
      setState((prev) => ({ ...prev, busyAction: null, notice: msg }));
      notifySuccess(msg);
      announceModelsChanged();
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: formatSettingsErrorInfo(err, '删除服务'),
      }));
      return false;
    }
  }

  async function deleteAuth(providerId: string): Promise<boolean> {
    setState((prev) => ({ ...prev, busyAction: 'delete-auth', error: null, notice: null }));
    try {
      await client.deleteAuth(providerId);
      setState((prev) => {
        const nextAuth = cloneRecord(prev.authByProvider);
        delete nextAuth[providerId];
        return { ...prev, authByProvider: nextAuth };
      });
      await load(state.selectedProviderId);
      const msg = '已清除已保存的 Key';
      setState((prev) => ({ ...prev, busyAction: null, notice: msg }));
      notifySuccess(msg);
      announceModelsChanged();
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: formatSettingsErrorInfo(err, '清除 Key'),
      }));
      return false;
    }
  }

  async function enableModel(providerId: string, config: ModelConfig): Promise<boolean> {
    const modelId = config.id.trim();
    if (!modelId) return false;

    setState((prev) => ({
      ...prev,
      busyAction: 'toggle-model',
      busyModelId: modelId,
      error: null,
      notice: null,
    }));
    try {
      const payload: ModelInput = { ...config, id: modelId };
      await client.putModel(providerId, modelId, payload);
      await load(providerId);
      setState((prev) => ({ ...prev, busyAction: null, busyModelId: null }));
      announceModelsChanged();
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        busyModelId: null,
        error: formatSettingsErrorInfo(err, `启用模型「${modelId}」`),
      }));
      return false;
    }
  }

  async function disableModel(providerId: string, modelId: string): Promise<boolean> {
    setState((prev) => ({
      ...prev,
      busyAction: 'toggle-model',
      busyModelId: modelId,
      error: null,
      notice: null,
    }));
    try {
      await client.deleteModel(providerId, modelId);
      await load(providerId);
      setState((prev) => ({ ...prev, busyAction: null, busyModelId: null }));
      announceModelsChanged();
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        busyModelId: null,
        error: formatSettingsErrorInfo(err, `移除模型「${modelId}」`),
      }));
      return false;
    }
  }

  async function saveModel(providerId: string, draft: ModelFormDraft): Promise<boolean> {
    const validationError = validateModelDraft(draft);
    if (validationError) {
      setState((prev) => ({ ...prev, error: { summary: validationError }, notice: null }));
      return false;
    }

    const modelId = draft.id.trim();
    const provider = state.providers.find((p) => p.provider_id === providerId);
    const existing = provider?.models.find((m) => m.id === modelId);
    const payload = buildModelInput(draft, existing);
    const shouldLockThinkingMap = draft.reasoning && draft.thinking_map_dirty;
    const thinkingMapPayload = shouldLockThinkingMap
      ? buildThinkingMapPayload(draft.thinking_level_map)
      : null;
    if (thinkingMapPayload && !client.setThinkingMap) {
      payload.thinking_level_map = thinkingMapPayload;
      payload.thinking_map_source = 'user';
    }

    setState((prev) => ({
      ...prev,
      busyAction: 'save-model',
      busyModelId: modelId,
      error: null,
      notice: null,
    }));
    let baseSaved = false;
    try {
      await client.putModel(providerId, modelId, payload);
      baseSaved = true;
      if (thinkingMapPayload && client.setThinkingMap) {
        await client.setThinkingMap(providerId, modelId, thinkingMapPayload);
      }
      await load(providerId);
      const msg = thinkingMapPayload
        ? `已保存「${draft.display_name.trim() || modelId}」的模型参数并锁定思考档位映射`
        : `已保存「${draft.display_name.trim() || modelId}」的模型参数`;
      setState((prev) => ({
        ...prev,
        busyAction: null,
        busyModelId: null,
        notice: msg,
      }));
      notifySuccess(msg);
      announceModelsChanged();
      return true;
    } catch (err) {
      if (baseSaved) {
        await load(providerId);
        announceModelsChanged();
      }
      const info = formatSettingsErrorInfo(
        err,
        baseSaved ? '保存思考档位映射' : '保存模型参数',
      );
      setState((prev) => ({
        ...prev,
        busyAction: null,
        busyModelId: null,
        error: baseSaved
          ? { summary: `基础参数已保存，但${info.summary}`, detail: info.detail }
          : info,
      }));
      return false;
    }
  }

  return {
    getState: () => state,
    subscribe: (listener) => {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    load,
    selectProvider,
    clearFeedback,
    saveAndDiscover,
    deleteProvider,
    deleteAuth,
    enableModel,
    disableModel,
    saveModel,
  };
}
