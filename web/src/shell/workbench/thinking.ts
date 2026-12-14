import type { GroupedModels, ModelSpec, ThinkingLevel, ThinkingMap } from '../../api/types';
import type { ModelOption } from '../../types/eri';

export const THINKING_LEVEL_ORDER: readonly ThinkingLevel[] = [
  'off',
  'low',
  'medium',
  'high',
  'xhigh',
  'max',
  'ultra',
];

export const THINKING_LEVEL_LABELS: Record<ThinkingLevel, string> = {
  off: 'Off',
  low: 'Low',
  medium: 'Medium',
  high: 'High',
  xhigh: 'XHigh',
  max: 'Max',
  ultra: 'Ultra',
};

export interface ThinkingCapability {
  reasoning?: boolean;
  default_thinking?: ThinkingLevel;
  thinking_level_map?: ThinkingMap;
}

const THINKING_RANK: Record<ThinkingLevel, number> = {
  off: 0,
  low: 1,
  medium: 2,
  high: 3,
  xhigh: 4,
  max: 5,
  ultra: 6,
};

export function isValidThinkingLevel(value: unknown): value is ThinkingLevel {
  return typeof value === 'string' && value in THINKING_RANK;
}

export function getThinkingLevelLabel(level: ThinkingLevel): string {
  return THINKING_LEVEL_LABELS[level] ?? level;
}

export function findModelThinkingCapability(
  modelRef: string | undefined,
  groupedModels?: GroupedModels,
  models?: ModelOption[]
): ThinkingCapability | null {
  if (!modelRef) return null;

  const lookupInCatalog = (entries: { ref: string; spec: ModelSpec }[]): ModelSpec | null => {
    for (const entry of entries) {
      if (entry.ref === modelRef) return entry.spec;
    }
    return null;
  };

  if (groupedModels) {
    const favMatch = lookupInCatalog(groupedModels.favorites ?? []);
    if (favMatch) return favMatch;
    for (const group of groupedModels.providers ?? []) {
      const match = lookupInCatalog(group.models ?? []);
      if (match) return match;
    }
    const slashIdx = modelRef.indexOf('/');
    const bare = slashIdx >= 0 ? modelRef.slice(slashIdx + 1) : modelRef;
    for (const group of groupedModels.providers ?? []) {
      for (const entry of group.models ?? []) {
        if (entry.ref.endsWith(`/${bare}`)) return entry.spec;
      }
    }
  }

  if (models) {
    const matched = models.find((m) => m.id === modelRef);
    if (matched) {
      return {
        reasoning: matched.reasoning,
        default_thinking: matched.defaultThinking,
        thinking_level_map: matched.thinkingLevelMap,
      };
    }
  }

  return null;
}

export function getAvailableThinkingLevels(cap: ThinkingCapability | null | undefined): ThinkingLevel[] {
  if (!cap?.reasoning || !cap.thinking_level_map) return [];
  const levels: ThinkingLevel[] = [];
  for (const level of THINKING_LEVEL_ORDER) {
    const mapped = cap.thinking_level_map[level];
    if (typeof mapped === 'string' && mapped.trim().length > 0) {
      levels.push(level);
    }
  }
  return levels;
}

export function hasSelectableThinkingLevels(cap: ThinkingCapability | null | undefined): boolean {
  const available = getAvailableThinkingLevels(cap);
  return available.some((level) => level !== 'off');
}

/**
 * Mirrors backend pkg/core/model.ClampThinkingLevel so the UI previews and aligns
 * thinking tiers consistently with runtime execution.
 */
export function clampThinkingLevel(
  cap: ThinkingCapability | null | undefined,
  desired?: ThinkingLevel | ''
): ThinkingLevel {
  if (!cap?.reasoning) return 'off';
  let effective: ThinkingLevel = isValidThinkingLevel(desired)
    ? desired
    : isValidThinkingLevel(cap.default_thinking)
      ? cap.default_thinking
      : 'off';

  if (effective === 'off') return 'off';

  const map = cap.thinking_level_map;
  if (!map) return 'off';

  for (let rank = THINKING_RANK[effective]; rank >= 1; rank -= 1) {
    const candidate = THINKING_LEVEL_ORDER[rank];
    const mapped = map[candidate];
    if (typeof mapped === 'string' && mapped.trim().length > 0) {
      return candidate;
    }
  }
  return 'off';
}

/**
 * Computes the aligned session thinking_level when switching to targetCap:
 * - '' (follow default) stays '' so it tracks the new model's default_thinking.
 * - Switching to a non-reasoning model clears to ''.
 * - Supported explicit tiers are preserved; unsupported/higher tiers clamp down
 *   to the highest supported tier on the target model.
 */
export function alignThinkingLevelForModel(
  current: ThinkingLevel | '' | undefined,
  targetCap: ThinkingCapability | null | undefined
): ThinkingLevel | '' {
  if (!current || !isValidThinkingLevel(current)) return '';
  if (!hasSelectableThinkingLevels(targetCap)) return '';

  const available = getAvailableThinkingLevels(targetCap);
  if (available.includes(current)) return current;
  if (current === 'off') return '';

  const clamped = clampThinkingLevel(targetCap, current);
  if (available.includes(clamped)) return clamped;
  return '';
}
