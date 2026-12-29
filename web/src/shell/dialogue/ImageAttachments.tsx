import { useCallback, useEffect, useMemo, useRef, useState, type DragEvent, type KeyboardEvent } from 'react';
import * as Dialog from '@radix-ui/react-dialog';
import { AlertCircle, ChevronLeft, ChevronRight, Loader2, RotateCw, X } from 'lucide-react';
import {
  formatAttachmentError,
  MAX_ATTACHMENTS_PER_MESSAGE,
  resolveAttachmentUrl,
  uploadAttachment,
  validateImageFile,
  type UploadedAttachment,
} from '../../api/attachments';
import type { MessageAttachment } from '../../types/eri';

export interface DraftImageAttachment {
  localId: string;
  name: string;
  mime: string;
  sizeBytes: number;
  previewUrl: string;
  ownsObjectUrl: boolean;
  status: 'uploading' | 'ready' | 'error';
  uploaded?: UploadedAttachment;
  errorMessage?: string;
  file?: File;
}

export interface LightboxImageItem {
  src: string;
  alt: string;
  mime?: string;
}

export function revokeAttachmentUrls(items: ReadonlyArray<DraftImageAttachment>): void {
  if (typeof URL === 'undefined' || typeof URL.revokeObjectURL !== 'function') return;
  for (const item of items) {
    if (item.ownsObjectUrl && item.previewUrl) URL.revokeObjectURL(item.previewUrl);
  }
}

export function extractPastedImageFiles(dt: DataTransfer | null): File[] {
  if (!dt) return [];
  const fromItems = Array.from(dt.items ?? [])
    .filter((it) => it.kind === 'file')
    .map((it) => it.getAsFile())
    .filter((f): f is File => Boolean(f && f.type.toLowerCase().startsWith('image/')));
  return fromItems.length > 0
    ? fromItems
    : Array.from(dt.files ?? []).filter((f) => f.type.toLowerCase().startsWith('image/'));
}

const hasDraggedFiles = (dt: DataTransfer | null): boolean =>
  Boolean(dt && ((dt.files && dt.files.length > 0) || Array.from(dt.types ?? []).includes('Files')));

export function useFileDropZone(
  onDropFiles: (files: File[]) => void,
  options?: { stopPropagation?: boolean; onReset?: () => void },
) {
  const [dragging, setDragging] = useState(false);
  const depthRef = useRef(0);
  const reset = useCallback(() => {
    depthRef.current = 0;
    setDragging(false);
  }, []);

  const handlers = {
    onDragEnter: (e: DragEvent<HTMLDivElement>) => {
      if (!hasDraggedFiles(e.dataTransfer)) return;
      e.preventDefault();
      depthRef.current += 1;
      setDragging(true);
    },
    onDragOver: (e: DragEvent<HTMLDivElement>) => {
      if (!hasDraggedFiles(e.dataTransfer)) return;
      e.preventDefault();
      e.dataTransfer.dropEffect = 'copy';
    },
    onDragLeave: (e: DragEvent<HTMLDivElement>) => {
      if (!hasDraggedFiles(e.dataTransfer)) return;
      depthRef.current = Math.max(0, depthRef.current - 1);
      if (depthRef.current === 0) setDragging(false);
    },
    onDrop: (e: DragEvent<HTMLDivElement>) => {
      const files = Array.from(e.dataTransfer?.files ?? []);
      if (files.length === 0 && !hasDraggedFiles(e.dataTransfer)) return;
      e.preventDefault();
      if (options?.stopPropagation) e.stopPropagation();
      reset();
      options?.onReset?.();
      if (files.length > 0) onDropFiles(files);
    },
  };
  return { dragging, reset, handlers };
}

function setMapEntry<T>(prev: Record<string, T>, key: string, value: T | undefined): Record<string, T> {
  if (value === undefined) {
    if (!(key in prev)) return prev;
    const copy = { ...prev };
    delete copy[key];
    return copy;
  }
  return prev[key] === value ? prev : { ...prev, [key]: value };
}

export function useDraftImageAttachments(draftKey: string, currentModelId: string) {
  const [byKey, setByKey] = useState<Record<string, DraftImageAttachment[]>>({});
  const [noticeByKey, setNoticeByKey] = useState<Record<string, string>>({});
  const [serverUnsupportedByKey, setServerUnsupportedByKey] = useState<Record<string, boolean>>({});
  const activeKeyRef = useRef(draftKey);
  activeKeyRef.current = draftKey;
  const byKeyRef = useRef(byKey);
  const seqRef = useRef(0);
  const controllersRef = useRef<Map<string, AbortController>>(new Map());
  const prevModelByKeyRef = useRef<Record<string, string>>({});

  const abortAndRevoke = useCallback((items: ReadonlyArray<DraftImageAttachment>) => {
    for (const item of items) {
      controllersRef.current.get(item.localId)?.abort();
      controllersRef.current.delete(item.localId);
    }
    revokeAttachmentUrls(items);
  }, []);

  useEffect(() => {
    const controllers = controllersRef.current;
    return () => {
      for (const ctrl of controllers.values()) ctrl.abort();
      controllers.clear();
      for (const list of Object.values(byKeyRef.current)) revokeAttachmentUrls(list);
    };
  }, []);

  const updateFor = useCallback(
    (key: string, updater: (prev: DraftImageAttachment[]) => DraftImageAttachment[]) => {
      setByKey((prevMap) => {
        const nextList = updater(prevMap[key] ?? []);
        const nextMap = setMapEntry(prevMap, key, nextList.length > 0 ? nextList : undefined);
        byKeyRef.current = nextMap;
        return nextMap;
      });
    },
    [],
  );

  const setNoticeFor = useCallback((key: string, msg: string) => setNoticeByKey((p) => setMapEntry(p, key, msg || undefined)), []);
  const setServerUnsupportedFor = useCallback((key: string, flag: boolean) => setServerUnsupportedByKey((p) => setMapEntry(p, key, flag ? true : undefined)), []);

  useEffect(() => {
    const prev = prevModelByKeyRef.current[draftKey];
    prevModelByKeyRef.current[draftKey] = currentModelId;
    if (prev !== undefined && prev !== currentModelId) setServerUnsupportedFor(draftKey, false);
  }, [draftKey, currentModelId, setServerUnsupportedFor]);

  const startUpload = useCallback(
    (originKey: string, item: DraftImageAttachment) => {
      if (!item.file) return;
      controllersRef.current.get(item.localId)?.abort();
      const ctrl = new AbortController();
      controllersRef.current.set(item.localId, ctrl);
      const release = () => {
        if (controllersRef.current.get(item.localId) === ctrl) controllersRef.current.delete(item.localId);
      };
      void uploadAttachment(item.file, { mime: item.mime, signal: ctrl.signal }).then(
        (uploaded) => {
          release();
          if (ctrl.signal.aborted) return;
          updateFor(originKey, (prev) =>
            prev.map((a) =>
              a.localId === item.localId
                ? { ...a, status: 'ready', uploaded, mime: uploaded.mime, sizeBytes: uploaded.size_bytes, previewUrl: a.previewUrl || resolveAttachmentUrl(uploaded.url) || '', errorMessage: undefined }
                : a,
            ),
          );
        },
        (err: unknown) => {
          release();
          if (ctrl.signal.aborted) return;
          updateFor(originKey, (prev) =>
            prev.map((a) => (a.localId === item.localId ? { ...a, status: 'error', errorMessage: formatAttachmentError(err) } : a)),
          );
        },
      );
    },
    [updateFor],
  );

  const addFiles = useCallback(
    (files: File[]) => {
      if (files.length === 0) return;
      const originKey = activeKeyRef.current;
      const existing = byKeyRef.current[originKey] ?? [];
      let remaining = Math.max(0, MAX_ATTACHMENTS_PER_MESSAGE - existing.length);
      const accepted: DraftImageAttachment[] = [];
      let firstError = '';

      for (const file of files) {
        const checked = validateImageFile(file);
        if (!checked.ok) { firstError ||= checked.message; continue; }
        if (remaining <= 0) { firstError ||= `单条消息最多附加 ${MAX_ATTACHMENTS_PER_MESSAGE} 张图片`; continue; }
        remaining -= 1;
        const previewUrl = typeof URL !== 'undefined' && typeof URL.createObjectURL === 'function' ? URL.createObjectURL(file) : '';
        accepted.push({
          localId: `img-${++seqRef.current}`,
          name: file.name || '粘贴图片',
          mime: checked.mime,
          sizeBytes: file.size,
          previewUrl,
          ownsObjectUrl: Boolean(previewUrl),
          status: 'uploading',
          file,
        });
      }

      setNoticeFor(originKey, firstError);
      if (accepted.length === 0) return;
      byKeyRef.current = { ...byKeyRef.current, [originKey]: [...existing, ...accepted] };
      updateFor(originKey, (prev) => [...prev, ...accepted]);
      for (const item of accepted) startUpload(originKey, item);
    },
    [setNoticeFor, startUpload, updateFor],
  );

  const remove = useCallback(
    (localId: string) => {
      const key = activeKeyRef.current;
      const existing = byKeyRef.current[key] ?? [];
      const removed = existing.find((a) => a.localId === localId);
      if (removed) abortAndRevoke([removed]);
      updateFor(key, (prev) => prev.filter((a) => a.localId !== localId));
      if (existing.length <= 1) {
        setServerUnsupportedFor(key, false);
        setNoticeFor(key, '');
      }
    },
    [abortAndRevoke, setNoticeFor, setServerUnsupportedFor, updateFor],
  );

  const clearCurrent = useCallback(() => {
    const key = activeKeyRef.current;
    abortAndRevoke(byKeyRef.current[key] ?? []);
    updateFor(key, () => []);
    setServerUnsupportedFor(key, false);
    setNoticeFor(key, '');
  }, [abortAndRevoke, setNoticeFor, setServerUnsupportedFor, updateFor]);

  const retry = useCallback(
    (localId: string) => {
      const key = activeKeyRef.current;
      const target = (byKeyRef.current[key] ?? []).find((a) => a.localId === localId);
      if (!target?.file) return;
      const retrying: DraftImageAttachment = { ...target, status: 'uploading', errorMessage: undefined };
      updateFor(key, (prev) => prev.map((a) => (a.localId === localId ? retrying : a)));
      startUpload(key, retrying);
    },
    [startUpload, updateFor],
  );

  const attachments = useMemo(() => byKey[draftKey] ?? [], [byKey, draftKey]);
  return { attachments, notice: noticeByKey[draftKey] ?? '', serverUnsupported: Boolean(serverUnsupportedByKey[draftKey]), addFiles, remove, clearCurrent, retry, updateFor, setNoticeFor, setServerUnsupportedFor };
}

export function ComposerImageStrip({
  attachments,
  onRemove,
  onRetry,
  onPreview,
}: {
  attachments: DraftImageAttachment[];
  onRemove: (localId: string) => void;
  onRetry: (localId: string) => void;
  onPreview: (localId: string) => void;
}) {
  if (attachments.length === 0) return null;
  return (
    <div data-testid="composer-image-strip" className="flex items-center gap-2 overflow-x-auto px-3.5 pt-3 pb-1">
      {attachments.map((att, idx) => {
        const isUploading = att.status === 'uploading';
        const isError = att.status === 'error';
        return (
          <div key={att.localId} data-testid="composer-image-item" data-attachment-status={att.status} className="relative shrink-0 pt-1.5 pr-1.5">
            <button
              type="button"
              onClick={() => att.previewUrl && onPreview(att.localId)}
              disabled={!att.previewUrl}
              aria-label={`预览待发送图片 ${att.name || idx + 1}`}
              title={isError ? att.errorMessage || '上传失败' : att.name || '点击查看大图'}
              className="eri-pressable relative block h-14 w-14 overflow-hidden rounded-md focus:outline-none"
              style={{ backgroundColor: 'var(--bg-subtle)', border: `1px solid ${isError ? 'var(--status-danger-border)' : 'var(--border-default)'}` }}
            >
              {att.previewUrl ? (
                <img src={att.previewUrl} alt={att.name || `待发送图片 ${idx + 1}`} className="h-full w-full object-cover" draggable={false} />
              ) : (
                <span className="flex h-full w-full items-center justify-center text-[11px]" style={{ color: 'var(--text-muted)' }}>图片</span>
              )}
              {isUploading && (
                <span className="absolute inset-0 flex items-center justify-center" style={{ backgroundColor: 'var(--bg-overlay)' }}>
                  <Loader2 size={16} className="eri-run-ring" style={{ color: 'var(--btn-primary-text)' }} aria-label="正在上传图片" />
                </span>
              )}
              {isError && (
                <span className="absolute inset-x-0 bottom-0 px-1 py-0.5 text-center text-[10px] leading-tight" style={{ backgroundColor: 'var(--status-danger-bg)', color: 'var(--status-danger-text)' }}>
                  失败
                </span>
              )}
            </button>
            {isError && att.file && (
              <button
                type="button"
                onClick={() => onRetry(att.localId)}
                aria-label={`重试上传 ${att.name || `图片 ${idx + 1}`}`}
                title="重试上传"
                className="eri-pressable-icon absolute bottom-0.5 right-2 inline-flex h-6 w-6 items-center justify-center rounded-full hover:bg-[var(--bg-hover)]"
                style={{ backgroundColor: 'var(--bg-elevated)', border: '1px solid var(--border-default)', color: 'var(--text-primary)' }}
              >
                <RotateCw size={12} />
              </button>
            )}
            <button
              type="button"
              onClick={() => onRemove(att.localId)}
              aria-label={`移除图片 ${att.name || idx + 1}`}
              title="移除图片"
              className="eri-pressable-icon absolute top-0 right-0 inline-flex h-6 w-6 items-center justify-center rounded-full hover:bg-[var(--bg-hover)]"
              style={{ backgroundColor: 'var(--bg-elevated)', border: '1px solid var(--border-default)', color: 'var(--text-secondary)' }}
            >
              <X size={12} />
            </button>
          </div>
        );
      })}
    </div>
  );
}

export function MessageImageGrid({ attachments, onPreview }: { attachments: MessageAttachment[]; onPreview: (index: number) => void }) {
  if (attachments.length === 0) return null;
  const isSingle = attachments.length === 1;
  return (
    <div data-testid="message-image-grid" className={isSingle ? 'flex justify-end' : 'flex flex-wrap justify-end gap-1.5'}>
      {attachments.map((att, idx) => (
        <button
          key={`${att.id}:${idx}`}
          type="button"
          data-testid="message-image-thumb"
          data-attachment-id={att.id}
          onClick={() => onPreview(idx)}
          aria-label={`放大查看图片 ${idx + 1}`}
          title="点击查看大图"
          className={`eri-pressable block overflow-hidden rounded-md focus:outline-none ${isSingle ? 'max-h-[220px] max-w-[260px]' : 'h-20 w-20 shrink-0'}`}
          style={{ backgroundColor: 'var(--bg-canvas)', border: '1px solid var(--border-subtle)' }}
        >
          <img
            src={att.src}
            alt={att.name || `消息图片 ${idx + 1}`}
            loading="lazy"
            className={isSingle ? 'block max-h-[220px] max-w-[260px] object-contain' : 'block h-full w-full object-cover'}
          />
        </button>
      ))}
    </div>
  );
}

export function ImageNoticeBanner({
  testId, tone, message, actionLabel, onAction, secondaryActionLabel, onSecondaryAction, onDismiss,
}: {
  testId: string;
  tone: 'warning' | 'danger' | 'neutral';
  message: string;
  actionLabel?: string;
  onAction?: () => void;
  secondaryActionLabel?: string;
  onSecondaryAction?: () => void;
  onDismiss?: () => void;
}) {
  const palette =
    tone === 'danger'
      ? { bg: 'var(--status-danger-bg)', border: 'var(--status-danger-border)', text: 'var(--status-danger-text)' }
      : tone === 'warning'
        ? { bg: 'var(--status-warning-bg)', border: 'var(--status-warning-border)', text: 'var(--status-warning-text)' }
        : { bg: 'var(--bg-code)', border: 'var(--border-default)', text: 'var(--text-secondary)' };

  return (
    <div
      role={tone === 'neutral' ? 'status' : 'alert'}
      data-testid={testId}
      className="flex flex-wrap items-center justify-between gap-2 rounded-xl px-3.5 py-2 text-[12px]"
      style={{ backgroundColor: palette.bg, border: `1px solid ${palette.border}`, color: palette.text }}
    >
      <div className="flex min-w-0 flex-1 items-center gap-2">
        {tone !== 'neutral' && <AlertCircle size={14} className="shrink-0" />}
        <span className="min-w-0 break-words">{message}</span>
      </div>
      {(actionLabel || secondaryActionLabel || onDismiss) && (
        <div className="flex shrink-0 items-center gap-1.5">
          {actionLabel && onAction && (
            <button type="button" onClick={onAction} className="eri-pressable inline-flex h-6 items-center rounded-md px-2 text-[12px] font-medium hover:bg-[var(--bg-hover)]" style={{ color: 'var(--text-primary)' }}>
              <span className="leading-none">{actionLabel}</span>
            </button>
          )}
          {secondaryActionLabel && onSecondaryAction && (
            <button type="button" onClick={onSecondaryAction} className="eri-pressable inline-flex h-6 items-center rounded-md px-2 text-[12px] hover:bg-[var(--bg-hover)]" style={{ color: 'var(--text-secondary)' }}>
              <span className="leading-none">{secondaryActionLabel}</span>
            </button>
          )}
          {onDismiss && (
            <button type="button" onClick={onDismiss} aria-label="关闭提示" className="eri-pressable-icon inline-flex h-6 w-6 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]" style={{ color: palette.text }}>
              <X size={12} />
            </button>
          )}
        </div>
      )}
    </div>
  );
}

export function ImageLightboxDialog({
  open, images, index, onIndexChange, onOpenChange,
}: {
  open: boolean;
  images: LightboxImageItem[];
  index: number;
  onIndexChange: (index: number) => void;
  onOpenChange: (open: boolean) => void;
}) {
  const contentRef = useRef<HTMLDivElement | null>(null);
  const safeIndex = images.length > 0 ? Math.min(Math.max(0, index), images.length - 1) : 0;
  const current = images[safeIndex];
  const hasMultiple = images.length > 1;
  const step = (delta: number) => hasMultiple && onIndexChange((safeIndex + delta + images.length) % images.length);
  const handleKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    if (e.key === 'ArrowLeft') { e.preventDefault(); step(-1); }
    else if (e.key === 'ArrowRight') { e.preventDefault(); step(1); }
  };

  return (
    <Dialog.Root open={open && Boolean(current)} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="eri-dialog-overlay fixed inset-0 z-50" style={{ backgroundColor: 'var(--bg-overlay)' }} />
        <Dialog.Content
          ref={contentRef}
          tabIndex={-1}
          onOpenAutoFocus={(e) => { e.preventDefault(); contentRef.current?.focus(); }}
          onKeyDown={handleKeyDown}
          data-testid="image-lightbox-dialog"
          className="eri-dialog-content fixed left-1/2 top-1/2 z-50 flex max-h-[90vh] max-w-[92vw] -translate-x-1/2 -translate-y-1/2 flex-col overflow-hidden rounded-xl focus:outline-none"
          style={{ backgroundColor: 'var(--bg-elevated)', border: '1px solid var(--border-default)', boxShadow: 'var(--shadow-popover)' }}
        >
          <div className="flex shrink-0 items-center justify-between gap-4 px-4 py-2.5 eri-hairline-b">
            <div className="flex min-w-0 items-center gap-2">
              <Dialog.Title className="truncate text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>
                {current?.alt || '图片预览'}
              </Dialog.Title>
              {hasMultiple && <span className="shrink-0 text-[12px] tabular-nums" style={{ color: 'var(--text-muted)' }}>{safeIndex + 1} / {images.length}</span>}
              <Dialog.Description className="sr-only">原始图片预览，按 Escape 关闭</Dialog.Description>
            </div>
            <div className="flex shrink-0 items-center gap-1">
              {hasMultiple && (
                <>
                  <button type="button" onClick={() => step(-1)} aria-label="上一张图片" className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]" style={{ color: 'var(--text-secondary)' }}>
                    <ChevronLeft size={16} />
                  </button>
                  <button type="button" onClick={() => step(1)} aria-label="下一张图片" className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]" style={{ color: 'var(--text-secondary)' }}>
                    <ChevronRight size={16} />
                  </button>
                </>
              )}
              <Dialog.Close asChild>
                <button type="button" aria-label="关闭图片预览" className="eri-pressable-icon inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-[var(--bg-hover)]" style={{ color: 'var(--text-muted)' }}>
                  <X size={16} />
                </button>
              </Dialog.Close>
            </div>
          </div>
          {current && (
            <div className="flex items-center justify-center overflow-auto p-4" style={{ backgroundColor: 'var(--bg-canvas)' }}>
              <img src={current.src} alt={current.alt} data-testid="image-lightbox-img" className="max-h-[76vh] max-w-[84vw] rounded-md object-contain" />
            </div>
          )}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
