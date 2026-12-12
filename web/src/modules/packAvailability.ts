import type { PackDefinition, WorkbenchStateContextValue } from '../types/eri';

export function isPackReady(pack: PackDefinition, modules?: string[]): boolean {
  return pack.backendModules.every((name) => Array.isArray(modules) && modules.includes(name));
}

// Project preferences synchronously so no slot can start a lazy import before discovery.
export function gateWorkbench(state: WorkbenchStateContextValue): WorkbenchStateContextValue {
  const modules = state.runtimeCapabilities?.modules;
  const enabledPacks = { ...state.enabledPacks };
  const ready = new Set(state.packs.filter((pack) => isPackReady(pack, modules)).map((p) => p.id));
  for (const pack of state.packs) {
    enabledPacks[pack.id] = ready.has(pack.id) && state.enabledPacks[pack.id];
  }
  return {
    ...state,
    enabledPacks,
    togglePack(id, enabled) {
      if (ready.has(id)) state.togglePack(id, enabled);
    },
    applyPackPreset(preset) {
      if (preset === 'minimal_core' || ready.size === state.packs.length) {
        state.applyPackPreset(preset);
      }
    },
    inspectActionInFiles(actionId, path) {
      if (enabledPacks.coding) state.inspectActionInFiles(actionId, path);
    },
  };
}
