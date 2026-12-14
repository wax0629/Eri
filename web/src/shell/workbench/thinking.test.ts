import { describe, expect, it } from 'vitest';
import type { GroupedModels } from '../../api/types';
import {
  alignThinkingLevelForModel,
  clampThinkingLevel,
  findModelThinkingCapability,
  getAvailableThinkingLevels,
  hasSelectableThinkingLevels,
} from './thinking';

const REASONING_FULL = {
  reasoning: true,
  default_thinking: 'medium' as const,
  thinking_level_map: {
    off: 'none',
    low: 'low',
    medium: 'medium',
    high: 'high',
    xhigh: 'xhigh',
    max: null,
  },
};

const REASONING_LOW_CAP = {
  reasoning: true,
  default_thinking: 'low' as const,
  thinking_level_map: {
    low: 'low',
    medium: 'medium',
  },
};

const PLAIN_MODEL = {
  reasoning: false,
  default_thinking: 'off' as const,
  thinking_level_map: {
    low: 'low',
  },
};

const REASONING_NO_MAP = {
  reasoning: true,
  default_thinking: 'medium' as const,
  thinking_level_map: {
    off: 'none',
    low: '',
    high: null,
  },
};

describe('thinking capability helpers', () => {
  it('extracts available tiers strictly in canonical order and ignores null/blank mappings', () => {
    expect(getAvailableThinkingLevels(REASONING_FULL)).toEqual([
      'off',
      'low',
      'medium',
      'high',
      'xhigh',
    ]);
    expect(hasSelectableThinkingLevels(REASONING_FULL)).toBe(true);
    expect(getAvailableThinkingLevels(PLAIN_MODEL)).toEqual([]);
    expect(hasSelectableThinkingLevels(PLAIN_MODEL)).toBe(false);
    expect(getAvailableThinkingLevels(REASONING_NO_MAP)).toEqual(['off']);
    expect(hasSelectableThinkingLevels(REASONING_NO_MAP)).toBe(false);
  });

  it('mirrors backend ClampThinkingLevel for defaults, clamping, and non-reasoning models', () => {
    expect(clampThinkingLevel(REASONING_FULL, '')).toBe('medium');
    expect(clampThinkingLevel(REASONING_FULL, 'ultra')).toBe('xhigh');
    expect(clampThinkingLevel(REASONING_FULL, 'off')).toBe('off');
    expect(clampThinkingLevel(REASONING_LOW_CAP, 'high')).toBe('medium');
    expect(clampThinkingLevel(PLAIN_MODEL, 'high')).toBe('off');
    expect(clampThinkingLevel(REASONING_NO_MAP, 'high')).toBe('off');
  });

  it('aligns session thinking_level across model switches safely', () => {
    // Follow-default stays '' across any model switch.
    expect(alignThinkingLevelForModel('', REASONING_FULL)).toBe('');
    expect(alignThinkingLevelForModel('', PLAIN_MODEL)).toBe('');

    // Preserves supported tier.
    expect(alignThinkingLevelForModel('low', REASONING_LOW_CAP)).toBe('low');

    // Clamps down higher tier to target ceiling.
    expect(alignThinkingLevelForModel('xhigh', REASONING_LOW_CAP)).toBe('medium');

    // Clears 'off' to '' when target model does not map 'off'.
    expect(alignThinkingLevelForModel('off', REASONING_LOW_CAP)).toBe('');

    // Clears explicit tier to '' when switching to a non-reasoning model.
    expect(alignThinkingLevelForModel('high', PLAIN_MODEL)).toBe('');
    expect(alignThinkingLevelForModel('high', REASONING_NO_MAP)).toBe('');
  });

  it('resolves model capability from groupedModels with fallback to flat ModelOption[]', () => {
    const grouped: GroupedModels = {
      favorites: [],
      providers: [
        {
          provider_id: 'openai',
          provider_name: 'OpenAI',
          models: [
            {
              ref: 'openai/gpt-5',
              provider_id: 'openai',
              spec: {
                provider: 'openai',
                model: 'gpt-5',
                wire_api: 'openai-responses',
                ...REASONING_FULL,
              },
            },
          ],
        },
      ],
    };

    expect(findModelThinkingCapability('openai/gpt-5', grouped)).toMatchObject({
      reasoning: true,
      default_thinking: 'medium',
    });
    expect(findModelThinkingCapability('gpt-5', grouped)).toMatchObject({
      reasoning: true,
      default_thinking: 'medium',
    });
    expect(
      findModelThinkingCapability('custom/m1', undefined, [
        {
          id: 'custom/m1',
          label: 'M1',
          provider: 'custom',
          wireProtocol: 'OpenAI Responses',
          contextWindow: '128K',
          reasoning: true,
          defaultThinking: 'high',
          thinkingLevelMap: { high: 'high' },
        },
      ])
    ).toMatchObject({
      reasoning: true,
      default_thinking: 'high',
    });
  });
});
