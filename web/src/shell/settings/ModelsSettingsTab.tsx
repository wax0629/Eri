import { useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react';
import type { ModelConfig } from '../../api/types';
import {
  createConnectionDraftFromProvider,
  createEmptyConnectionDraft,
  createModelDraftFromConfig,
  createSettingsController,
  getAuthCredential,
  getProviderDiscovery,
  mergeProviderModels,
  validateModelDraft,
  type ConnectionFormDraft,
  type ModelFormDraft,
  type ModelListEntry,
  type ModelsSettingsState,
  type SettingsApi,
  type SettingsController,
} from './controller';
import { ModelCatalogSection } from './ModelCatalogSection';
import { ProviderConnectionForm } from './ProviderConnectionForm';
import { ProviderSidebar } from './ProviderSidebar';

export interface ModelsSettingsTabProps {
  open: boolean;
  apiClient?: SettingsApi;
  onModelsChanged?: () => void;
  notify?: (message: string) => void;
}

export interface ModelsSettingsViewProps {
  state: ModelsSettingsState;
  isCreating: boolean;
  connectionDraft: ConnectionFormDraft;
  searchQuery: string;
  expandedModelId: string | null;
  modelDraft: ModelFormDraft | null;
  modelFormError?: string | null;
  confirmDeleteProvider: boolean;
  confirmDeleteAuth: boolean;
  onSelectProvider: (providerId: string) => void;
  onStartCreate: () => void;
  onChangeConnectionDraft: (patch: Partial<ConnectionFormDraft>) => void;
  onSubmitConnection: () => void;
  onDismissFeedback: () => void;
  onRequestDeleteProvider: (open: boolean) => void;
  onConfirmDeleteProvider: () => void;
  onRequestDeleteAuth: (open: boolean) => void;
  onConfirmDeleteAuth: () => void;
  onSearchChange: (query: string) => void;
  onToggleModel: (entry: ModelListEntry) => void;
  onToggleExpandModel: (model: ModelConfig) => void;
  onChangeModelDraft: (patch: Partial<ModelFormDraft>) => void;
  onSaveModel: () => void;
  onCancelModelEdit: () => void;
}

export function ModelsSettingsView({
  state,
  isCreating,
  connectionDraft,
  searchQuery,
  expandedModelId,
  modelDraft,
  modelFormError = null,
  confirmDeleteProvider,
  confirmDeleteAuth,
  onSelectProvider,
  onStartCreate,
  onChangeConnectionDraft,
  onSubmitConnection,
  onDismissFeedback,
  onRequestDeleteProvider,
  onConfirmDeleteProvider,
  onRequestDeleteAuth,
  onConfirmDeleteAuth,
  onSearchChange,
  onToggleModel,
  onToggleExpandModel,
  onChangeModelDraft,
  onSaveModel,
  onCancelModelEdit,
}: ModelsSettingsViewProps) {
  const effectiveCreating = isCreating || (state.loaded && state.providers.length === 0);
  const selectedProvider = effectiveCreating
    ? null
    : (state.providers.find((p) => p.provider_id === state.selectedProviderId) ?? null);
  const selectedAuth = selectedProvider
    ? getAuthCredential(state.authByProvider, selectedProvider.provider_id)
    : undefined;
  const activeDiscovery = selectedProvider
    ? getProviderDiscovery(state.discoveryByProvider, selectedProvider.provider_id)
    : undefined;
  const modelEntries = useMemo(
    () => mergeProviderModels(selectedProvider, activeDiscovery),
    [selectedProvider, activeDiscovery],
  );

  return (
    <div className="flex h-full min-h-0 flex-1 overflow-hidden">
      <ProviderSidebar
        providers={state.providers}
        authByProvider={state.authByProvider}
        selectedProviderId={selectedProvider?.provider_id ?? null}
        isCreating={effectiveCreating}
        disabled={state.busyAction !== null}
        onSelectProvider={onSelectProvider}
        onStartCreate={onStartCreate}
      />

      <div className="min-w-0 flex-1 overflow-y-auto px-6 py-4">
        {state.loading && !state.loaded ? (
          <div
            className="flex h-full items-center justify-center text-[13px]"
            style={{ color: 'var(--text-muted)' }}
          >
            正在加载模型服务配置…
          </div>
        ) : (
          <>
            <ProviderConnectionForm
              isCreating={effectiveCreating}
              provider={selectedProvider}
              auth={selectedAuth}
              draft={connectionDraft}
              busyAction={state.busyAction}
              error={state.error}
              notice={state.notice}
              confirmDeleteProvider={confirmDeleteProvider}
              confirmDeleteAuth={confirmDeleteAuth}
              onChangeDraft={onChangeConnectionDraft}
              onSubmit={onSubmitConnection}
              onDismissFeedback={onDismissFeedback}
              onRequestDeleteProvider={onRequestDeleteProvider}
              onConfirmDeleteProvider={onConfirmDeleteProvider}
              onRequestDeleteAuth={onRequestDeleteAuth}
              onConfirmDeleteAuth={onConfirmDeleteAuth}
            />

            <ModelCatalogSection
              isCreating={effectiveCreating}
              entries={modelEntries}
              searchQuery={searchQuery}
              expandedModelId={expandedModelId}
              modelDraft={modelDraft}
              modelFormError={modelFormError}
              busyAction={state.busyAction}
              busyModelId={state.busyModelId}
              onSearchChange={onSearchChange}
              onToggleModel={onToggleModel}
              onToggleExpand={onToggleExpandModel}
              onChangeModelDraft={onChangeModelDraft}
              onSaveModel={onSaveModel}
              onCancelModelEdit={onCancelModelEdit}
            />
          </>
        )}
      </div>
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

  const [isCreating, setIsCreating] = useState(false);
  const [connectionDraft, setConnectionDraft] = useState<ConnectionFormDraft>(() =>
    createEmptyConnectionDraft(),
  );
  const [searchQuery, setSearchQuery] = useState('');
  const [expandedModelId, setExpandedModelId] = useState<string | null>(null);
  const [modelDraft, setModelDraft] = useState<ModelFormDraft | null>(null);
  const [modelFormError, setModelFormError] = useState<string | null>(null);
  const [confirmDeleteProvider, setConfirmDeleteProvider] = useState(false);
  const [confirmDeleteAuth, setConfirmDeleteAuth] = useState(false);

  const syncedProviderRef = useRef<string | null>(null);

  // Sync draft when switching to a different saved provider (scrubbing any previous secret).
  useEffect(() => {
    if (!state.loaded) return;

    if (state.providers.length === 0) {
      if (!isCreating) {
        setIsCreating(true);
        if (syncedProviderRef.current !== null) {
          setConnectionDraft(createEmptyConnectionDraft());
        }
      }
      syncedProviderRef.current = null;
      return;
    }

    if (isCreating) return;

    const current = state.providers.find((p) => p.provider_id === state.selectedProviderId);
    if (current && syncedProviderRef.current !== current.provider_id) {
      syncedProviderRef.current = current.provider_id;
      setConnectionDraft(createConnectionDraftFromProvider(current));
      setSearchQuery('');
      setExpandedModelId(null);
      setModelDraft(null);
      setModelFormError(null);
      setConfirmDeleteProvider(false);
      setConfirmDeleteAuth(false);
    }
  }, [state.loaded, state.providers, state.selectedProviderId, isCreating]);

  useEffect(() => {
    if (open) {
      void controller.load();
    } else {
      // Immediately scrub any unsaved secret from memory when closing settings.
      setConnectionDraft((prev) => ({ ...prev, secret: '' }));
      setExpandedModelId(null);
      setModelDraft(null);
      setModelFormError(null);
      setConfirmDeleteProvider(false);
      setConfirmDeleteAuth(false);
      setSearchQuery('');
      setIsCreating(false);
      syncedProviderRef.current = null;
    }
    return () => {
      setConnectionDraft((prev) => ({ ...prev, secret: '' }));
    };
  }, [open, controller]);

  const handleSelectProvider = (providerId: string) => {
    controller.selectProvider(providerId);
    setIsCreating(false);
    const target = state.providers.find((p) => p.provider_id === providerId);
    syncedProviderRef.current = target?.provider_id ?? null;
    setConnectionDraft(
      target ? createConnectionDraftFromProvider(target) : createEmptyConnectionDraft(),
    );
    setSearchQuery('');
    setExpandedModelId(null);
    setModelDraft(null);
    setConfirmDeleteProvider(false);
    setConfirmDeleteAuth(false);
  };

  const handleStartCreate = () => {
    controller.clearFeedback();
    setIsCreating(true);
    syncedProviderRef.current = null;
    setConnectionDraft(createEmptyConnectionDraft());
    setSearchQuery('');
    setExpandedModelId(null);
    setModelDraft(null);
    setConfirmDeleteProvider(false);
    setConfirmDeleteAuth(false);
  };

  const handleSubmitConnection = async () => {
    const creatingNow = isCreating || (state.loaded && state.providers.length === 0);
    const result = await controller.saveAndDiscover(connectionDraft, creatingNow);
    if (result.providerSaved && result.providerId) {
      syncedProviderRef.current = result.providerId;
      setIsCreating(false);
      setConnectionDraft((prev) => ({
        ...prev,
        provider_id: result.providerId!,
        name: prev.name.trim(),
        base_url: prev.base_url.trim(),
        // Scrub plaintext secret immediately once persisted; preserve other inputs if discovery failed.
        secret: result.credentialSaved ? '' : prev.secret,
      }));
    }
  };

  const handleConfirmDeleteProvider = async () => {
    if (!state.selectedProviderId) return;
    const ok = await controller.deleteProvider(state.selectedProviderId);
    if (ok) {
      setConfirmDeleteProvider(false);
      setConfirmDeleteAuth(false);
      setExpandedModelId(null);
      setModelDraft(null);
      syncedProviderRef.current = null;
      const nextState = controller.getState();
      if (nextState.providers.length === 0) {
        setIsCreating(true);
        setConnectionDraft(createEmptyConnectionDraft());
      } else {
        const nextProvider = nextState.providers.find(
          (p) => p.provider_id === nextState.selectedProviderId,
        );
        setIsCreating(false);
        syncedProviderRef.current = nextProvider?.provider_id ?? null;
        setConnectionDraft(
          nextProvider ? createConnectionDraftFromProvider(nextProvider) : createEmptyConnectionDraft(),
        );
      }
    }
  };

  const handleConfirmDeleteAuth = async () => {
    if (!state.selectedProviderId) return;
    const ok = await controller.deleteAuth(state.selectedProviderId);
    if (ok) {
      setConfirmDeleteAuth(false);
    }
  };

  const handleToggleModel = async (entry: ModelListEntry) => {
    if (!state.selectedProviderId) return;
    if (entry.enabled) {
      const ok = await controller.disableModel(state.selectedProviderId, entry.id);
      if (ok && expandedModelId === entry.id) {
        setExpandedModelId(null);
        setModelDraft(null);
      }
    } else {
      await controller.enableModel(state.selectedProviderId, entry.config);
    }
  };

  const handleToggleExpandModel = (model: ModelConfig) => {
    controller.clearFeedback();
    setModelFormError(null);
    if (expandedModelId === model.id) {
      setExpandedModelId(null);
      setModelDraft(null);
    } else {
      setExpandedModelId(model.id);
      setModelDraft(createModelDraftFromConfig(model));
    }
  };

  const handleSaveModel = async () => {
    if (!state.selectedProviderId || !modelDraft) return;
    const validationErr = validateModelDraft(modelDraft);
    if (validationErr) {
      setModelFormError(validationErr);
      return;
    }
    setModelFormError(null);
    const ok = await controller.saveModel(state.selectedProviderId, modelDraft);
    if (ok) {
      setExpandedModelId(null);
      setModelDraft(null);
      setModelFormError(null);
    } else {
      setModelFormError(controller.getState().error?.summary ?? '保存模型参数失败。');
    }
  };

  return (
    <ModelsSettingsView
      state={state}
      isCreating={isCreating}
      connectionDraft={connectionDraft}
      searchQuery={searchQuery}
      expandedModelId={expandedModelId}
      modelDraft={modelDraft}
      modelFormError={modelFormError}
      confirmDeleteProvider={confirmDeleteProvider}
      confirmDeleteAuth={confirmDeleteAuth}
      onSelectProvider={handleSelectProvider}
      onStartCreate={handleStartCreate}
      onChangeConnectionDraft={(patch) =>
        setConnectionDraft((prev) => ({ ...prev, ...patch }))
      }
      onSubmitConnection={() => void handleSubmitConnection()}
      onDismissFeedback={() => controller.clearFeedback()}
      onRequestDeleteProvider={setConfirmDeleteProvider}
      onConfirmDeleteProvider={() => void handleConfirmDeleteProvider()}
      onRequestDeleteAuth={setConfirmDeleteAuth}
      onConfirmDeleteAuth={() => void handleConfirmDeleteAuth()}
      onSearchChange={setSearchQuery}
      onToggleModel={(entry) => void handleToggleModel(entry)}
      onToggleExpandModel={handleToggleExpandModel}
      onChangeModelDraft={(patch) => {
        setModelFormError(null);
        setModelDraft((prev) => (prev ? { ...prev, ...patch } : prev));
      }}
      onSaveModel={() => void handleSaveModel()}
      onCancelModelEdit={() => {
        setExpandedModelId(null);
        setModelDraft(null);
        setModelFormError(null);
        controller.clearFeedback();
      }}
    />
  );
}
