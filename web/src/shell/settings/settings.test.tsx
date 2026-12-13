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
import { MODELS_CHANGED_EVENT, PROVIDER_TEMPLATES } from './constants';
import {
  buildAuthInput,
  createEmptyModelDraft,
  createEmptyProviderDraft,
  createInitialModelsSettingsState,
  createSettingsController,
  getAuthCredential,
  getOrphanedAuthCredentials,
  probeRuntime,
  type ModelsSettingsState,
  type SettingsApi,
} from './controller';
import { formatSettingsError } from './errors';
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
      providerFormMode={null}
      providerDraft={createEmptyProviderDraft()}
      modelFormMode={null}
      modelDraft={createEmptyModelDraft()}
      confirmDeleteProviderId={null}
      confirmDeleteAuthProviderId={null}
      confirmDeleteModelKey={null}
      onRefresh={noop}
      onDismissFeedback={noop}
      onSelectProvider={noop}
      onOpenCreateProvider={noop}
      onOpenEditProvider={noop}
      onCancelProviderForm={noop}
      onChangeProviderDraft={noop}
      onApplyTemplate={noop}
      onSubmitProvider={noop}
      onRequestDeleteProvider={noop}
      onConfirmDeleteProvider={noop}
      onOpenAuthEditor={noop}
      onCloseAuthEditor={noop}
      onChangeAuthDraft={noop}
      onSubmitAuth={noop}
      onRequestDeleteAuth={noop}
      onConfirmDeleteAuth={noop}
      onDiscoverPreview={noop}
      onDiscoverMerge={noop}
      onCloseDiscoveryPreview={noop}
      onOpenCreateModel={noop}
      onOpenEditModel={noop}
      onCancelModelForm={noop}
      onChangeModelDraft={noop}
      onSubmitModel={noop}
      onRequestDeleteModel={noop}
      onConfirmDeleteModel={noop}
      onToggleFavorite={noop}
      onMoveFavorite={noop}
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
  let favorites: string[] = [];
  let seq = 1;
  const requests: { method: string; path: string; body: unknown }[] = [];

  function maskSecret(secret: string): string {
    if (secret.length < 16) return '****';
    return `${secret.slice(0, 3)}****${secret.slice(-4)}`;
  }

  function buildGroupedModels(): GroupedModels {
    const allEntries = new Map<string, GroupedModels['favorites'][number]>();
    const groups: GroupedModels['providers'] = [];

    for (const id of [...providers.keys()].sort()) {
      const p = providers.get(id)!;
      const entries = p.models.map((m) => {
        const entry = {
          ref: `${id}/${m.id}`,
          provider_id: id,
          spec: {
            ...m,
            provider: id,
            model: m.id,
            wire_api: m.wire_api ?? p.wire_api,
            base_url: p.base_url,
          },
        };
        allEntries.set(entry.ref, entry);
        return entry;
      });
      groups.push({
        provider_id: id,
        provider_name: p.name ?? id,
        models: entries,
      });
    }

    const favEntries = favorites
      .map((ref) => allEntries.get(ref))
      .filter((item): item is NonNullable<typeof item> => Boolean(item));
    const favSet = new Set(favEntries.map((e) => e.ref));
    for (const g of groups) {
      g.models = g.models.filter((m) => !favSet.has(m.ref));
    }

    return { favorites: favEntries, providers: groups };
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

  const discoveredByProvider: Record<string, Discovery['models']> = {
    openrouter: [
      {
        raw_id: 'openai/gpt-5',
        config: {
          id: 'openai/gpt-5',
          display_name: 'GPT-5 (OpenRouter)',
          context_window: 400000,
          max_output: 128000,
          supports_tools: true,
          reasoning: true,
          default_thinking: 'medium',
        },
      },
    ],
  };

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

    if (method === 'PUT' && path === '/api/models/favorites') {
      favorites = [...(body as { favorites: string[] }).favorites];
      return jsonResponse({ favorites });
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
            { error: { code: 'auth_not_configured', message: 'credential secret is empty', details: { field: 'key' } } },
            422,
          );
        }
        const envMatch = secret.match(/^\$\{([A-Z0-9_]+)\}$/);
        const view: AuthCredentialView = envMatch
          ? {
              provider: id,
              type: inputBody.type,
              ...(inputBody.type === 'api_key' && inputBody.header ? { header: inputBody.header } : {}),
              configured: false,
              env_vars: [envMatch[1]],
            }
          : {
              provider: id,
              type: inputBody.type,
              ...(inputBody.type === 'api_key' && inputBody.header ? { header: inputBody.header } : {}),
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
      const merge = Boolean((body as { merge?: boolean } | undefined)?.merge);
      const discovered = discoveredByProvider[id] ?? [];
      if (merge) {
        const merged = [...p.models];
        for (const item of discovered) {
          if (!merged.some((m) => m.id === item.config.id)) {
            merged.push(item.config);
          }
        }
        providers.set(id, { ...p, models: merged });
      }
      return jsonResponse({
        provider_id: id,
        merged: merge,
        endpoint_url: `${p.base_url ?? 'https://api.example.com'}/models`,
        used_fallback: false,
        models: discovered,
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
          spec: { ...cfg, provider: providerId, model: modelId, wire_api: p.wire_api, base_url: p.base_url },
        });
      }
      if (method === 'DELETE') {
        providers.set(providerId, { ...p, models: p.models.filter((m) => m.id !== modelId) });
        favorites = favorites.filter((ref) => ref !== `${providerId}/${modelId}`);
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
        favorites = favorites.filter((ref) => !ref.startsWith(`${id}/`));
        return jsonResponse({ deleted: true, provider_id: id });
      }
    }

    return jsonResponse({ error: { code: 'not_found', message: `unhandled ${method} ${path}` } }, 404);
  });

  return { fetchMock, requests, providers, auth };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('Settings models & auth end-to-end lifecycle', () => {
  it('covers empty start -> add provider -> API key & ${ENV_VAR} (zero plaintext) -> discover -> slash model -> favorites -> delete', async () => {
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

    // 1. Empty initial load — never mixes mock models
    expect(await controller.load()).toBe(true);
    expect(controller.getState().providers).toEqual([]);
    expect(controller.getState().groupedModels.favorites).toEqual([]);
    expect(renderModelsView(controller.getState())).toContain('尚未配置任何模型 Provider');

    // 2. Add OpenRouter (OpenAI compatible) provider from template
    const openrouterTpl = PROVIDER_TEMPLATES.find((t) => t.key === 'openai-compat')!;
    expect(
      await controller.saveProvider(
        {
          provider_id: openrouterTpl.provider_id,
          name: openrouterTpl.name,
          wire_api: openrouterTpl.wire_api,
          base_url: openrouterTpl.base_url,
        },
        'create',
      ),
    ).toBe(true);
    expect(controller.getState().selectedProviderId).toBe('openrouter');
    expect(onModelsChanged).toHaveBeenCalledTimes(1);
    expect(dispatchedEvents).toEqual([MODELS_CHANGED_EVENT]);

    // 3. Save plaintext API key -> immediately cleared from state & zero plaintext in DOM (#5 §3.2 #9)
    const rawSecret = 'sk-or-v1-super-secret-plaintext-9a2b';
    controller.openAuthEditor('openrouter');
    controller.updateAuthDraft({ type: 'bearer', secret: rawSecret });
    expect(await controller.saveAuth('openrouter')).toBe(true);

    const afterAuthState = controller.getState();
    expect(afterAuthState.authEditorOpen).toBe(false);
    expect(afterAuthState.authDraft.secret).toBe('');
    expect(afterAuthState.authByProvider.openrouter).toMatchObject({
      provider: 'openrouter',
      type: 'bearer',
      configured: true,
      masked_value: 'sk-****9a2b',
    });
    expect(JSON.stringify(afterAuthState)).not.toContain(rawSecret);

    const authHtml = renderModelsView(afterAuthState);
    expect(authHtml).toContain('sk-****9a2b');
    expect(authHtml).not.toContain(rawSecret);
    expect(onModelsChanged).toHaveBeenCalledTimes(2);

    // 4. Switch to ${ENV_VAR} placeholder (unset env -> configured: false)
    controller.openAuthEditor('openrouter');
    controller.updateAuthDraft({ type: 'bearer', secret: '${OPENROUTER_API_KEY}' });
    expect(await controller.saveAuth('openrouter')).toBe(true);
    expect(controller.getState().authDraft.secret).toBe('');
    expect(controller.getState().authByProvider.openrouter).toMatchObject({
      configured: false,
      env_vars: ['OPENROUTER_API_KEY'],
    });
    const envHtml = renderModelsView(controller.getState());
    expect(envHtml).toContain('环境变量未生效');
    expect(envHtml).toContain('${OPENROUTER_API_KEY}');

    // 5. Free discovery preview (merge=false) -> populates preview without mutating models.json
    const changedBeforePreview = onModelsChanged.mock.calls.length;
    expect(await controller.discoverModels('openrouter', false)).toBe(true);
    expect(controller.getState().discoveryPreview?.models).toHaveLength(1);
    expect(controller.getState().providers[0].models).toHaveLength(0);
    expect(onModelsChanged).toHaveBeenCalledTimes(changedBeforePreview);
    expect(renderModelsView(controller.getState())).toContain('免费发现预览 · 1 个模型');

    // 6. Discovery merge (merge=true) -> writes models & fires eri:models-changed
    expect(await controller.discoverModels('openrouter', true)).toBe(true);
    expect(controller.getState().discoveryPreview).toBeNull();
    expect(controller.getState().providers[0].models.map((m) => m.id)).toEqual(['openai/gpt-5']);
    expect(onModelsChanged).toHaveBeenCalledTimes(changedBeforePreview + 1);

    // 7. Manually add a model with '/' -> path is URL-encoded with encodeURIComponent
    expect(
      await controller.saveModel(
        'openrouter',
        {
          id: 'anthropic/claude-sonnet-4',
          display_name: 'Claude Sonnet 4',
          context_window: '200000',
          max_output: '64000',
          supports_tools: true,
          reasoning: true,
          default_thinking: 'high',
        },
        'create',
      ),
    ).toBe(true);
    const putModelReq = backend.requests.find(
      (r) => r.method === 'PUT' && r.path.includes('/models/anthropic%2Fclaude-sonnet-4'),
    );
    expect(putModelReq).toBeDefined();

    // 7b. Editing an existing model preserves untouched fields like thinking_map_source & pricing
    const currentProv = backend.providers.get('openrouter')!;
    backend.providers.set('openrouter', {
      ...currentProv,
      models: currentProv.models.map((m) =>
        m.id === 'anthropic/claude-sonnet-4'
          ? {
              ...m,
              thinking_map_source: 'user',
              thinking_level_map: { high: 'high', xhigh: null },
              pricing: { source: 'configured', input_uncached_per_1m: 3, output_per_1m: 15 },
            }
          : m,
      ),
    });
    await controller.load('openrouter');
    expect(
      await controller.saveModel(
        'openrouter',
        {
          id: 'anthropic/claude-sonnet-4',
          display_name: 'Claude Sonnet 4 (Edited)',
          context_window: '200000',
          max_output: '64000',
          supports_tools: true,
          reasoning: true,
          default_thinking: 'medium',
        },
        'edit',
      ),
    ).toBe(true);
    const editedModel = controller
      .getState()
      .providers.find((p) => p.provider_id === 'openrouter')!
      .models.find((m) => m.id === 'anthropic/claude-sonnet-4')!;
    expect(editedModel.display_name).toBe('Claude Sonnet 4 (Edited)');
    expect(editedModel.thinking_map_source).toBe('user');
    expect(editedModel.pricing?.input_uncached_per_1m).toBe(3);

    // 8. Creating duplicate provider_id is blocked to avoid wiping existing models; editing preserves models & compat
    expect(
      await controller.saveProvider(
        {
          provider_id: 'openrouter',
          name: 'Duplicate',
          wire_api: 'openai-completions',
          base_url: 'https://openrouter.ai/api/v1',
        },
        'create',
      ),
    ).toBe(false);
    expect(controller.getState().error).toContain('已存在');
    expect(backend.providers.get('openrouter')!.models).toHaveLength(2);

    backend.providers.set('openrouter', {
      ...backend.providers.get('openrouter')!,
      compat: { supports_store: false },
    });
    await controller.load('openrouter');
    expect(
      await controller.saveProvider(
        {
          provider_id: 'openrouter',
          name: 'OpenRouter Relay',
          wire_api: 'openai-completions',
          base_url: 'https://openrouter.ai/api/v1',
        },
        'edit',
      ),
    ).toBe(true);
    const updatedProvider = controller.getState().providers.find((p) => p.provider_id === 'openrouter')!;
    expect(updatedProvider.name).toBe('OpenRouter Relay');
    expect(updatedProvider.models).toHaveLength(2);
    expect(updatedProvider.compat).toEqual({ supports_store: false });

    // 9. Toggle & reorder Favorites
    expect(await controller.toggleFavorite('openrouter/openai/gpt-5')).toBe(true);
    expect(await controller.toggleFavorite('openrouter/anthropic/claude-sonnet-4')).toBe(true);
    expect(controller.getState().groupedModels.favorites.map((f) => f.ref)).toEqual([
      'openrouter/openai/gpt-5',
      'openrouter/anthropic/claude-sonnet-4',
    ]);
    expect(await controller.moveFavorite('openrouter/anthropic/claude-sonnet-4', 'up')).toBe(true);
    expect(controller.getState().groupedModels.favorites.map((f) => f.ref)).toEqual([
      'openrouter/anthropic/claude-sonnet-4',
      'openrouter/openai/gpt-5',
    ]);
    expect(renderModelsView(controller.getState())).toContain('置顶收藏 (2)');

    // 10. Delete Auth, Delete slash Model, Delete Provider
    expect(await controller.deleteAuth('openrouter')).toBe(true);
    expect(controller.getState().authByProvider.openrouter).toBeUndefined();

    expect(await controller.deleteModel('openrouter', 'anthropic/claude-sonnet-4')).toBe(true);
    const delModelReq = backend.requests.find(
      (r) => r.method === 'DELETE' && r.path.includes('/models/anthropic%2Fclaude-sonnet-4'),
    );
    expect(delModelReq).toBeDefined();
    expect(controller.getState().groupedModels.favorites.map((f) => f.ref)).toEqual([
      'openrouter/openai/gpt-5',
    ]);

    expect(await controller.deleteProvider('openrouter')).toBe(true);
    expect(controller.getState().providers).toEqual([]);
    expect(controller.getState().groupedModels.favorites).toEqual([]);
    expect(dispatchedEvents.length).toBe(onModelsChanged.mock.calls.length);
  });

  it('clears unsaved secret draft immediately when switching providers or closing editor', async () => {
    const backend = createFakeRuntimeBackend();
    vi.stubGlobal('fetch', backend.fetchMock);
    const controller = createSettingsController();

    await controller.saveProvider(
      { provider_id: 'anthropic', name: 'Anthropic', wire_api: 'anthropic-messages', base_url: 'https://api.anthropic.com' },
      'create',
    );
    await controller.saveProvider(
      { provider_id: 'openai', name: 'OpenAI', wire_api: 'openai-responses', base_url: 'https://api.openai.com/v1' },
      'create',
    );

    controller.openAuthEditor('openai');
    controller.updateAuthDraft({ secret: 'sk-unsaved-ephemeral-123456' });
    controller.selectProvider('anthropic');
    expect(controller.getState().authDraft.secret).toBe('');
    expect(controller.getState().authEditorOpen).toBe(false);

    controller.openAuthEditor('anthropic');
    controller.updateAuthDraft({ secret: 'sk-ant-ephemeral-999999' });
    controller.clearSecretMemory();
    expect(controller.getState().authDraft.secret).toBe('');
    expect(controller.getState().authEditorOpen).toBe(false);
  });
});

describe('ApiError mapping and error feedback', () => {
  it('formats 400, 409, 422, 429, 502, 503 and transport errors accurately without leaking secrets', async () => {
    expect(
      formatSettingsError(
        new ApiError(400, 'invalid_input', 'base_url must be http or https', { field: 'base_url' }),
        '添加 Provider',
      ),
    ).toContain('Base URL（base_url）');

    expect(
      formatSettingsError(new ApiError(409, 'conflict', 'provider modified concurrently'), '合并发现模型'),
    ).toContain('409 conflict');

    expect(
      formatSettingsError(new ApiError(422, 'auth_not_configured', 'secret is empty'), '免费发现模型'),
    ).toContain('422 auth_not_configured');

    expect(
      formatSettingsError(new ApiError(429, 'rate_limited', 'too many requests'), '免费发现模型'),
    ).toContain('429 rate_limited');

    expect(
      formatSettingsError(new ApiError(502, 'upstream_error', 'upstream 401 unauthorized'), '免费发现模型'),
    ).toContain('502 upstream_error');

    expect(
      formatSettingsError(new ApiError(503, 'runtime_closed', 'runtime closed'), '加载配置'),
    ).toContain('503');

    expect(formatSettingsError(new TypeError('Failed to fetch'), '加载配置')).toContain('eri serve');

    const secretAttempt = 'sk-never-echo-this-secret-value';
    const stubApi: SettingsApi = {
      listProviders: async () => ({ providers: [] }),
      getModels: async () => ({ favorites: [], providers: [] }),
      listAuth: async () => ({ credentials: [] }),
      putProvider: async () => {
        throw new ApiError(400, 'invalid_input', 'bad provider', { field: 'provider_id' });
      },
      deleteProvider: async () => ({ deleted: true, provider_id: 'a' }),
      putAuth: async () => {
        throw new ApiError(422, 'auth_not_configured', 'credential secret is empty');
      },
      deleteAuth: async () => ({ deleted: true, provider: 'a' }),
      discoverModels: async (_, merge) => {
        if (merge) throw new ApiError(409, 'conflict', 'provider modified');
        throw new ApiError(502, 'upstream_error', 'upstream rejected request');
      },
      putModel: async () => {
        throw new ApiError(400, 'invalid_input', 'bad model');
      },
      deleteModel: async () => ({ deleted: true, provider_id: 'a', model_id: 'm' }),
      setFavorites: async () => ({ favorites: [] }),
    };

    const controller = createSettingsController({ apiClient: stubApi });

    // Client-side validation catches invalid provider_id and non-http base_url
    expect(
      await controller.saveProvider(
        { provider_id: 'bad/id', name: 'Bad', wire_api: 'openai-responses', base_url: '' },
        'create',
      ),
    ).toBe(false);
    expect(controller.getState().error).toContain('斜杠');

    expect(
      await controller.saveProvider(
        { provider_id: 'valid', name: 'Valid', wire_api: 'openai-responses', base_url: 'ftp://example.com' },
        'create',
      ),
    ).toBe(false);
    expect(controller.getState().error).toContain('http://');

    // Failed putAuth displays 422 message and never leaks attempted secret
    expect(
      await controller.saveAuth('openai', { type: 'bearer', secret: secretAttempt, header: '', prefix: '' }),
    ).toBe(false);
    expect(controller.getState().error).toContain('422 auth_not_configured');
    expect(controller.getState().error).not.toContain(secretAttempt);

    // 502 on preview and 409 on merge
    expect(await controller.discoverModels('openai', false)).toBe(false);
    expect(controller.getState().error).toContain('502 upstream_error');

    expect(await controller.discoverModels('openai', true)).toBe(false);
    expect(controller.getState().error).toContain('409 conflict');
  });

  it('preserves trailing space in custom API key prefix, handles prototype-named provider IDs, and clears auth drafts on refresh provider switch', async () => {
    // 1. Custom API key prefix keeps trailing delimiter whitespace verbatim
    expect(
      buildAuthInput({
        type: 'api_key',
        secret: 'sk-custom-123',
        header: ' Authorization ',
        prefix: 'Bearer ',
      }),
    ).toEqual({
      type: 'api_key',
      key: 'sk-custom-123',
      header: 'Authorization',
      prefix: 'Bearer ',
    });
    expect(
      buildAuthInput({
        type: 'api_key',
        secret: 'sk-custom-123',
        header: 'x-api-key',
        prefix: '',
      }),
    ).toEqual({
      type: 'api_key',
      key: 'sk-custom-123',
      header: 'x-api-key',
    });

    // 2. Prototype property names like 'constructor' do not trigger false credential presence
    const backend = createFakeRuntimeBackend();
    vi.stubGlobal('fetch', backend.fetchMock);
    const controller = createSettingsController();
    expect(
      await controller.saveProvider(
        {
          provider_id: 'constructor',
          name: 'Constructor Provider',
          wire_api: 'openai-responses',
          base_url: 'https://api.example.com/v1',
        },
        'create',
      ),
    ).toBe(true);
    expect(getAuthCredential(controller.getState().authByProvider, 'constructor')).toBeUndefined();
    const constructorHtml = renderModelsView(controller.getState());
    expect(constructorHtml).toContain('配置凭据');
    expect(constructorHtml).not.toContain('更换凭据');

    // Add a second provider, open auth draft for 'constructor', then remotely remove 'constructor'
    expect(
      await controller.saveProvider(
        {
          provider_id: 'backup',
          name: 'Backup Provider',
          wire_api: 'anthropic-messages',
          base_url: 'https://api.anthropic.com',
        },
        'create',
      ),
    ).toBe(true);
    controller.selectProvider('constructor');
    controller.openAuthEditor('constructor');
    controller.updateAuthDraft({ secret: 'sk-for-constructor-only' });
    expect(controller.getState().authEditorOpen).toBe(true);

    // Refresh while 'constructor' still exists preserves the open draft
    expect(await controller.load()).toBe(true);
    expect(controller.getState().selectedProviderId).toBe('constructor');
    expect(controller.getState().authEditorOpen).toBe(true);
    expect(controller.getState().authDraft.secret).toBe('sk-for-constructor-only');

    // Remotely delete 'constructor' and refresh -> selection falls back to 'backup', draft is scrubbed
    backend.providers.delete('constructor');
    expect(await controller.load()).toBe(true);
    expect(controller.getState().selectedProviderId).toBe('backup');
    expect(controller.getState().authEditorOpen).toBe(false);
    expect(controller.getState().authDraft.secret).toBe('');
  });

  it('guards favorites against stale overwrite when post-write reload fails and exposes orphaned credentials after provider deletion', async () => {
    const providerA: Provider = {
      provider_id: 'alpha',
      name: 'Alpha',
      wire_api: 'openai-responses',
      base_url: 'https://alpha.example.com/v1',
      models: [
        { id: 'm1', display_name: 'Model 1', supports_tools: true, reasoning: false },
        { id: 'm2', display_name: 'Model 2', supports_tools: true, reasoning: false },
      ],
    };
    const providerB: Provider = {
      provider_id: 'beta',
      name: 'Beta',
      wire_api: 'anthropic-messages',
      base_url: 'https://beta.example.com',
      models: [],
    };

    const providers = [providerA, providerB];
    const authList: AuthCredentialView[] = [
      { provider: 'alpha', type: 'bearer', configured: true, masked_value: 'sk-a...1111' },
      { provider: 'beta', type: 'api_key', configured: true, header: 'x-api-key', masked_value: 'sk-b...2222' },
    ];
    let savedFavorites: string[] = [];
    let failNextGetModels = false;
    const setFavoritesCalls: string[][] = [];

    const mockApi: SettingsApi = {
      listProviders: async () => ({ providers: providers.map((p) => ({ ...p })) }),
      getModels: async () => {
        if (failNextGetModels) {
          failNextGetModels = false;
          throw new ApiError(500, 'internal_error', 'temporary read error');
        }
        return {
          favorites: savedFavorites.map((ref) => ({
            ref,
            provider_id: 'alpha',
            spec: {
              provider: 'alpha',
              model: ref.slice('alpha/'.length),
              display_name: ref,
              wire_api: 'openai-responses' as const,
            },
          })),
          providers: [],
        };
      },
      listAuth: async () => ({ credentials: authList.map((c) => ({ ...c })) }),
      putProvider: async (_id, body) => ({ provider_id: 'alpha', ...body, models: body.models ?? [] }),
      deleteProvider: async (id) => {
        const idx = providers.findIndex((p) => p.provider_id === id);
        if (idx >= 0) providers.splice(idx, 1);
        return { deleted: true, provider_id: id };
      },
      putAuth: async (id) => ({ provider: id, type: 'bearer', configured: true, masked_value: 'sk-x...9999' }),
      deleteAuth: async (id) => {
        const idx = authList.findIndex((c) => c.provider === id);
        if (idx >= 0) authList.splice(idx, 1);
        return { deleted: true, provider: id };
      },
      discoverModels: async (id) => ({
        provider_id: id,
        merged: false,
        endpoint_url: 'https://alpha.example.com/v1/models',
        used_fallback: false,
        models: [],
      }),
      putModel: async (id, name) => ({
        provider_id: id,
        model: { id: name },
        spec: { provider: id, model: name, wire_api: 'openai-responses' as const },
      }),
      deleteModel: async (id, name) => ({ deleted: true, provider_id: id, model_id: name }),
      setFavorites: async (favorites) => {
        setFavoritesCalls.push([...favorites]);
        savedFavorites = [...favorites];
        return { favorites: [...favorites] };
      },
    };

    const controller = createSettingsController({ apiClient: mockApi });
    expect(await controller.load()).toBe(true);

    // 1. Write favorite A succeeds, but post-write reload fails -> stale guard activates
    failNextGetModels = true;
    expect(await controller.toggleFavorite('alpha/m1')).toBe(false);
    expect(savedFavorites).toEqual(['alpha/m1']);
    expect(controller.getState().favoritesSyncStale).toBe(true);
    expect(controller.getState().notice).toBeNull();
    expect(controller.getState().error).toContain('刷新');

    // Subsequent favorite attempt is blocked instead of overwriting ['alpha/m1'] with ['alpha/m2']
    expect(await controller.toggleFavorite('alpha/m2')).toBe(false);
    expect(setFavoritesCalls).toEqual([['alpha/m1']]);

    // After manual refresh succeeds, stale guard clears and toggling m2 preserves m1
    expect(await controller.load()).toBe(true);
    expect(controller.getState().favoritesSyncStale).toBe(false);
    expect(await controller.toggleFavorite('alpha/m2')).toBe(true);
    expect(savedFavorites).toEqual(['alpha/m1', 'alpha/m2']);

    // 2. Delete provider 'alpha' while its auth remains -> orphaned credential renders & can be cleared
    expect(await controller.deleteProvider('alpha')).toBe(true);
    expect(controller.getState().selectedProviderId).toBe('beta');
    expect(controller.getState().notice).toContain('孤立凭据');
    const orphans = getOrphanedAuthCredentials(
      controller.getState().providers,
      controller.getState().authByProvider,
    );
    expect(orphans.map((c) => c.provider)).toEqual(['alpha']);

    const orphanHtml = renderModelsView(controller.getState());
    expect(orphanHtml).toContain('未关联的孤立凭据（1）');
    expect(orphanHtml).toContain('sk-a...1111');

    // Deleting orphaned credential keeps 'beta' selected and removes orphan section
    expect(await controller.deleteAuth('alpha')).toBe(true);
    expect(controller.getState().selectedProviderId).toBe('beta');
    expect(
      getOrphanedAuthCredentials(controller.getState().providers, controller.getState().authByProvider),
    ).toEqual([]);
  });
});

describe('WAL & Sync real runtime probe tab', () => {
  it('probes /healthz and /api/capabilities and renders real home_dir, version, modules and webui_embedded', async () => {
    const health: RuntimeHealth = { status: 'ok', home_dir: '/Users/dev/.eri-custom-home' };
    const capabilities: RuntimeCapabilities = {
      version: '0.3.1',
      webui_embedded: true,
      modules: ['core', 'pkg/ext/coding', 'pkg/ext/telemetry'],
      packs: ['coding', 'inspector'],
    };

    const probeState = await probeRuntime({
      fetchHealthz: async () => health,
      fetchCapabilities: async () => capabilities,
    });

    expect(probeState.connected).toBe(true);
    expect(probeState.health).toEqual(health);
    expect(probeState.capabilities).toEqual(capabilities);

    const html = renderToStaticMarkup(
      <StorageSettingsView
        state={probeState}
        fallbackCapabilities={null}
        fallbackConnected={false}
        onRefresh={noop}
      />,
    );
    expect(html).toContain('/Users/dev/.eri-custom-home');
    expect(html).toContain('v0.3.1');
    expect(html).toContain('core, pkg/ext/coding, pkg/ext/telemetry');
    expect(html).toContain('true · 单二进制内嵌 (-tags embedweb)');
    expect(html).not.toContain('.runtime/state.db');
    expect(html).not.toContain('$0 Cassette');

    const devModeHtml = renderToStaticMarkup(
      <StorageSettingsView
        state={{
          ...probeState,
          capabilities: { ...capabilities, webui_embedded: false },
        }}
        fallbackCapabilities={null}
        fallbackConnected={false}
        onRefresh={noop}
      />,
    );
    expect(devModeHtml).toContain('false · 外部开发服务 (!embedweb)');
  });

  it('reports offline state and probe failures cleanly when local API is unreachable', async () => {
    const probeState = await probeRuntime({
      fetchHealthz: async () => {
        throw new TypeError('Failed to fetch');
      },
      fetchCapabilities: async () => {
        throw new ApiError(503, 'runtime_closed', 'runtime closed');
      },
    });

    expect(probeState.connected).toBe(false);
    expect(probeState.healthError).toContain('eri serve');
    expect(probeState.capabilitiesError).toContain('503');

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
    expect(html).toContain('离线（未检测到本地 API）');
    expect(html).toContain('未获取（需连接本地 Runtime）');
    expect(html).not.toContain('0.0.0-stale');
    expect(html).not.toContain('stale_module');
  });
});

describe('SettingsModal shell integration', () => {
  it('preserves zero-required-prop SettingsModal signature and automationPack export', () => {
    expect(automationPack.id).toBe('automation');
    expect(automationPack.settingsTab?.id).toBe('automation-timers');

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

    // Also verify default state renders clean loading/empty view with zero mock models
    const initialHtml = renderModelsView(createInitialModelsSettingsState());
    expect(initialHtml).toContain('模型与协议配置');
    expect(initialHtml).not.toContain('Claude 3.7 Sonnet');
  });
});
