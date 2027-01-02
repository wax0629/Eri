import { afterEach, describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import {
  ApiError,
  type AuthCredentialView,
  type AuthInput,
  type Discovery,
  type GroupedModels,
  type ModelConfig,
  type Provider,
  type ProviderInput,
  type RuntimeCapabilities,
  type RuntimeHealth,
} from '../../api/client';
import { WorkbenchStateContext, type WorkbenchStateContextValue } from '../../types/eri';
import { SettingsModal, automationPack } from '../SettingsModal';
import { MODELS_CHANGED_EVENT, deriveProviderId, getWireApiMeta } from './constants';
import {
  buildAuthInputForWireApi,
  buildModelInput,
  createEmptyConnectionDraft,
  createInitialModelsSettingsState,
  createModelDraftFromConfig,
  createSettingsController,
  getAuthCredential,
  mergeProviderModels,
  probeRuntime,
  type ModelsSettingsState,
  type SettingsApi,
} from './controller';
import { formatSettingsErrorInfo } from './errors';
import { ModelInlineEditor } from './ModelInlineEditor';
import { ModelsSettingsView } from './ModelsSettingsTab';
import { StorageSettingsView } from './StorageSettingsTab';

function noop() {}

function renderModelsView(
  state: ModelsSettingsState,
  overrides: Partial<Parameters<typeof ModelsSettingsView>[0]> = {},
): string {
  return renderToStaticMarkup(
    <ModelsSettingsView
      state={state}
      isCreating={false}
      connectionDraft={createEmptyConnectionDraft()}
      searchQuery=""
      expandedModelId={null}
      modelDraft={null}
      confirmDeleteProvider={false}
      confirmDeleteAuth={false}
      onSelectProvider={noop}
      onStartCreate={noop}
      onChangeConnectionDraft={noop}
      onSubmitConnection={noop}
      onDismissFeedback={noop}
      onRequestDeleteProvider={noop}
      onConfirmDeleteProvider={noop}
      onRequestDeleteAuth={noop}
      onConfirmDeleteAuth={noop}
      onSearchChange={noop}
      onToggleModel={noop}
      onToggleExpandModel={noop}
      onChangeModelDraft={noop}
      onSaveModel={noop}
      onCancelModelEdit={noop}
      {...overrides}
    />,
  );
}

/**
 * In-memory HTTP backend simulation wired through the real fetch()-based api client.
 * Mirrors internal/server/models.go and internal/server/auth.go contracts.
 */
function createFakeRuntimeBackend() {
  const providers = new Map<string, Provider>();
  const auth = new Map<string, AuthCredentialView>();
  let seq = 1;
  const requests: { method: string; path: string; body: unknown }[] = [];
  const discoverErrors = new Map<string, { status: number; code: string; message: string }>();
  const discoveredByProvider = new Map<string, Discovery['models']>();

  function maskSecret(secret: string): string {
    if (secret.length < 16) return '****';
    return `${secret.slice(0, 3)}****${secret.slice(-4)}`;
  }

  function buildGroupedModels(): GroupedModels {
    const groups: GroupedModels['providers'] = [];
    for (const id of [...providers.keys()].sort()) {
      const p = providers.get(id)!;
      groups.push({
        provider_id: id,
        provider_name: p.name ?? id,
        models: p.models.map((m) => ({
          ref: `${id}/${m.id}`,
          provider_id: id,
          spec: {
            ...m,
            provider: id,
            model: m.id,
            wire_api: m.wire_api ?? p.wire_api,
            base_url: p.base_url,
          },
        })),
      });
    }
    return { favorites: [], providers: groups };
  }

  function jsonResponse(body: unknown, status = 200) {
    return Response.json(body, {
      status,
      headers: {
        'X-Eri-Event-Instance': 'test-settings-inst',
        'X-Eri-Snapshot-Seq': String(seq++),
      },
    });
  }

  discoveredByProvider.set('openrouter', [
    {
      raw_id: 'openai/gpt-5',
      config: {
        id: 'openai/gpt-5',
        display_name: 'GPT-5',
        context_window: 400000,
        max_output: 128000,
        supports_tools: true,
        inputs: ['text', 'image'],
        reasoning: true,
        default_thinking: 'medium',
      },
    },
    {
      raw_id: 'anthropic/claude-sonnet-4',
      config: {
        id: 'anthropic/claude-sonnet-4',
        display_name: 'Claude Sonnet 4',
        context_window: 200000,
        max_output: 64000,
        supports_tools: true,
        inputs: ['text', 'image'],
        reasoning: true,
        default_thinking: 'high',
      },
    },
  ]);

  const fetchMock = vi.fn(async (input: string | URL | Request, init?: RequestInit) => {
    const path = typeof input === 'string' ? input : input.toString();
    const method = (init?.method ?? 'GET').toUpperCase();
    const body = init?.body ? JSON.parse(String(init.body)) : undefined;
    requests.push({ method, path, body });

    if (method === 'GET' && path === '/api/providers') {
      const list = [...providers.keys()].sort().map((id) => providers.get(id)!);
      return jsonResponse({ providers: list });
    }

    if (method === 'GET' && path === '/api/models') {
      return jsonResponse(buildGroupedModels());
    }

    if (method === 'GET' && path === '/api/auth') {
      const credentials = [...auth.keys()].sort().map((id) => auth.get(id)!);
      return jsonResponse({ credentials });
    }

    const authMatch = path.match(/^\/api\/auth\/([^/]+)$/);
    if (authMatch) {
      const id = decodeURIComponent(authMatch[1]);
      if (method === 'PUT') {
        const inputBody = body as AuthInput;
        const secret = inputBody.type === 'bearer' ? inputBody.token : inputBody.key;
        if (!secret.trim()) {
          return jsonResponse(
            {
              error: {
                code: 'auth_not_configured',
                message: 'credential secret is empty',
                details: { field: 'key' },
              },
            },
            422,
          );
        }
        const envMatch = secret.match(/^\$\{([A-Z0-9_]+)\}$/);
        const view: AuthCredentialView = envMatch
          ? {
              provider: id,
              type: inputBody.type,
              ...(inputBody.type === 'api_key' && inputBody.header
                ? { header: inputBody.header }
                : {}),
              configured: false,
              env_vars: [envMatch[1]],
            }
          : {
              provider: id,
              type: inputBody.type,
              ...(inputBody.type === 'api_key' && inputBody.header
                ? { header: inputBody.header }
                : {}),
              configured: true,
              masked_value: maskSecret(secret),
            };
        auth.set(id, view);
        return jsonResponse(view);
      }
      if (method === 'DELETE') {
        if (!auth.has(id)) {
          return jsonResponse({ error: { code: 'not_found', message: 'auth not found' } }, 404);
        }
        auth.delete(id);
        return jsonResponse({ deleted: true, provider: id });
      }
    }

    const discoverMatch = path.match(/^\/api\/providers\/([^/]+)\/discover$/);
    if (discoverMatch && method === 'POST') {
      const id = decodeURIComponent(discoverMatch[1]);
      const p = providers.get(id);
      if (!p) {
        return jsonResponse({ error: { code: 'not_found', message: 'provider not found' } }, 404);
      }
      const forcedErr = discoverErrors.get(id);
      if (forcedErr) {
        return jsonResponse(
          { error: { code: forcedErr.code, message: forcedErr.message } },
          forcedErr.status,
        );
      }
      const discovered = discoveredByProvider.get(id) ?? [];
      return jsonResponse({
        provider_id: id,
        merged: false,
        endpoint_url: `${p.base_url ?? 'https://api.example.com'}/models`,
        used_fallback: false,
        models: discovered,
      });
    }

    const thinkingMapMatch = path.match(/^\/api\/providers\/([^/]+)\/models\/([^/]+)\/thinking-map$/);
    if (thinkingMapMatch && method === 'PUT') {
      const providerId = decodeURIComponent(thinkingMapMatch[1]);
      const modelId = decodeURIComponent(thinkingMapMatch[2]);
      const p = providers.get(providerId);
      if (!p) {
        return jsonResponse({ error: { code: 'not_found', message: 'provider not found' } }, 404);
      }
      const existing = p.models.find((m) => m.id === modelId);
      if (!existing) {
        return jsonResponse({ error: { code: 'not_found', message: 'model not found' } }, 404);
      }
      const reqBody = body as { thinking_level_map?: ModelConfig['thinking_level_map'] };
      const updated: ModelConfig = {
        ...existing,
        thinking_level_map: reqBody.thinking_level_map,
        thinking_map_source: 'user',
      };
      providers.set(providerId, {
        ...p,
        models: p.models.map((m) => (m.id === modelId ? updated : m)),
      });
      return jsonResponse({
        provider_id: providerId,
        model: updated,
        spec: {
          ...updated,
          provider: providerId,
          model: modelId,
          wire_api: updated.wire_api ?? p.wire_api,
          base_url: p.base_url,
        },
      });
    }

    const modelMatch = path.match(/^\/api\/providers\/([^/]+)\/models\/([^/]+)$/);
    if (modelMatch) {
      const providerId = decodeURIComponent(modelMatch[1]);
      const modelId = decodeURIComponent(modelMatch[2]);
      const p = providers.get(providerId);
      if (!p) {
        return jsonResponse({ error: { code: 'not_found', message: 'provider not found' } }, 404);
      }
      if (method === 'PUT') {
        const cfg: ModelConfig = { ...(body as ModelConfig), id: modelId };
        const nextModels = p.models.filter((m) => m.id !== modelId);
        nextModels.push(cfg);
        providers.set(providerId, { ...p, models: nextModels });
        return jsonResponse({
          provider_id: providerId,
          model: cfg,
          spec: {
            ...cfg,
            provider: providerId,
            model: modelId,
            wire_api: cfg.wire_api ?? p.wire_api,
            base_url: p.base_url,
          },
        });
      }
      if (method === 'DELETE') {
        providers.set(providerId, { ...p, models: p.models.filter((m) => m.id !== modelId) });
        return jsonResponse({ deleted: true, provider_id: providerId, model_id: modelId });
      }
    }

    const providerMatch = path.match(/^\/api\/providers\/([^/]+)$/);
    if (providerMatch) {
      const id = decodeURIComponent(providerMatch[1]);
      if (method === 'PUT') {
        const payload = body as ProviderInput;
        const saved: Provider = {
          provider_id: id,
          name: payload.name || id,
          wire_api: payload.wire_api,
          base_url: payload.base_url,
          compat: payload.compat,
          models: payload.models ?? [],
        };
        providers.set(id, saved);
        return jsonResponse(saved);
      }
      if (method === 'DELETE') {
        providers.delete(id);
        return jsonResponse({ deleted: true, provider_id: id });
      }
    }

    return jsonResponse({ error: { code: 'not_found', message: `unhandled ${method} ${path}` } }, 404);
  });

  return { fetchMock, requests, providers, auth, discoverErrors, discoveredByProvider };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('Provider ID derivation & protocol auth defaults', () => {
  it('derives collision-free ASCII IDs and falls back cleanly for non-ASCII or reserved names', () => {
    expect(deriveProviderId('OpenRouter', [])).toBe('openrouter');
    expect(deriveProviderId('OpenRouter', ['openrouter'])).toBe('openrouter-2');
    expect(deriveProviderId('DeepSeek Relay (EU)', ['deepseek-relay-eu', 'deepseek-relay-eu-2'])).toBe(
      'deepseek-relay-eu-3',
    );
    expect(deriveProviderId('本地模型', [])).toBe('api');
    expect(deriveProviderId('我的中转站', ['api'])).toBe('api-2');
    expect(deriveProviderId('constructor', [])).toBe('api');
    expect(deriveProviderId('..', [])).toBe('api');
  });

  it('infers protocol-appropriate auth type and header automatically', () => {
    expect(buildAuthInputForWireApi('openai-completions', 'sk-123')).toEqual({
      type: 'bearer',
      token: 'sk-123',
    });
    expect(buildAuthInputForWireApi('openai-responses', 'sk-456')).toEqual({
      type: 'bearer',
      token: 'sk-456',
    });
    expect(buildAuthInputForWireApi('anthropic-messages', 'sk-ant-789')).toEqual({
      type: 'api_key',
      key: 'sk-ant-789',
      header: 'x-api-key',
    });
    expect(buildAuthInputForWireApi('google-gemini', 'AIza-test')).toEqual({
      type: 'api_key',
      key: 'AIza-test',
      header: 'x-goog-api-key',
    });
    expect(getWireApiMeta('anthropic-messages').defaultBaseUrl).toBe('https://api.anthropic.com');
  });
});

describe('Unified single-form API & model configuration lifecycle', () => {
  it('runs empty -> saveAndDiscover -> check/uncheck models -> inline edit preserving hidden config -> keep key on blank -> delete', async () => {
    const backend = createFakeRuntimeBackend();
    vi.stubGlobal('fetch', backend.fetchMock);

    const dispatchedEvents: string[] = [];
    vi.stubGlobal('window', {
      dispatchEvent: (ev: Event) => {
        dispatchedEvents.push(ev.type);
        return true;
      },
    });

    const onModelsChanged = vi.fn();
    const notify = vi.fn();
    const controller = createSettingsController({ onModelsChanged, notify });

    // 1. Empty initial load: renders create form directly, quiet subscription placeholder, zero jargon
    expect(await controller.load()).toBe(true);
    expect(controller.getState().providers).toEqual([]);
    const emptyHtml = renderModelsView(controller.getState());
    expect(emptyHtml).toContain('添加 API 服务');
    expect(emptyHtml).toContain('保存并获取模型');
    expect(emptyHtml).toContain('暂未开放，后续支持');
    expect(emptyHtml).not.toContain('models.json');
    expect(emptyHtml).not.toContain('auth.json');
    expect(emptyHtml).not.toContain('高级认证头');
    expect(emptyHtml).not.toContain('手动添加');
    expect(emptyHtml).not.toContain('置顶收藏');
    expect(emptyHtml).not.toContain('Provider ID');

    // 2. One-click saveAndDiscover creates provider, stores masked key, fetches candidates (merge=false)
    const rawSecret = 'sk-or-v1-super-secret-plaintext-9a2b';
    const createRes = await controller.saveAndDiscover(
      {
        provider_id: '',
        name: 'OpenRouter',
        wire_api: 'openai-completions',
        base_url: 'https://openrouter.ai/api/v1',
        secret: rawSecret,
      },
      true,
    );
    expect(createRes).toEqual({
      providerSaved: true,
      credentialSaved: true,
      discovered: true,
      providerId: 'openrouter',
    });

    const afterCreate = controller.getState();
    expect(afterCreate.selectedProviderId).toBe('openrouter');
    expect(afterCreate.discoveryByProvider.openrouter?.models).toHaveLength(2);
    expect(afterCreate.providers[0].models).toHaveLength(0);
    expect(afterCreate.authByProvider.openrouter).toMatchObject({
      provider: 'openrouter',
      type: 'bearer',
      configured: true,
      masked_value: 'sk-****9a2b',
    });
    expect(JSON.stringify(afterCreate)).not.toContain(rawSecret);

    const afterCreateHtml = renderModelsView(afterCreate);
    expect(afterCreateHtml).toContain('sk-****9a2b');
    expect(afterCreateHtml).not.toContain(rawSecret);
    expect(afterCreateHtml).toContain('openai/gpt-5');
    expect(afterCreateHtml).toContain('anthropic/claude-sonnet-4');

    // 3. Checking a discovered model calls putModel with prefilled discovery metadata & URL-encoded '/'
    const discoveredClaude = afterCreate.discoveryByProvider.openrouter!.models[1].config;
    expect(await controller.enableModel('openrouter', discoveredClaude)).toBe(true);
    const putModelReq = backend.requests.find(
      (r) => r.method === 'PUT' && r.path.includes('/models/anthropic%2Fclaude-sonnet-4'),
    );
    expect(putModelReq).toBeDefined();
    expect(putModelReq?.body).toMatchObject({
      id: 'anthropic/claude-sonnet-4',
      display_name: 'Claude Sonnet 4',
      context_window: 200000,
      max_output: 64000,
      supports_tools: true,
      inputs: ['text', 'image'],
      reasoning: true,
      default_thinking: 'high',
    });

    // 4. Inject hand-edited config fields on backend (pricing, thinking_level_map, compat, wire_api, extra inputs)
    const savedProv = backend.providers.get('openrouter')!;
    backend.providers.set('openrouter', {
      ...savedProv,
      compat: { supports_store: false, max_tokens_field: 'max_completion_tokens' },
      models: savedProv.models.map((m) =>
        m.id === 'anthropic/claude-sonnet-4'
          ? {
              ...m,
              wire_api: 'anthropic-messages',
              inputs: ['text', 'audio', 'image'],
              thinking_map_source: 'user',
              thinking_level_map: { high: 'high', xhigh: null },
              pricing: {
                source: 'configured',
                input_uncached_per_1m: 3,
                output_per_1m: 15,
              },
              compat: { supports_developer_role: false },
            }
          : m,
      ),
    });
    await controller.load('openrouter');

    // 5. Updating provider with blank Key keeps existing credential, existing models, and compat
    const authPutsBefore = backend.requests.filter(
      (r) => r.method === 'PUT' && r.path.startsWith('/api/auth/'),
    ).length;
    const editProvRes = await controller.saveAndDiscover(
      {
        provider_id: 'openrouter',
        name: 'OpenRouter Relay',
        wire_api: 'openai-completions',
        base_url: 'https://openrouter.ai/api/v1',
        secret: '',
      },
      false,
    );
    expect(editProvRes.providerSaved).toBe(true);
    expect(editProvRes.credentialSaved).toBe(false);
    const authPutsAfter = backend.requests.filter(
      (r) => r.method === 'PUT' && r.path.startsWith('/api/auth/'),
    ).length;
    expect(authPutsAfter).toBe(authPutsBefore);

    const updatedProv = controller.getState().providers.find((p) => p.provider_id === 'openrouter')!;
    expect(updatedProv.name).toBe('OpenRouter Relay');
    expect(updatedProv.compat).toEqual({
      supports_store: false,
      max_tokens_field: 'max_completion_tokens',
    });
    expect(updatedProv.models).toHaveLength(1);

    // 6. Inline editing model preserves pricing / thinking_level_map / thinking_map_source / compat / wire_api
    //    and toggles image input cleanly without dropping other modalities
    const existingModel = updatedProv.models[0];
    const draft = createModelDraftFromConfig(existingModel);
    expect(draft.supports_image).toBe(true);
    expect(draft.reasoning).toBe(true);

    expect(
      await controller.saveModel('openrouter', {
        ...draft,
        display_name: 'Claude Sonnet 4 Custom',
        context_window: '250000',
        max_output: '32000',
        supports_image: false,
        reasoning: true,
        default_thinking: 'medium',
      }),
    ).toBe(true);

    const editedModel = controller
      .getState()
      .providers.find((p) => p.provider_id === 'openrouter')!
      .models.find((m) => m.id === 'anthropic/claude-sonnet-4')!;
    expect(editedModel.display_name).toBe('Claude Sonnet 4 Custom');
    expect(editedModel.context_window).toBe(250000);
    expect(editedModel.max_output).toBe(32000);
    expect(editedModel.inputs).toEqual(['text', 'audio']);
    expect(editedModel.default_thinking).toBe('medium');
    expect(editedModel.wire_api).toBe('anthropic-messages');
    expect(editedModel.thinking_map_source).toBe('user');
    expect(editedModel.thinking_level_map).toEqual({ high: 'high', xhigh: null });
    expect(editedModel.pricing).toEqual({
      source: 'configured',
      input_uncached_per_1m: 3,
      output_per_1m: 15,
    });
    expect(editedModel.compat).toEqual({ supports_developer_role: false });

    // Turning image back on appends "image", and turning reasoning off removes default_thinking
    const reEnabledPayload = buildModelInput(
      {
        ...createModelDraftFromConfig(editedModel),
        supports_image: true,
        reasoning: false,
      },
      editedModel,
    );
    expect(reEnabledPayload.inputs).toEqual(['text', 'audio', 'image']);
    expect(reEnabledPayload.reasoning).toBe(false);
    expect(reEnabledPayload.default_thinking).toBeUndefined();
    expect(reEnabledPayload.pricing).toEqual(editedModel.pricing);

    // 7. Unchecking model calls DELETE /api/providers/:id/models/:model
    expect(await controller.disableModel('openrouter', 'anthropic/claude-sonnet-4')).toBe(true);
    const delModelReq = backend.requests.find(
      (r) => r.method === 'DELETE' && r.path.includes('/models/anthropic%2Fclaude-sonnet-4'),
    );
    expect(delModelReq).toBeDefined();
    expect(controller.getState().providers[0].models).toEqual([]);

    // 8. Deleting service also cleans up its companion credential
    expect(await controller.deleteProvider('openrouter')).toBe(true);
    expect(controller.getState().providers).toEqual([]);
    expect(backend.auth.has('openrouter')).toBe(false);
    expect(dispatchedEvents.length).toBe(onModelsChanged.mock.calls.length);
    expect(dispatchedEvents.length).toBeGreaterThan(0);
    expect(dispatchedEvents.every((type) => type === MODELS_CHANGED_EVENT)).toBe(true);
  });

  it('supports keyless local providers, ${ENV_VAR} placeholders, and gentle discovery failure details', async () => {
    const backend = createFakeRuntimeBackend();
    vi.stubGlobal('fetch', backend.fetchMock);
    backend.discoveredByProvider.set('local-ollama', [
      {
        raw_id: 'qwen2.5-coder:32b',
        config: {
          id: 'qwen2.5-coder:32b',
          context_window: 32768,
          supports_tools: true,
          inputs: ['text'],
          reasoning: false,
        },
      },
    ]);

    const controller = createSettingsController();
    await controller.load();

    // Local service with blank key skips putAuth and succeeds directly
    const localRes = await controller.saveAndDiscover(
      {
        provider_id: '',
        name: 'Local Ollama',
        wire_api: 'openai-completions',
        base_url: 'http://127.0.0.1:11434/v1',
        secret: '',
      },
      true,
    );
    expect(localRes).toEqual({
      providerSaved: true,
      credentialSaved: false,
      discovered: true,
      providerId: 'local-ollama',
    });
    expect(backend.requests.filter((r) => r.path.startsWith('/api/auth/'))).toHaveLength(0);

    // Provider with ${ENV_VAR} placeholder + discovery failure preserves saved config and provides expandable detail
    backend.discoverErrors.set('anthropic', {
      status: 502,
      code: 'upstream_error',
      message: 'upstream 401 unauthorized',
    });
    const envRes = await controller.saveAndDiscover(
      {
        provider_id: '',
        name: 'Anthropic',
        wire_api: 'anthropic-messages',
        base_url: 'https://api.anthropic.com',
        secret: '${ANTHROPIC_API_KEY}',
      },
      true,
    );
    expect(envRes).toEqual({
      providerSaved: true,
      credentialSaved: true,
      discovered: false,
      providerId: 'anthropic',
    });

    const state = controller.getState();
    expect(state.authByProvider.anthropic).toMatchObject({
      configured: false,
      env_vars: ['ANTHROPIC_API_KEY'],
    });
    expect(state.error?.summary).toContain('配置已保存');
    expect(state.error?.summary).toContain('检查 URL、协议或 Key');
    expect(state.error?.detail).toContain('HTTP 502 · upstream_error');

    const html = renderModelsView(state);
    expect(html).toContain('环境变量未生效');
    expect(html).toContain('${ANTHROPIC_API_KEY}');
    expect(html).toContain('查看详情');
  });

  it('guards against prototype-named provider IDs and formats error details without leaking secrets', async () => {
    const secretAttempt = 'sk-never-echo-this-secret-value';
    const stubApi: SettingsApi = {
      listProviders: async () => ({
        providers: [
          {
            provider_id: 'constructor',
            name: 'Constructor Service',
            wire_api: 'openai-responses',
            base_url: 'https://api.example.com/v1',
            models: [],
          },
        ],
      }),
      getModels: async () => ({ favorites: [], providers: [] }),
      listAuth: async () => ({ credentials: [] }),
      putProvider: async (id, body) => ({
        provider_id: id,
        name: body.name,
        wire_api: body.wire_api,
        base_url: body.base_url,
        models: body.models ?? [],
      }),
      deleteProvider: async (id) => ({ deleted: true, provider_id: id }),
      putAuth: async () => {
        throw new ApiError(422, 'auth_not_configured', 'credential secret is empty');
      },
      deleteAuth: async (id) => ({ deleted: true, provider: id }),
      discoverModels: async (id) => ({
        provider_id: id,
        merged: false,
        endpoint_url: 'https://api.example.com/v1/models',
        used_fallback: false,
        models: [],
      }),
      putModel: async (id, name) => ({
        provider_id: id,
        model: { id: name },
        spec: { provider: id, model: name, wire_api: 'openai-responses' },
      }),
      deleteModel: async (id, name) => ({ deleted: true, provider_id: id, model_id: name }),
    };

    const controller = createSettingsController({ apiClient: stubApi });
    await controller.load();

    expect(getAuthCredential(controller.getState().authByProvider, 'constructor')).toBeUndefined();

    // Validation catches missing name and malformed URL
    const emptyName = await controller.saveAndDiscover(
      {
        provider_id: '',
        name: '   ',
        wire_api: 'openai-completions',
        base_url: '',
        secret: '',
      },
      true,
    );
    expect(emptyName.providerSaved).toBe(false);
    expect(controller.getState().error?.summary).toContain('名称');

    const badUrl = await controller.saveAndDiscover(
      {
        provider_id: '',
        name: 'Bad URL',
        wire_api: 'openai-completions',
        base_url: 'ftp://example.com',
        secret: '',
      },
      true,
    );
    expect(badUrl.providerSaved).toBe(false);
    expect(controller.getState().error?.summary).toContain('http://');

    // Failed putAuth never echoes the submitted secret
    const failedAuth = await controller.saveAndDiscover(
      {
        provider_id: 'constructor',
        name: 'Constructor Service',
        wire_api: 'openai-responses',
        base_url: 'https://api.example.com/v1',
        secret: secretAttempt,
      },
      false,
    );
    expect(failedAuth.providerSaved).toBe(true);
    expect(failedAuth.credentialSaved).toBe(false);
    expect(JSON.stringify(controller.getState().error)).not.toContain(secretAttempt);
    expect(formatSettingsErrorInfo(new ApiError(429, 'rate_limited', 'slow down')).summary).toContain(
      '限流',
    );
    expect(formatSettingsErrorInfo(new TypeError('Failed to fetch')).summary).toContain('本地服务');
  });
});

describe('Inline model editor & merged catalog rendering', () => {
  it('merges enabled and discovered models stably and toggles default thinking selector with reasoning', () => {
    const provider: Provider = {
      provider_id: 'openai',
      name: 'OpenAI',
      wire_api: 'openai-responses',
      base_url: 'https://api.openai.com/v1',
      models: [
        {
          id: 'gpt-4o-mini',
          display_name: 'GPT-4o Mini',
          context_window: 128000,
          supports_tools: true,
          inputs: ['text', 'image'],
          reasoning: false,
        },
        {
          id: 'gpt-5',
          display_name: 'GPT-5',
          context_window: 400000,
          max_output: 128000,
          supports_tools: true,
          inputs: ['text', 'image'],
          reasoning: true,
          default_thinking: 'medium',
        },
      ],
    };
    const discovery: Discovery = {
      provider_id: 'openai',
      merged: false,
      endpoint_url: 'https://api.openai.com/v1/models',
      used_fallback: false,
      models: [
        { raw_id: 'gpt-5', config: { id: 'gpt-5', reasoning: true } },
        { raw_id: 'o3-mini', config: { id: 'o3-mini', reasoning: true, supports_tools: true } },
      ],
    };

    const merged = mergeProviderModels(provider, discovery);
    expect(merged.map((m) => ({ id: m.id, enabled: m.enabled }))).toEqual([
      { id: 'gpt-4o-mini', enabled: true },
      { id: 'gpt-5', enabled: true },
      { id: 'o3-mini', enabled: false },
    ]);

    const reasoningHtml = renderToStaticMarkup(
      <ModelInlineEditor
        draft={createModelDraftFromConfig(provider.models[1])}
        saving={false}
        onChange={noop}
        onSave={noop}
        onCancel={noop}
      />,
    );
    expect(reasoningHtml).toContain('默认思考档位');
    expect(reasoningHtml).toContain('图片输入');

    const nonReasoningHtml = renderToStaticMarkup(
      <ModelInlineEditor
        draft={createModelDraftFromConfig(provider.models[0])}
        saving={false}
        onChange={noop}
        onSave={noop}
        onCancel={noop}
      />,
    );
    expect(nonReasoningHtml).not.toContain('默认思考档位');
    expect(nonReasoningHtml).toContain('图片输入');

    // Expanded model renders inline editor right below row inside ModelsSettingsView
    const state: ModelsSettingsState = {
      ...createInitialModelsSettingsState(),
      loaded: true,
      providers: [provider],
      selectedProviderId: 'openai',
      discoveryByProvider: { openai: discovery },
    };
    const expandedHtml = renderModelsView(state, {
      expandedModelId: 'gpt-5',
      modelDraft: createModelDraftFromConfig(provider.models[1]),
    });
    expect(expandedHtml).toContain('保存参数');
    expect(expandedHtml).toContain('已启用 2 / 3');
  });
});

describe('General & connection settings tab', () => {
  it('renders plain-language status, version, home_dir and hides technical modules until expanded', async () => {
    const health: RuntimeHealth = { status: 'ok', home_dir: '/Users/dev/.eri-custom-home' };
    const capabilities: RuntimeCapabilities = {
      version: '0.3.1',
      webui_embedded: true,
      modules: ['core', 'pkg/modules/workspace', 'pkg/modules/telemetry'],
      packs: ['coding', 'inspector'],
    };

    const probeState = await probeRuntime({
      fetchHealthz: async () => health,
      fetchCapabilities: async () => capabilities,
    });

    expect(probeState.connected).toBe(true);

    // Collapsed by default: shows core user info without SQLite WAL / modules jargon
    const collapsedHtml = renderToStaticMarkup(
      <StorageSettingsView
        state={probeState}
        fallbackCapabilities={null}
        fallbackConnected={false}
        onRefresh={noop}
      />,
    );
    expect(collapsedHtml).toContain('常规与连接');
    expect(collapsedHtml).toContain('重新检查');
    expect(collapsedHtml).toContain('已连接');
    expect(collapsedHtml).toContain('v0.3.1');
    expect(collapsedHtml).toContain('/Users/<wbr/>dev/<wbr/>.eri-custom-home');
    expect(collapsedHtml).toContain('技术详情');
    expect(collapsedHtml).not.toContain('SQLite WAL');
    expect(collapsedHtml).not.toContain('pkg/modules/workspace');

    // Expanded technical details reveals modules, packs, and embedded mode
    const expandedHtml = renderToStaticMarkup(
      <StorageSettingsView
        state={probeState}
        fallbackCapabilities={null}
        fallbackConnected={false}
        onRefresh={noop}
        defaultDetailsOpen
      />,
    );
    expect(expandedHtml).toContain('core,');
    expect(expandedHtml).toContain('pkg/modules/workspace,');
    expect(expandedHtml).toContain('pkg/modules/telemetry');
    expect(expandedHtml).toContain('内嵌单二进制');

    const devModeHtml = renderToStaticMarkup(
      <StorageSettingsView
        state={{
          ...probeState,
          capabilities: { ...capabilities, webui_embedded: false },
        }}
        fallbackCapabilities={null}
        fallbackConnected={false}
        onRefresh={noop}
        defaultDetailsOpen
      />,
    );
    expect(devModeHtml).toContain('外部开发服务');
  });

  it('reports offline state cleanly when local API is unreachable', async () => {
    const probeState = await probeRuntime({
      fetchHealthz: async () => {
        throw new TypeError('Failed to fetch');
      },
      fetchCapabilities: async () => {
        throw new ApiError(503, 'runtime_closed', 'runtime closed');
      },
    });

    expect(probeState.connected).toBe(false);
    expect(probeState.healthError?.summary).toContain('本地服务');
    expect(probeState.capabilitiesError?.detail).toContain('503');

    const html = renderToStaticMarkup(
      <StorageSettingsView
        state={probeState}
        fallbackCapabilities={{
          version: '0.0.0-stale',
          webui_embedded: true,
          modules: ['stale_module'],
          packs: [],
        }}
        fallbackConnected={true}
        onRefresh={noop}
      />,
    );
    expect(html).toContain('未连接');
    expect(html).toContain('查看详情');
    expect(html).not.toContain('0.0.0-stale');
    expect(html).not.toContain('stale_module');
  });
});

describe('SettingsModal shell integration', () => {
  it('preserves zero-required-prop SettingsModal signature and clean automationPack export', () => {
    expect(automationPack.id).toBe('automation');
    expect(automationPack.settingsTab?.id).toBe('automation-timers');

    const automationHtml = renderToStaticMarkup(automationPack.settingsTab!.render());
    expect(automationHtml).not.toContain('Go Race Detector');
    expect(automationHtml).not.toContain('SQLite WAL');

    const mockWorkbench = {
      theme: 'light',
      settingsOpen: false,
      settingsInitialTab: 'models',
      closeSettings: vi.fn(),
      models: [],
      packs: [automationPack],
      enabledPacks: { coding: false, inspector: false, automation: true },
      runtimeCapabilities: null,
      runtimeConnected: false,
      notify: vi.fn(),
    } as unknown as WorkbenchStateContextValue;

    const html = renderToStaticMarkup(
      <WorkbenchStateContext.Provider value={mockWorkbench}>
        <SettingsModal />
      </WorkbenchStateContext.Provider>,
    );
    expect(typeof html).toBe('string');
  });

  it('preserves hover/active CSS states, >=24px close targets, and WCAG AA contrast in settings views', () => {
    const providers: Provider[] = [
      {
        provider_id: 'openai',
        name: 'OpenAI',
        wire_api: 'openai-completions',
        base_url: 'https://api.openai.com/v1',
        models: [{ id: 'gpt-4o', display_name: 'GPT-4o', context_window: 128000 }],
      },
      {
        provider_id: 'deepseek',
        name: 'DeepSeek',
        wire_api: 'openai-completions',
        base_url: 'https://api.deepseek.com/v1',
        models: [],
      },
    ];
    const state: ModelsSettingsState = {
      ...createInitialModelsSettingsState(),
      loaded: true,
      providers,
      selectedProviderId: 'openai',
      notice: '已保存并发现 2 个模型',
      discoveryByProvider: {
        openai: {
          provider_id: 'openai',
          merged: false,
          endpoint_url: 'https://api.openai.com/v1/models',
          used_fallback: false,
          models: [
            { raw_id: 'gpt-4o', config: { id: 'gpt-4o', display_name: 'GPT-4o', context_window: 128000 } },
            { raw_id: 'o3-mini', config: { id: 'o3-mini', display_name: 'o3 Mini', context_window: 200000 } },
          ],
        },
      },
    };

    const html = renderModelsView(state, { searchQuery: 'o3' });
    expect(html).toContain('eri-choice-card');
    expect(html).toContain('eri-text-action-danger');
    expect(html).toContain('eri-selectable-row');
    expect(html).toContain('group-hover:text-[var(--text-secondary)]');
    // No inline backgroundColor:transparent or var(--bg-input) masking hover:bg-* / :active
    expect(html).not.toContain('background-color:var(--bg-input)');
    expect(html).not.toContain('hover:bg-[var(--bg-hover)]" style="background-color:transparent');
    // Close / clear icon buttons meet >= 24px (h-6 w-6) minimum target size
    expect(html).not.toContain('h-5 w-5');
    // Readable captions and disabled model metadata avoid --text-faint text color (decorative status dots use background-color)
    expect(html).not.toMatch(/style="[^"]*(?<![a-z-])color:var\(--text-faint\)/);
  });

  it('edits thinking_level_map via PUT /thinking-map to lock user source while keeping untouched auto maps unlocked', async () => {
    const backend = createFakeRuntimeBackend();
    vi.stubGlobal('fetch', backend.fetchMock);

    backend.providers.set('gemini', {
      provider_id: 'gemini',
      name: 'Google Gemini',
      wire_api: 'google-gemini',
      base_url: 'https://generativelanguage.googleapis.com/v1beta',
      models: [
        {
          id: 'gemini-4-pro',
          display_name: 'Gemini 4 Pro',
          context_window: 1048576,
          max_output: 65536,
          supports_tools: true,
          inputs: ['text', 'image'],
          reasoning: true,
          default_thinking: 'medium',
          thinking_map_source: 'auto',
          thinking_level_map: {
            off: 'off',
            low: 'low',
            medium: 'medium',
            high: 'high',
            xhigh: null,
            max: null,
            ultra: null,
          },
        },
      ],
    });

    const controller = createSettingsController();
    await controller.load();

    // 1. Editing only display_name keeps thinking_map_source='auto' and does NOT call /thinking-map
    const baseDraft = createModelDraftFromConfig(controller.getState().providers[0].models[0]);
    const okBase = await controller.saveModel('gemini', {
      ...baseDraft,
      display_name: 'Gemini 4 Pro Custom',
    });
    expect(okBase).toBe(true);
    expect(
      backend.requests.some((r) => r.method === 'PUT' && r.path.endsWith('/thinking-map')),
    ).toBe(false);
    expect(backend.providers.get('gemini')?.models[0].thinking_map_source).toBe('auto');

    // 2. Editing xhigh mapping calls PUT /thinking-map, locks source='user', and sends null for blank tiers
    const mapDraft = createModelDraftFromConfig(controller.getState().providers[0].models[0]);
    const okMap = await controller.saveModel('gemini', {
      ...mapDraft,
      default_thinking: 'xhigh',
      thinking_level_map: {
        ...mapDraft.thinking_level_map,
        xhigh: 'XHIGH',
      },
      thinking_map_dirty: true,
    });
    expect(okMap).toBe(true);

    const thinkingReq = backend.requests.find(
      (r) => r.method === 'PUT' && r.path === '/api/providers/gemini/models/gemini-4-pro/thinking-map',
    );
    expect(thinkingReq).toBeDefined();
    expect(thinkingReq?.body).toEqual({
      thinking_level_map: {
        off: 'off',
        low: 'low',
        medium: 'medium',
        high: 'high',
        xhigh: 'XHIGH',
        max: null,
        ultra: null,
      },
    });
    const updated = backend.providers.get('gemini')?.models[0];
    expect(updated?.thinking_map_source).toBe('user');
    expect(updated?.default_thinking).toBe('xhigh');
    expect(updated?.thinking_level_map?.xhigh).toBe('XHIGH');

    // 3. Expanded ModelInlineEditor renders disclosure summary and all 7 tier inputs cleanly
    const editorHtml = renderToStaticMarkup(
      <ModelInlineEditor
        draft={createModelDraftFromConfig(updated!)}
        saving={false}
        defaultThinkingMapOpen
        onChange={noop}
        onSave={noop}
        onCancel={noop}
      />,
    );
    expect(editorHtml).toContain('思考档位映射（已启用 4 档 · 手动锁定）');
    expect(editorHtml).toContain('aria-label="思考档位映射 off"');
    expect(editorHtml).toContain('aria-label="思考档位映射 xhigh"');
    expect(editorHtml).toContain('value="XHIGH"');
    expect(editorHtml).toContain('最大 (max)（未映射）');
    expect(editorHtml).not.toContain('color:var(--text-faint)');
  });
});
