import {
  IMAGE_INPUT_UNSUPPORTED_CODE,
  IMAGE_INPUT_UNSUPPORTED_MESSAGE,
  MAX_ATTACHMENTS_PER_MESSAGE,
  modelSupportsImageInput,
  parseAttachmentId,
} from '../../api/attachments';
import {
  ApiError,
  formatApiError,
  isApiErrorStatus,
  type ApiClient,
  type ApiErrorCode,
} from '../../api/client';
import type { EventState } from '../../api/sync';
import type * as DTO from '../../api/types';
import type { ImageAttachmentInput, ModelOption, QueuedSteer, Session } from '../../types/eri';
import type { LiveSession } from './liveAdapters';

interface PendingRetrySubmission {
  text: string;
  attachmentSig: string;
  mode: 'send' | 'steer';
  idempotencyKey: string;
  thinkingLevel?: DTO.ThinkingLevel | '';
}

export interface MessagingHost {
  client: ApiClient;
  getEventState: () => EventState | null;
  getActiveSessionId: () => string;
  getDraftProjectId: () => string;
  getDraftModelId: () => string;
  getDraftThinkingLevel: () => DTO.ThinkingLevel | '';
  getGroupedModels?: () => DTO.GroupedModels;
  getModels: () => ModelOption[];
  getRunStateBySession: () => Record<string, 'idle' | 'running' | 'paused'>;
  getInboxPausedBySession: () => Record<string, boolean>;
  getActiveRunId: (sessionId: string) => string | undefined;
  getMergedSessions: () => Map<string, LiveSession>;
  createSession: (options?: {
    projectId?: string;
    title?: string;
    modelId?: string;
    thinkingLevel?: DTO.ThinkingLevel | '';
  }) => Promise<Session | null>;
  prepareDraftSession?: (options: {
    title?: string;
    modelId?: string;
    thinkingLevel?: DTO.ThinkingLevel | '';
  }) => Promise<Session | null>;
  patchSessionWithRetry: (
    sessionId: string,
    patch: Omit<DTO.SessionPatch, 'version'>
  ) => Promise<DTO.Session>;
  emit: () => void;
  notify: (message: string) => void;
}

function isAmbiguousSubmitError(error: unknown): boolean {
  if (!(error instanceof ApiError)) return true;
  return (
    error.status === 0 ||
    error.status === 502 ||
    error.status === 503 ||
    error.status === 504
  );
}

let keyCounter = 0;
function createIdempotencyKey(prefix: string): string {
  const randomUuid =
    typeof globalThis.crypto !== 'undefined' &&
    typeof globalThis.crypto.randomUUID === 'function'
      ? globalThis.crypto.randomUUID()
      : `${Date.now().toString(36)}-${(++keyCounter).toString(36)}-${Math.random()
          .toString(36)
          .slice(2, 10)}`;
  return `${prefix}-${randomUuid}`;
}

function deriveInitialTitle(text: string, attachmentCount = 0): string {
  const firstLine = text.split(/\r?\n/, 1)[0]?.trim() ?? '';
  if (firstLine) return firstLine.length > 36 ? `${firstLine.slice(0, 36)}…` : firstLine;
  return attachmentCount > 0 ? '图片对话' : '';
}

function buildUserInputPayload(
  trimmedText: string,
  attachments: ImageAttachmentInput[],
  idempotencyKey: string,
  thinkingLevel?: DTO.ThinkingLevel | ''
): DTO.UserInput {
  const base = {
    idempotency_key: idempotencyKey,
    ...(thinkingLevel !== undefined ? { thinking_level: thinkingLevel } : {}),
  };
  if (attachments.length === 0) {
    return { ...base, text: trimmedText };
  }
  const blocks: DTO.InputBlock[] = attachments.map((att) => ({
    type: 'media',
    media: { url: att.url, mime: att.mime },
  }));
  if (trimmedText) {
    blocks.push({ type: 'text', text: trimmedText });
  }
  return { ...base, blocks };
}

export class MessagingDomain {
  private trackedSteers = new Map<string, QueuedSteer[]>();
  private pendingRetrySubmission = new Map<string, PendingRetrySubmission>();
  private draftDispatchInFlight = false;

  constructor(private readonly host: MessagingHost) {}

  getTrackedInboxIds(): string[] {
    const ids: string[] = [];
    for (const list of this.trackedSteers.values()) {
      for (const steer of list) {
        ids.push(steer.id);
      }
    }
    return ids;
  }

  getQueuedSteers(sessionId: string): QueuedSteer[] {
    return sessionId ? [...(this.trackedSteers.get(sessionId) ?? [])] : [];
  }

  clearSession(sessionId: string): void {
    this.trackedSteers.delete(sessionId);
    this.pendingRetrySubmission.delete(sessionId);
  }

  reconcileSnapshot(
    state: EventState,
    validSessionIds: ReadonlySet<string>,
    checkedInboxIds: string[]
  ): string[] {
    const checkedSet = new Set(checkedInboxIds);
    const uncheckedIds: string[] = [];
    for (const [sid, steers] of this.trackedSteers.entries()) {
      if (!validSessionIds.has(sid)) {
        this.trackedSteers.delete(sid);
        continue;
      }
      const next = steers
        .filter((st) => {
          const live = state.inbox.get(st.id);
          if (live) return live.status === 'pending';
          if (!checkedSet.has(st.id)) {
            uncheckedIds.push(st.id);
            return true;
          }
          return false;
        })
        .map((st): QueuedSteer => {
          const live = state.inbox.get(st.id);
          return live
            ? {
                ...st,
                runId: live.run_id || undefined,
                status: st.status === 'canceling' ? 'canceling' : 'pending',
              }
            : st;
        });
      if (next.length > 0) this.trackedSteers.set(sid, next);
      else this.trackedSteers.delete(sid);
    }
    return uncheckedIds;
  }

  async verifyUncheckedSteers(eventIds: string[]): Promise<void> {
    if (eventIds.length === 0) return;
    let changed = false;
    await Promise.all(
      eventIds.map(async (eventId) => {
        const match = this.findTrackedSteer(eventId);
        if (!match) return;
        try {
          const ev = await this.host.client.getInboxEvent(eventId);
          const latest = this.findTrackedSteer(eventId);
          if (!latest) return;
          if (ev.status !== 'pending') {
            const list = this.trackedSteers.get(latest.sid);
            if (list) {
              const next = list.filter((st) => st.id !== eventId);
              if (next.length > 0) this.trackedSteers.set(latest.sid, next);
              else this.trackedSteers.delete(latest.sid);
              changed = true;
            }
          } else if (ev.run_id && latest.steer.runId !== ev.run_id) {
            const list = this.trackedSteers.get(latest.sid);
            if (list) {
              this.trackedSteers.set(
                latest.sid,
                list.map((st) => (st.id === eventId ? { ...st, runId: ev.run_id || undefined } : st))
              );
              changed = true;
            }
          }
        } catch (err) {
          if (err instanceof ApiError && err.status === 404) {
            const latest = this.findTrackedSteer(eventId);
            if (latest) {
              const list = this.trackedSteers.get(latest.sid);
              if (list) {
                const next = list.filter((st) => st.id !== eventId);
                if (next.length > 0) this.trackedSteers.set(latest.sid, next);
                else this.trackedSteers.delete(latest.sid);
                changed = true;
              }
            }
          }
        }
      })
    );
    if (changed) {
      this.host.emit();
    }
  }

  handleRunFinished(sessionId: string, runId: string, status: string): void {
    if (status !== 'aborted' && status !== 'failed') return;
    const current = this.trackedSteers.get(sessionId);
    if (!current) return;
    const next = current.filter((st) => st.runId !== runId || st.status === 'expediting');
    if (next.length > 0) this.trackedSteers.set(sessionId, next);
    else this.trackedSteers.delete(sessionId);
  }

  handleInboxUpdated(
    eventId: string,
    sessionId: string,
    status: string,
    runId?: string
  ): void {
    const current = this.trackedSteers.get(sessionId);
    if (!current) return;
    if (status !== 'pending') {
      const next = current.filter((st) => st.id !== eventId);
      if (next.length > 0) this.trackedSteers.set(sessionId, next);
      else this.trackedSteers.delete(sessionId);
    } else {
      const next = current.map((st) =>
        st.id === eventId ? { ...st, runId: runId || undefined } : st
      );
      this.trackedSteers.set(sessionId, next);
    }
  }

  private findTrackedSteer(eventId: string): { sid: string; steer: QueuedSteer } | null {
    for (const [sid, list] of this.trackedSteers.entries()) {
      const found = list.find((s) => s.id === eventId);
      if (found) return { sid, steer: found };
    }
    return null;
  }

  private updateTrackedSteerStatus(
    sid: string,
    eventId: string,
    status: QueuedSteer['status']
  ): void {
    const list = this.trackedSteers.get(sid);
    if (!list) return;
    this.trackedSteers.set(
      sid,
      list.map((st) => (st.id === eventId ? { ...st, status } : st))
    );
    this.host.emit();
  }

  private removeTrackedSteer(sid: string, eventId: string): void {
    const list = this.trackedSteers.get(sid);
    if (!list) return;
    const next = list.filter((st) => st.id !== eventId);
    if (next.length > 0) this.trackedSteers.set(sid, next);
    else this.trackedSteers.delete(sid);
    this.host.emit();
  }

  sendUserMessage = async (
    content: string,
    mode: 'send' | 'steer' = 'send',
    options?: {
      thinkingLevel?: DTO.ThinkingLevel | '';
      attachments?: ImageAttachmentInput[];
      onResolvedSession?: (sessionId: string) => void;
      onError?: (error: unknown) => void;
    }
  ): Promise<boolean> => {
    const trimmed = content.trim();
    const attachments = (options?.attachments ?? []).filter((att) =>
      Boolean(parseAttachmentId(att.url))
    );
    if (!trimmed && attachments.length === 0) return false;
    if (attachments.length > MAX_ATTACHMENTS_PER_MESSAGE) {
      this.host.notify(`单条消息最多附加 ${MAX_ATTACHMENTS_PER_MESSAGE} 张图片`);
      return false;
    }

    let sid = this.host.getActiveSessionId();
    const fallbackModel = this.host.getDraftModelId() || this.host.getModels()[0]?.id || '';
    const existingSession = sid ? this.host.getMergedSessions().get(sid) : undefined;
    const effectiveModelId = existingSession?.active_model || fallbackModel;

    if (
      attachments.length > 0 &&
      !modelSupportsImageInput(
        effectiveModelId,
        this.host.getGroupedModels?.(),
        this.host.getModels()
      )
    ) {
      const err = new ApiError(
        422,
        IMAGE_INPUT_UNSUPPORTED_CODE as ApiErrorCode,
        IMAGE_INPUT_UNSUPPORTED_MESSAGE
      );
      options?.onError?.(err);
      this.host.notify(IMAGE_INPUT_UNSUPPORTED_MESSAGE);
      return false;
    }

    if (!sid) {
      if (this.draftDispatchInFlight) return false;
      this.draftDispatchInFlight = true;
      try {
        const draftOptions = {
          title: deriveInitialTitle(trimmed, attachments.length),
          modelId: fallbackModel || undefined,
          thinkingLevel: this.host.getDraftThinkingLevel() || undefined,
        };
        const created = this.host.prepareDraftSession
          ? await this.host.prepareDraftSession(draftOptions)
          : await this.host.createSession({
              projectId: this.host.getDraftProjectId() || undefined,
              ...draftOptions,
            });
        if (!created) return false;
        sid = created.id;
        options?.onResolvedSession?.(sid);
      } finally {
        this.draftDispatchInFlight = false;
      }
    } else {
      // Persist fallback model onto blank sessions created before any model existed.
      if (existingSession && !existingSession.active_model && fallbackModel) {
        try {
          await this.host.patchSessionWithRetry(sid, { active_model: fallbackModel });
        } catch (error) {
          this.host.notify(formatApiError(error, '绑定会话模型失败'));
          return false;
        }
      }
    }

    const isRunning = this.host.getRunStateBySession()[sid] === 'running';
    const savedRetry = this.pendingRetrySubmission.get(sid);
    const attachmentSig = attachments.map((att) => `${att.url}|${att.mime}`).join(',');
    let effectiveMode: 'send' | 'steer';
    let idempotencyKey: string;
    let effectiveThinkingLevel = options?.thinkingLevel;
    if (
      savedRetry &&
      savedRetry.text === trimmed &&
      savedRetry.attachmentSig === attachmentSig &&
      savedRetry.thinkingLevel === options?.thinkingLevel
    ) {
      effectiveMode = savedRetry.mode;
      idempotencyKey = savedRetry.idempotencyKey;
      effectiveThinkingLevel = savedRetry.thinkingLevel;
    } else {
      this.pendingRetrySubmission.delete(sid);
      effectiveMode = mode === 'steer' || isRunning ? 'steer' : 'send';
      idempotencyKey = createIdempotencyKey(effectiveMode === 'steer' ? 'web-steer' : 'web-msg');
    }

    const inputPayload = buildUserInputPayload(
      trimmed,
      attachments,
      idempotencyKey,
      effectiveThinkingLevel
    );
    const sendErrorOverrides = {
      [IMAGE_INPUT_UNSUPPORTED_CODE]: IMAGE_INPUT_UNSUPPORTED_MESSAGE,
    };

    if (effectiveMode === 'steer') {
      try {
        const res = await this.host.client.steer(sid, inputPayload);
        this.pendingRetrySubmission.delete(sid);
        const liveInbox = this.host.getEventState()?.inbox.get(res.event_id);
        const alreadyFinalized =
          res.event_status !== 'pending' ||
          (liveInbox !== undefined && liveInbox.status !== 'pending');
        if (!alreadyFinalized) {
          const prev = this.trackedSteers.get(sid) ?? [];
          if (!prev.some((st) => st.id === res.event_id)) {
            this.trackedSteers.set(sid, [
              ...prev,
              {
                id: res.event_id,
                sessionId: sid,
                content: trimmed,
                attachments: attachments.length > 0 ? attachments : undefined,
                createdAt: '待并入',
                runId: res.run_id || undefined,
                status: 'pending',
              },
            ]);
            this.host.emit();
          }
        }
        return true;
      } catch (error) {
        if (isAmbiguousSubmitError(error)) {
          this.pendingRetrySubmission.set(sid, {
            text: trimmed,
            attachmentSig,
            mode: effectiveMode,
            idempotencyKey,
            thinkingLevel: effectiveThinkingLevel,
          });
        } else {
          this.pendingRetrySubmission.delete(sid);
        }
        options?.onError?.(error);
        this.host.notify(formatApiError(error, '发送 Steer 插话失败', sendErrorOverrides));
        return false;
      }
    }

    try {
      await this.host.client.sendMessage(sid, inputPayload);
      this.pendingRetrySubmission.delete(sid);
      if (this.host.getInboxPausedBySession()[sid]) {
        this.host.notify('消息已加入待执行队列，恢复会话队列后将自动处理');
      }
      return true;
    } catch (error) {
      if (isAmbiguousSubmitError(error)) {
        this.pendingRetrySubmission.set(sid, {
          text: trimmed,
          attachmentSig,
          mode: effectiveMode,
          idempotencyKey,
          thinkingLevel: effectiveThinkingLevel,
        });
      } else {
        this.pendingRetrySubmission.delete(sid);
      }
      options?.onError?.(error);
      this.host.notify(formatApiError(error, '发送消息失败', sendErrorOverrides));
      return false;
    }
  };

  cancelQueuedSteer = async (eventId: string): Promise<string | null> => {
    const match = this.findTrackedSteer(eventId);
    if (!match) return null;
    const { sid, steer } = match;
    if (steer.status === 'canceling') return null;

    this.updateTrackedSteerStatus(sid, eventId, 'canceling');
    try {
      const res = await this.host.client.cancelInboxEvent(eventId);
      this.removeTrackedSteer(sid, eventId);
      if (res.canceled) {
        this.host.notify('已撤回插话并回填至输入框');
        return steer.content;
      }
      this.host.notify('该插话已失效');
      return null;
    } catch (error) {
      if (isApiErrorStatus(error, 409, 'invalid_transition')) {
        this.removeTrackedSteer(sid, eventId);
        this.host.notify('该插话已被下一步采纳，无法撤回');
        return null;
      }
      this.updateTrackedSteerStatus(sid, eventId, 'pending');
      this.host.notify(formatApiError(error, '撤回 Steer 失败'));
      return null;
    }
  };

  expediteQueuedSteer = async (eventId: string): Promise<void> => {
    const match = this.findTrackedSteer(eventId);
    if (!match) return;
    const { sid, steer } = match;
    if (steer.status === 'expediting' || steer.status === 'canceling') return;

    this.updateTrackedSteerStatus(sid, eventId, 'expediting');
    try {
      const res = await this.host.client.expediteInboxEvent(eventId);
      if (res.disposition === 'already_claimed') {
        this.removeTrackedSteer(sid, eventId);
        this.host.notify('该插话已被当前步骤采纳');
      } else {
        const current = this.trackedSteers.get(sid);
        if (current?.some((st) => st.id === eventId)) {
          this.trackedSteers.set(
            sid,
            current.map((st) =>
              st.id === eventId ? { ...st, runId: undefined, status: 'pending' } : st
            )
          );
          this.host.emit();
        }
        if (res.disposition === 'expedited') {
          this.host.notify('已中断当前步骤，正立即切入执行此插话');
        } else {
          this.host.notify('已优先排队，等待调度执行');
        }
      }
    } catch (error) {
      if (isApiErrorStatus(error, 409, 'invalid_transition')) {
        this.removeTrackedSteer(sid, eventId);
        this.host.notify('该插话已失效或原运行正在结束');
        return;
      }
      this.updateTrackedSteerStatus(sid, eventId, 'pending');
      if (isApiErrorStatus(error, 409, 'conflict')) {
        this.host.notify('会话已暂停或归档，请先恢复后再立即切入');
        return;
      }
      this.host.notify(formatApiError(error, '立即切入 Steer 失败'));
    }
  };

  abortActiveRun = async (): Promise<void> => {
    const sid = this.host.getActiveSessionId();
    if (!sid) return;
    const runId = this.host.getActiveRunId(sid);
    try {
      const res = runId
        ? await this.host.client.abortRun(runId)
        : await this.host.client.abortSession(sid);
      if (res.aborted) {
        this.host.notify('已发送停止请求，正在收敛当前运行');
      } else {
        this.host.notify('当前没有正在执行的步骤');
      }
    } catch (error) {
      this.host.notify(formatApiError(error, '停止当前运行失败'));
    }
  };
}
