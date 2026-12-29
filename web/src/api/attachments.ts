import { ApiError, formatApiError, type ApiErrorCode, type ApiErrorMessageMap } from './transport';
import type { GroupedModels, UploadedAttachment } from './types';

export type { UploadedAttachment };

export const ATTACHMENT_URI_PREFIX = 'eri-attachment://';
export const MAX_ATTACHMENT_BYTES = 10 * 1024 * 1024;
export const MAX_ATTACHMENTS_PER_MESSAGE = 5;
export const ALLOWED_IMAGE_MIME_TYPES = [
  'image/png',
  'image/jpeg',
  'image/webp',
  'image/gif',
] as const;

export type AllowedImageMime = (typeof ALLOWED_IMAGE_MIME_TYPES)[number];
export const IMAGE_FILE_ACCEPT = ALLOWED_IMAGE_MIME_TYPES.join(',');
export const IMAGE_INPUT_UNSUPPORTED_CODE = 'image_input_unsupported';
export const IMAGE_INPUT_UNSUPPORTED_MESSAGE =
  '当前模型不支持图片输入，请切换支持视觉的模型或移除图片';

const ATTACHMENT_ID_RE = /^[0-9a-f]{64}$/;
const ALLOWED_MIME_SET: ReadonlySet<string> = new Set(ALLOWED_IMAGE_MIME_TYPES);

export type ImageValidationResult =
  | { ok: true; mime: AllowedImageMime }
  | { ok: false; code: 'unsupported_media_type' | 'invalid_input' | 'request_too_large'; message: string };

const ATTACHMENT_ERROR_MESSAGES: ApiErrorMessageMap = {
  unsupported_media_type: '仅支持 PNG、JPEG、WebP、GIF 图片格式',
  request_too_large: '单张图片不能超过 10 MiB',
  invalid_input: (error) => error.message || '图片参数无效',
  [IMAGE_INPUT_UNSUPPORTED_CODE]: IMAGE_INPUT_UNSUPPORTED_MESSAGE,
};

export function normalizeImageMime(raw?: string | null): AllowedImageMime | null {
  if (!raw) return null;
  const mediaType = raw.split(';', 1)[0]?.trim().toLowerCase() ?? '';
  return ALLOWED_MIME_SET.has(mediaType) ? (mediaType as AllowedImageMime) : null;
}

export function validateImageFile(file: Pick<Blob, 'type' | 'size'>): ImageValidationResult {
  const mime = normalizeImageMime(file.type);
  if (!mime) return { ok: false, code: 'unsupported_media_type', message: '仅支持 PNG、JPEG、WebP、GIF 图片格式' };
  if (!Number.isFinite(file.size) || file.size <= 0) return { ok: false, code: 'invalid_input', message: '图片文件内容为空' };
  if (file.size > MAX_ATTACHMENT_BYTES) return { ok: false, code: 'request_too_large', message: '单张图片不能超过 10 MiB' };
  return { ok: true, mime };
}

export function parseAttachmentId(uri?: string | null): string | null {
  if (!uri || !uri.startsWith(ATTACHMENT_URI_PREFIX)) return null;
  const id = uri.slice(ATTACHMENT_URI_PREFIX.length);
  return ATTACHMENT_ID_RE.test(id) ? id : null;
}

export function resolveAttachmentUrl(uri?: string | null): string | null {
  const id = parseAttachmentId(uri);
  return id ? `/api/attachments/${id}` : null;
}

export function formatAttachmentError(error: unknown, fallback = '上传图片失败'): string {
  return formatApiError(error, fallback, ATTACHMENT_ERROR_MESSAGES);
}

export function modelSupportsImageInput(
  modelId: string,
  groupedModels?: GroupedModels,
  fallbackModels?: ReadonlyArray<{ id: string; inputs?: string[] }>,
): boolean {
  let inputs: string[] | undefined;
  if (modelId) {
    const allCatalog = [
      ...(groupedModels?.favorites ?? []),
      ...(groupedModels?.providers ?? []).flatMap((g) => g.models ?? []),
    ];
    inputs = allCatalog.find((e) => e.ref === modelId)?.spec.inputs
      ?? fallbackModels?.find((m) => m.id === modelId)?.inputs;
  }
  // Empty or omitted inputs remain permissive to match backend P3 contract for legacy stubs.
  if (!Array.isArray(inputs) || inputs.length === 0) return true;
  return inputs.some((item) => item.trim().toLowerCase() === 'image');
}

export async function uploadAttachment(
  body: Blob | ArrayBuffer,
  options?: { mime?: string; signal?: AbortSignal },
): Promise<UploadedAttachment> {
  const size = body instanceof Blob ? body.size : body.byteLength;
  const checked = validateImageFile({ type: options?.mime ?? (body instanceof Blob ? body.type : ''), size });
  if (!checked.ok) {
    const status = checked.code === 'unsupported_media_type' ? 415 : checked.code === 'request_too_large' ? 413 : 400;
    throw new ApiError(status, checked.code, checked.message);
  }

  const response = await fetch('/api/attachments', {
    method: 'POST',
    credentials: 'same-origin',
    headers: new Headers({ Accept: 'application/json', 'Content-Type': checked.mime }),
    body,
    signal: options?.signal,
  });
  options?.signal?.throwIfAborted();

  if (!response.ok) {
    const error = (await response.json().catch(() => null))?.error;
    throw new ApiError(
      response.status,
      (error?.code ?? 'http_error') as ApiErrorCode,
      error?.message ?? `HTTP ${response.status}`,
      error?.details,
    );
  }

  const payload = (await response.json()) as Partial<UploadedAttachment> | null;
  options?.signal?.throwIfAborted();
  const id = typeof payload?.id === 'string' ? payload.id : '';
  const url = typeof payload?.url === 'string' ? payload.url : '';
  if (!ATTACHMENT_ID_RE.test(id) || parseAttachmentId(url) !== id) {
    throw new ApiError(500, 'internal_error', '服务端返回的附件响应无效');
  }
  return {
    id,
    url,
    mime: normalizeImageMime(payload?.mime) ?? checked.mime,
    size_bytes: typeof payload?.size_bytes === 'number' ? payload.size_bytes : size,
  };
}

export const attachmentsApi = { upload: uploadAttachment };
export type AttachmentsApi = typeof attachmentsApi;
