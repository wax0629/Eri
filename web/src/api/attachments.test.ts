import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  formatAttachmentError,
  IMAGE_INPUT_UNSUPPORTED_CODE,
  IMAGE_INPUT_UNSUPPORTED_MESSAGE,
  MAX_ATTACHMENT_BYTES,
  modelSupportsImageInput,
  normalizeImageMime,
  parseAttachmentId,
  resolveAttachmentUrl,
  uploadAttachment,
  validateImageFile,
} from './attachments';
import { ApiError } from './client';
import type { GroupedModels } from './types';

const VALID_ID = 'a'.repeat(64);
const VALID_URI = `eri-attachment://${VALID_ID}`;

describe('attachments API client & validators', () => {
  afterEach(() => vi.restoreAllMocks());

  it('normalizes and validates allowed image MIME types and size limits', () => {
    expect(normalizeImageMime('IMAGE/PNG; charset=binary')).toBe('image/png');
    expect(normalizeImageMime('image/jpeg')).toBe('image/jpeg');
    expect(normalizeImageMime('image/webp')).toBe('image/webp');
    expect(normalizeImageMime('image/gif')).toBe('image/gif');
    expect(normalizeImageMime('image/svg+xml')).toBeNull();
    expect(normalizeImageMime('application/pdf')).toBeNull();

    expect(validateImageFile({ type: 'image/png', size: MAX_ATTACHMENT_BYTES })).toEqual({ ok: true, mime: 'image/png' });
    expect(validateImageFile({ type: 'image/svg+xml', size: 128 })).toMatchObject({ ok: false, code: 'unsupported_media_type' });
    expect(validateImageFile({ type: 'image/png', size: 0 })).toMatchObject({ ok: false, code: 'invalid_input' });
    expect(validateImageFile({ type: 'image/jpeg', size: MAX_ATTACHMENT_BYTES + 1 })).toMatchObject({ ok: false, code: 'request_too_large' });
  });

  it('parses and resolves only canonical 64-hex eri-attachment URIs', () => {
    expect(parseAttachmentId(VALID_URI)).toBe(VALID_ID);
    expect(resolveAttachmentUrl(VALID_URI)).toBe(`/api/attachments/${VALID_ID}`);
    for (const bad of ['', 'eri-attachment://short', `eri-attachment://${'A'.repeat(64)}`, `eri-attachment://../${VALID_ID.slice(3)}`, 'https://example.com/a.png', 'javascript:alert(1)']) {
      expect(parseAttachmentId(bad)).toBeNull();
      expect(resolveAttachmentUrl(bad)).toBeNull();
    }
  });

  it('checks model image capability from groupedModels and fallback models', () => {
    const grouped: GroupedModels = {
      favorites: [{ ref: 'openai/gpt-5', provider_id: 'openai', spec: { provider: 'openai', model: 'gpt-5', wire_api: 'openai-responses', inputs: ['text', 'image'] } }],
      providers: [{
        provider_id: 'deepseek',
        provider_name: 'DeepSeek',
        models: [
          { ref: 'deepseek/deepseek-chat', provider_id: 'deepseek', spec: { provider: 'deepseek', model: 'deepseek-chat', wire_api: 'openai-completions', inputs: ['text'] } },
          { ref: 'deepseek/legacy', provider_id: 'deepseek', spec: { provider: 'deepseek', model: 'legacy', wire_api: 'openai-completions' } },
        ],
      }],
    };
    expect(modelSupportsImageInput('openai/gpt-5', grouped)).toBe(true);
    expect(modelSupportsImageInput('deepseek/deepseek-chat', grouped)).toBe(false);
    expect(modelSupportsImageInput('deepseek/legacy', grouped)).toBe(true);
    expect(modelSupportsImageInput('local/text-only', undefined, [{ id: 'local/text-only', inputs: ['text'] }])).toBe(false);
    expect(modelSupportsImageInput('local/empty', undefined, [{ id: 'local/empty', inputs: [] }])).toBe(true);
  });

  it('uploads raw image binary to POST /api/attachments and maps errors cleanly', async () => {
    const fetchMock = vi.fn().mockResolvedValueOnce(Response.json({ id: VALID_ID, url: VALID_URI, mime: 'image/png', size_bytes: 4 }));
    vi.stubGlobal('fetch', fetchMock);

    const blob = new Blob([new Uint8Array([137, 80, 78, 71])], { type: 'image/png' });
    expect(await uploadAttachment(blob)).toEqual({ id: VALID_ID, url: VALID_URI, mime: 'image/png', size_bytes: 4 });
    const [path, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(path).toBe('/api/attachments');
    expect(init.method).toBe('POST');
    expect(init.credentials).toBe('same-origin');
    expect(new Headers(init.headers).get('Content-Type')).toBe('image/png');
    expect(init.body).toBe(blob);

    await expect(uploadAttachment(new Blob(['<svg/>'], { type: 'image/svg+xml' }))).rejects.toMatchObject({ status: 415, code: 'unsupported_media_type' });
    expect(fetchMock).toHaveBeenCalledTimes(1);

    fetchMock.mockResolvedValueOnce(Response.json({ error: { code: 'request_too_large', message: 'too big' } }, { status: 413 }));
    await expect(uploadAttachment(blob)).rejects.toMatchObject({ status: 413, code: 'request_too_large' });
    expect(formatAttachmentError(new ApiError(422, IMAGE_INPUT_UNSUPPORTED_CODE as never, 'unsupported'))).toBe(IMAGE_INPUT_UNSUPPORTED_MESSAGE);
  });
});
