import { describe, expect, it } from 'vitest';
import {
  ApiError,
  buildQueryString,
  encodePathSegment,
  formatApiError,
  getApiErrorCode,
  isApiError,
  isApiErrorCode,
  isApiErrorStatus,
} from './transport';

describe('api/errors and transport helpers', () => {
  it('validates and encodes path segments', () => {
    expect(encodePathSegment('ses_1')).toBe('ses_1');
    expect(encodePathSegment('a/b c')).toBe('a%2Fb%20c');
    expect(() => encodePathSegment('')).toThrow(TypeError);
    expect(() => encodePathSegment('.')).toThrow(TypeError);
    expect(() => encodePathSegment('..')).toThrow(TypeError);
  });

  it('builds query strings while preserving falsy primitives and optionally omitting empty strings', () => {
    expect(buildQueryString({})).toBe('');
    expect(
      buildQueryString({
        offset: 0,
        staged: false,
        empty: '',
        missing: undefined,
        nil: null,
      })
    ).toBe('?offset=0&staged=false&empty=');
    expect(
      buildQueryString(
        { path: 'a.ts', session_id: '', staged: false },
        { omitEmpty: true }
      )
    ).toBe('?path=a.ts&staged=false');
  });

  it('matches error codes and statuses via shared guards', () => {
    const err = new ApiError(409, 'worktree_dirty', 'dirty');
    expect(isApiError(err)).toBe(true);
    expect(isApiError(new Error('plain'))).toBe(false);
    expect(getApiErrorCode(err)).toBe('worktree_dirty');
    expect(getApiErrorCode('nope')).toBeNull();
    expect(isApiErrorCode(err, 'worktree_exists', 'worktree_dirty')).toBe(true);
    expect(isApiErrorCode(err, 'not_found')).toBe(false);
    expect(isApiErrorStatus(err, 409)).toBe(true);
    expect(isApiErrorStatus(err, 409, 'worktree_dirty')).toBe(true);
    expect(isApiErrorStatus(err, 409, 'conflict')).toBe(false);
    expect(isApiErrorStatus(err, 422, 'worktree_dirty')).toBe(false);

    const exhaustedErr = new ApiError(422, 'context_exhausted', 'context window full');
    expect(isApiErrorStatus(exhaustedErr, 422, 'context_exhausted')).toBe(true);
    expect(isApiErrorCode(exhaustedErr, 'context_exhausted')).toBe(true);
  });

  it('formats standard and overridden API errors with safe fallback', () => {
    expect(formatApiError(new ApiError(401, 'auth_not_configured', 'no key'), '失败')).toContain(
      '尚未配置凭据'
    );
    expect(
      formatApiError(
        new ApiError(403, 'forbidden', 'outside', { reason: 'path_escape' }),
        '读取失败'
      )
    ).toBe('目标路径超出当前工作区根目录范围');
    expect(
      formatApiError(new ApiError(409, 'conflict', ''), '更新失败')
    ).toBe('数据版本已变更，请重试');
    expect(
      formatApiError(new ApiError(422, 'invalid_input', 'bad branch'), '创建失败', {
        invalid_input: (e, fb) => `${fb}(${e.message})`,
      })
    ).toBe('创建失败(bad branch)');
    expect(formatApiError(new Error('network down'), '请求失败')).toBe('请求失败：network down');
    expect(formatApiError(null, '请求失败')).toBe('请求失败');
  });

  it('safely ignores Object.prototype keys when formatting unknown error codes', () => {
    for (const protoKey of ['valueOf', 'toString', 'constructor', '__proto__']) {
      const err = new ApiError(500, protoKey as never, 'server boom');
      expect(formatApiError(err, '请求失败')).toBe('请求失败：server boom');
      expect(formatApiError(err, '请求失败', { conflict: 'custom' })).toBe('请求失败：server boom');

      const emptyMsgErr = new ApiError(500, protoKey as never, '');
      expect(formatApiError(emptyMsgErr, '请求失败')).toBe('请求失败');
      expect(formatApiError(emptyMsgErr, '请求失败', {})).toBe('请求失败');
    }
  });
});
