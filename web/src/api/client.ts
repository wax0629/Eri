export interface RuntimeCapabilities {
  version: string;
  webui_embedded: boolean;
  modules: string[];
  packs: string[];
}

export interface RuntimeHealth {
  status: string;
  home_dir: string;
}

export async function fetchCapabilities(
  signal?: AbortSignal
): Promise<RuntimeCapabilities> {
  const res = await fetch('/api/capabilities', {
    method: 'GET',
    headers: { Accept: 'application/json' },
    signal,
  });
  if (!res.ok) {
    throw new Error(`GET /api/capabilities failed (${res.status})`);
  }
  return (await res.json()) as RuntimeCapabilities;
}

export async function fetchHealthz(signal?: AbortSignal): Promise<RuntimeHealth> {
  const res = await fetch('/healthz', {
    method: 'GET',
    headers: { Accept: 'application/json' },
    signal,
  });
  if (!res.ok) {
    throw new Error(`GET /healthz failed (${res.status})`);
  }
  return (await res.json()) as RuntimeHealth;
}
