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
  type WireAPI,
} from '../../api/client';
import { dispatchModelsChanged, getWireApiMeta } from './constants';
import { formatSettingsError } from './errors';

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
  setFavorites: (favorites: string[]) => Promise<{ favorites: string[] }>;
}

export interface RuntimeProbeClient {
  fetchHealthz: (signal?: AbortSignal) => Promise<RuntimeHealth>;
  fetchCapabilities: (signal?: AbortSignal) => Promise<RuntimeCapabilities>;
}

export interface ProviderFormDraft {
  provider_id: string;
  name: string;
  wire_api: WireAPI;
  base_url: string;
}

export interface AuthFormDraft {
  type: AuthInput['type'];
  secret: string;
  header: string;
  prefix: string;
}

export interface ModelFormDraft {
  id: string;
  display_name: string;
  context_window: string;
  max_output: string;
  supports_tools: boolean;
  reasoning: boolean;
  default_thinking: '' | ThinkingLevel;
}

export interface ModelsSettingsState {
  loading: boolean;
  loaded: boolean;
  busyAction: string | null;
  error: string | null;
  notice: string | null;
  providers: Provider[];
  groupedModels: GroupedModels;
  authByProvider: Record<string, AuthCredentialView>;
  selectedProviderId: string | null;
  discoveryPreview: Discovery | null;
  authEditorOpen: boolean;
  authDraft: AuthFormDraft;
  favoritesSyncStale: boolean;
}

export interface RuntimeProbeState {
  loading: boolean;
  connected: boolean;
  health: RuntimeHealth | null;
  capabilities: RuntimeCapabilities | null;
  healthError: string | null;
  capabilitiesError: string | null;
  checkedAt: string | null;
}

export const EMPTY_GROUPED_MODELS: GroupedModels = {
  favorites: [],
  providers: [],
};

export function createEmptyAuthDraft(wireApi: WireAPI = 'openai-responses', existing?: AuthCredentialView): AuthFormDraft {
  const meta = getWireApiMeta(wireApi);
  return {
    type: existing?.type ?? meta.defaultAuthType,
    secret: '',
    header: existing?.header ?? meta.defaultHeader,
    prefix: '',
  };
}

export function createEmptyProviderDraft(): ProviderFormDraft {
  return {
    provider_id: '',
    name: '',
    wire_api: 'openai-responses',
    base_url: '',
  };
}

export function createProviderDraftFromProvider(provider: Provider): ProviderFormDraft {
  return {
    provider_id: provider.provider_id,
    name: provider.name ?? provider.provider_id,
    wire_api: provider.wire_api,
    base_url: provider.base_url ?? '',
  };
}

export function createEmptyModelDraft(): ModelFormDraft {
  return {
    id: '',
    display_name: '',
    context_window: '',
    max_output: '',
    supports_tools: true,
    reasoning: false,
    default_thinking: '',
  };
}

export function createModelDraftFromConfig(model: ModelConfig): ModelFormDraft {
  return {
    id: model.id,
    display_name: model.display_name ?? '',
    context_window: model.context_window ? String(model.context_window) : '',
    max_output: model.max_output ? String(model.max_output) : '',
    supports_tools: model.supports_tools ?? false,
    reasoning: model.reasoning ?? false,
    default_thinking: model.default_thinking ?? '',
  };
}

export function createInitialModelsSettingsState(): ModelsSettingsState {
  return {
    loading: false,
    loaded: false,
    busyAction: null,
    error: null,
    notice: null,
    providers: [],
    groupedModels: EMPTY_GROUPED_MODELS,
    authByProvider: createEmptyAuthIndex(),
    selectedProviderId: null,
    discoveryPreview: null,
    authEditorOpen: false,
    authDraft: createEmptyAuthDraft(),
    favoritesSyncStale: false,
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

export function modelRef(providerId: string, modelId: string): string {
  return `${providerId}/${modelId}`;
}

export function parseOptionalPositiveInt(raw: string, fieldLabel: string): { value?: number; error?: string } {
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

export function validateProviderDraft(draft: ProviderFormDraft): string | null {
  const providerId = draft.provider_id.trim();
  if (!providerId) {
    return 'Provider ID 不能为空。';
  }
  if (/[\s/]/.test(providerId) || providerId === '.' || providerId === '..') {
    return 'Provider ID 不能包含空格、斜杠（/）或路径占位符。';
  }
  const baseUrl = draft.base_url.trim();
  if (baseUrl && !/^https?:\/\//i.test(baseUrl)) {
    return 'Base URL 必须以 http:// 或 https:// 开头。';
  }
  return null;
}

export function validateModelDraft(draft: ModelFormDraft): string | null {
  const id = draft.id.trim();
  if (!id) {
    return '模型 ID 不能为空。';
  }
  if (id === '.' || id === '..') {
    return '模型 ID 不合法。';
  }
  const ctx = parseOptionalPositiveInt(draft.context_window, 'Context Window');
  if (ctx.error) return ctx.error;
  const maxOut = parseOptionalPositiveInt(draft.max_output, '最大输出 Token');
  if (maxOut.error) return maxOut.error;
  return null;
}

export function buildAuthInput(draft: AuthFormDraft): AuthInput {
  const secret = draft.secret.trim();
  if (draft.type === 'bearer') {
    return { type: 'bearer', token: secret };
  }
  const header = draft.header.trim();
  const prefix = draft.prefix;
  return {
    type: 'api_key',
    key: secret,
    ...(header ? { header } : {}),
    ...(prefix.length > 0 ? { prefix } : {}),
  };
}

export function buildModelInput(draft: ModelFormDraft, existing?: ModelConfig): ModelInput {
  const id = draft.id.trim();
  const displayName = draft.display_name.trim();
  const contextWindow = parseOptionalPositiveInt(draft.context_window, 'Context Window').value;
  const maxOutput = parseOptionalPositiveInt(draft.max_output, '最大输出 Token').value;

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
  if (draft.default_thinking) {
    base.default_thinking = draft.default_thinking;
  } else {
    delete base.default_thinking;
  }
  return base;
}

function createEmptyAuthIndex(): Record<string, AuthCredentialView> {
  return Object.create(null) as Record<string, AuthCredentialView>;
}

function cloneAuthIndex(prev: Record<string, AuthCredentialView>): Record<string, AuthCredentialView> {
  const next = createEmptyAuthIndex();
  for (const key of Object.keys(prev)) {
    next[key] = prev[key];
  }
  return next;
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

export function getOrphanedAuthCredentials(
  providers: Provider[],
  authByProvider: Record<string, AuthCredentialView>,
): AuthCredentialView[] {
  const providerIds = new Set(providers.map((p) => p.provider_id));
  return Object.keys(authByProvider)
    .filter((id) => !providerIds.has(id))
    .sort()
    .map((id) => authByProvider[id]);
}

function indexAuthCredentials(credentials: AuthCredentialView[]): Record<string, AuthCredentialView> {
  const map = createEmptyAuthIndex();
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
      healthRes.status === 'rejected' ? formatSettingsError(healthRes.reason, '探测 /healthz') : null,
    capabilitiesError:
      capRes.status === 'rejected' ? formatSettingsError(capRes.reason, '探测 /api/capabilities') : null,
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
  openAuthEditor: (providerId?: string) => void;
  closeAuthEditor: () => void;
  updateAuthDraft: (patch: Partial<AuthFormDraft>) => void;
  clearSecretMemory: () => void;
  clearDiscoveryPreview: () => void;
  saveProvider: (draft: ProviderFormDraft, mode: 'create' | 'edit') => Promise<boolean>;
  deleteProvider: (providerId: string) => Promise<boolean>;
  saveAuth: (providerId: string, draft?: AuthFormDraft) => Promise<boolean>;
  deleteAuth: (providerId: string) => Promise<boolean>;
  discoverModels: (providerId: string, merge: boolean) => Promise<boolean>;
  saveModel: (providerId: string, draft: ModelFormDraft, mode: 'create' | 'edit') => Promise<boolean>;
  deleteModel: (providerId: string, modelId: string) => Promise<boolean>;
  toggleFavorite: (ref: string) => Promise<boolean>;
  moveFavorite: (ref: string, direction: 'up' | 'down') => Promise<boolean>;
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
      const [providersResp, modelsResp, authResp] = await Promise.all([
        client.listProviders(),
        client.getModels(),
        client.listAuth(),
      ]);
      if (seq !== loadSeq) return false;

      const providers = providersResp.providers ?? [];
      const groupedModels: GroupedModels = {
        favorites: modelsResp.favorites ?? [],
        providers: modelsResp.providers ?? [],
      };
      const authByProvider = indexAuthCredentials(authResp.credentials ?? []);

      setState((prev) => {
        const candidateId = preferredProviderId !== undefined ? preferredProviderId : prev.selectedProviderId;
        const nextSelected =
          candidateId && providers.some((p) => p.provider_id === candidateId)
            ? candidateId
            : (providers[0]?.provider_id ?? null);
        const selectionChanged = nextSelected !== prev.selectedProviderId;
        const nextProvider = nextSelected
          ? providers.find((p) => p.provider_id === nextSelected)
          : undefined;
        const nextAuth = getAuthCredential(authByProvider, nextSelected);
        const keepPreview =
          prev.discoveryPreview && prev.discoveryPreview.provider_id === nextSelected
            ? prev.discoveryPreview
            : null;
        return {
          ...prev,
          loading: false,
          loaded: true,
          providers,
          groupedModels,
          authByProvider,
          selectedProviderId: nextSelected,
          discoveryPreview: keepPreview,
          favoritesSyncStale: false,
          ...(selectionChanged
            ? {
                authEditorOpen: false,
                authDraft: createEmptyAuthDraft(
                  nextProvider?.wire_api ?? 'openai-responses',
                  nextAuth,
                ),
              }
            : {}),
        };
      });
      return true;
    } catch (err) {
      if (seq !== loadSeq) return false;
      setState((prev) => ({
        ...prev,
        loading: false,
        error: formatSettingsError(err, '加载模型与凭据配置'),
      }));
      return false;
    }
  }

  function selectProvider(providerId: string | null) {
    setState((prev) => {
      if (prev.selectedProviderId === providerId) return prev;
      const target = prev.providers.find((p) => p.provider_id === providerId);
      const existingAuth = getAuthCredential(prev.authByProvider, providerId);
      return {
        ...prev,
        selectedProviderId: providerId,
        error: null,
        notice: null,
        discoveryPreview: null,
        // Always wipe secret input memory when switching providers.
        authEditorOpen: false,
        authDraft: createEmptyAuthDraft(target?.wire_api ?? 'openai-responses', existingAuth),
      };
    });
  }

  function clearFeedback() {
    setState((prev) => ({ ...prev, error: null, notice: null }));
  }

  function openAuthEditor(providerId?: string) {
    const targetId = providerId ?? state.selectedProviderId;
    const provider = state.providers.find((p) => p.provider_id === targetId);
    const existingAuth = getAuthCredential(state.authByProvider, targetId);
    setState((prev) => ({
      ...prev,
      error: null,
      notice: null,
      authEditorOpen: true,
      authDraft: createEmptyAuthDraft(provider?.wire_api ?? 'openai-responses', existingAuth),
    }));
  }

  function closeAuthEditor() {
    setState((prev) => ({
      ...prev,
      authEditorOpen: false,
      authDraft: { ...prev.authDraft, secret: '' },
    }));
  }

  function updateAuthDraft(patch: Partial<AuthFormDraft>) {
    setState((prev) => ({
      ...prev,
      authDraft: { ...prev.authDraft, ...patch },
    }));
  }

  function clearSecretMemory() {
    setState((prev) => ({
      ...prev,
      authEditorOpen: false,
      authDraft: { ...prev.authDraft, secret: '' },
    }));
  }

  function clearDiscoveryPreview() {
    setState((prev) => ({ ...prev, discoveryPreview: null }));
  }

  async function saveProvider(draft: ProviderFormDraft, mode: 'create' | 'edit'): Promise<boolean> {
    const validationError = validateProviderDraft(draft);
    if (validationError) {
      setState((prev) => ({ ...prev, error: validationError, notice: null }));
      return false;
    }

    const providerId = draft.provider_id.trim();
    if (mode === 'create' && state.providers.some((p) => p.provider_id === providerId)) {
      setState((prev) => ({
        ...prev,
        error: `Provider「${providerId}」已存在，请在列表中选中并点击「编辑协议」，或更换新的 Provider ID。`,
        notice: null,
      }));
      return false;
    }

    const existing = mode === 'edit'
      ? state.providers.find((p) => p.provider_id === providerId)
      : undefined;

    const payload: ProviderInput = {
      name: draft.name.trim() || providerId,
      wire_api: draft.wire_api,
      ...(draft.base_url.trim() ? { base_url: draft.base_url.trim() } : {}),
      ...(existing?.compat ? { compat: existing.compat } : {}),
      models: existing ? existing.models : [],
    };

    setState((prev) => ({ ...prev, busyAction: 'save-provider', error: null, notice: null }));
    try {
      await client.putProvider(providerId, payload);
      await load(providerId);
      const msg = mode === 'create' ? `已添加 Provider「${providerId}」` : `已更新 Provider「${providerId}」`;
      setState((prev) => ({ ...prev, busyAction: null, notice: msg }));
      notifySuccess(msg);
      announceModelsChanged();
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: formatSettingsError(err, mode === 'create' ? '添加 Provider' : '更新 Provider'),
      }));
      return false;
    }
  }

  async function deleteProvider(providerId: string): Promise<boolean> {
    setState((prev) => ({ ...prev, busyAction: 'delete-provider', error: null, notice: null }));
    try {
      await client.deleteProvider(providerId);
      setState((prev) => ({
        ...prev,
        discoveryPreview:
          prev.discoveryPreview?.provider_id === providerId ? null : prev.discoveryPreview,
        authEditorOpen: false,
        authDraft: { ...prev.authDraft, secret: '' },
      }));
      await load(null);
      const hasOrphanAuth = Boolean(getAuthCredential(state.authByProvider, providerId));
      const msg = hasOrphanAuth
        ? `已删除 Provider「${providerId}」（auth.json 中的同名凭据仍保留，可在下方孤立凭据区清除）`
        : `已删除 Provider「${providerId}」`;
      setState((prev) => ({ ...prev, busyAction: null, notice: msg }));
      notifySuccess(msg);
      announceModelsChanged();
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: formatSettingsError(err, '删除 Provider'),
      }));
      return false;
    }
  }

  async function saveAuth(providerId: string, overrideDraft?: AuthFormDraft): Promise<boolean> {
    const draft = overrideDraft ?? state.authDraft;
    const payload = buildAuthInput(draft);

    setState((prev) => ({ ...prev, busyAction: 'save-auth', error: null, notice: null }));
    try {
      const view = await client.putAuth(providerId, payload);
      // Immediately scrub plaintext secret from memory and close the editor (#5 §3.2 #9).
      setState((prev) => {
        const nextAuth = cloneAuthIndex(prev.authByProvider);
        nextAuth[providerId] = view;
        return {
          ...prev,
          authByProvider: nextAuth,
          authEditorOpen: false,
          authDraft: createEmptyAuthDraft(
            prev.providers.find((p) => p.provider_id === providerId)?.wire_api ?? 'openai-responses',
            view,
          ),
        };
      });
      await load(providerId);
      const msg = view.configured
        ? `已安全保存「${providerId}」凭据（仅展示脱敏摘要）`
        : `已保存「${providerId}」环境变量占位符（当前环境变量未生效）`;
      setState((prev) => ({ ...prev, busyAction: null, notice: msg }));
      notifySuccess(msg);
      announceModelsChanged();
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: formatSettingsError(err, '保存凭据'),
      }));
      return false;
    }
  }

  async function deleteAuth(providerId: string): Promise<boolean> {
    setState((prev) => ({ ...prev, busyAction: 'delete-auth', error: null, notice: null }));
    try {
      await client.deleteAuth(providerId);
      setState((prev) => {
        const nextAuth = cloneAuthIndex(prev.authByProvider);
        delete nextAuth[providerId];
        const deletingSelected = prev.selectedProviderId === providerId;
        return {
          ...prev,
          authByProvider: nextAuth,
          ...(deletingSelected
            ? {
                authEditorOpen: false,
                authDraft: createEmptyAuthDraft(
                  prev.providers.find((p) => p.provider_id === providerId)?.wire_api ??
                    'openai-responses',
                ),
              }
            : {}),
        };
      });
      await load(state.selectedProviderId);
      const msg = `已清除「${providerId}」凭据`;
      setState((prev) => ({ ...prev, busyAction: null, notice: msg }));
      notifySuccess(msg);
      announceModelsChanged();
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: formatSettingsError(err, '清除凭据'),
      }));
      return false;
    }
  }

  async function discoverModels(providerId: string, merge: boolean): Promise<boolean> {
    setState((prev) => ({
      ...prev,
      busyAction: merge ? 'discover-merge' : 'discover-preview',
      error: null,
      notice: null,
    }));
    try {
      const result = await client.discoverModels(providerId, merge);
      if (merge) {
        setState((prev) => ({ ...prev, discoveryPreview: null }));
        await load(providerId);
        const msg = `已合并落盘 ${result.models.length} 个发现模型（保留人工覆写）`;
        setState((prev) => ({ ...prev, busyAction: null, notice: msg }));
        notifySuccess(msg);
        announceModelsChanged();
      } else {
        setState((prev) => ({
          ...prev,
          busyAction: null,
          discoveryPreview: result,
          notice: `已免费探测到 ${result.models.length} 个模型（尚未写入 models.json）`,
        }));
      }
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: formatSettingsError(err, merge ? '合并发现模型' : '免费发现模型'),
      }));
      return false;
    }
  }

  async function saveModel(
    providerId: string,
    draft: ModelFormDraft,
    mode: 'create' | 'edit',
  ): Promise<boolean> {
    const validationError = validateModelDraft(draft);
    if (validationError) {
      setState((prev) => ({ ...prev, error: validationError, notice: null }));
      return false;
    }

    const modelId = draft.id.trim();
    const provider = state.providers.find((p) => p.provider_id === providerId);
    const existing = mode === 'edit' ? provider?.models.find((m) => m.id === modelId) : undefined;
    const payload = buildModelInput(draft, existing);

    setState((prev) => ({ ...prev, busyAction: 'save-model', error: null, notice: null }));
    try {
      await client.putModel(providerId, modelId, payload);
      await load(providerId);
      const msg = mode === 'create' ? `已添加模型「${modelId}」` : `已更新模型「${modelId}」`;
      setState((prev) => ({ ...prev, busyAction: null, notice: msg }));
      notifySuccess(msg);
      announceModelsChanged();
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: formatSettingsError(err, mode === 'create' ? '添加模型' : '更新模型'),
      }));
      return false;
    }
  }

  async function deleteModel(providerId: string, modelId: string): Promise<boolean> {
    setState((prev) => ({ ...prev, busyAction: 'delete-model', error: null, notice: null }));
    try {
      await client.deleteModel(providerId, modelId);
      await load(providerId);
      const msg = `已删除模型「${modelId}」`;
      setState((prev) => ({ ...prev, busyAction: null, notice: msg }));
      notifySuccess(msg);
      announceModelsChanged();
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: formatSettingsError(err, '删除模型'),
      }));
      return false;
    }
  }

  async function updateFavorites(nextRefs: string[], successMessage: string): Promise<boolean> {
    if (state.favoritesSyncStale) {
      setState((prev) => ({
        ...prev,
        notice: null,
        error: '收藏目录尚未同步，请先点击「刷新」获取最新列表后再继续调整收藏。',
      }));
      return false;
    }
    setState((prev) => ({ ...prev, busyAction: 'favorites', error: null, notice: null }));
    try {
      await client.setFavorites(nextRefs);
      announceModelsChanged();
      const synced = await load(state.selectedProviderId);
      if (!synced) {
        setState((prev) => ({
          ...prev,
          busyAction: null,
          notice: null,
          favoritesSyncStale: true,
          error: `${prev.error ?? '刷新目录失败'}；收藏变更已写入服务端，请点击「刷新」同步后再继续调整收藏。`,
        }));
        return false;
      }
      setState((prev) => ({ ...prev, busyAction: null, notice: successMessage, favoritesSyncStale: false }));
      notifySuccess(successMessage);
      return true;
    } catch (err) {
      setState((prev) => ({
        ...prev,
        busyAction: null,
        error: formatSettingsError(err, '更新收藏模型'),
      }));
      return false;
    }
  }

  async function toggleFavorite(ref: string): Promise<boolean> {
    if (state.favoritesSyncStale) {
      return updateFavorites([], '');
    }
    const current = state.groupedModels.favorites.map((entry) => entry.ref);
    const exists = current.includes(ref);
    const next = exists ? current.filter((item) => item !== ref) : [...current, ref];
    return updateFavorites(next, exists ? `已取消置顶「${ref}」` : `已置顶收藏「${ref}」`);
  }

  async function moveFavorite(ref: string, direction: 'up' | 'down'): Promise<boolean> {
    if (state.favoritesSyncStale) {
      return updateFavorites([], '');
    }
    const current = state.groupedModels.favorites.map((entry) => entry.ref);
    const idx = current.indexOf(ref);
    if (idx < 0) return false;
    const targetIdx = direction === 'up' ? idx - 1 : idx + 1;
    if (targetIdx < 0 || targetIdx >= current.length) return false;
    const next = [...current];
    [next[idx], next[targetIdx]] = [next[targetIdx], next[idx]];
    return updateFavorites(next, '已更新收藏置顶顺序');
  }

  return {
    getState: () => state,
    subscribe: (listener) => {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    load,
    selectProvider,
    clearFeedback,
    openAuthEditor,
    closeAuthEditor,
    updateAuthDraft,
    clearSecretMemory,
    clearDiscoveryPreview,
    saveProvider,
    deleteProvider,
    saveAuth,
    deleteAuth,
    discoverModels,
    saveModel,
    deleteModel,
    toggleFavorite,
    moveFavorite,
  };
}
