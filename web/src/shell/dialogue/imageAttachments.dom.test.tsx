// @vitest-environment happy-dom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  IMAGE_INPUT_UNSUPPORTED_CODE,
  IMAGE_INPUT_UNSUPPORTED_MESSAGE,
  MAX_ATTACHMENT_BYTES,
} from '../../api/attachments';
import { ApiError, type ApiClient, type ApiErrorCode } from '../../api/client';
import type * as DTO from '../../api/types';
import { WorkbenchStateContext, type Message, type Session, type WorkbenchStateContextValue } from '../../types/eri';
import { buildDialogueMessages } from '../workbench/dialogueAdapter';
import { MessagingDomain } from '../workbench/messagingDomain';
import { DialogueView } from './DialogueView';

const makeId = (ch: string) => ch.repeat(64);
const makeImageFile = (name: string, type = 'image/png', size = 16): File => {
  const file = new File([new Uint8Array(Math.min(size, 32))], name, { type });
  if (size > 32) Object.defineProperty(file, 'size', { value: size });
  return file;
};

const GROUPED_MODELS: DTO.GroupedModels = {
  favorites: [{ ref: 'openai/gpt-5', provider_id: 'openai', spec: { provider: 'openai', model: 'gpt-5', display_name: 'GPT-5', wire_api: 'openai-responses', inputs: ['text', 'image'] } }],
  providers: [{
    provider_id: 'deepseek',
    provider_name: 'DeepSeek',
    models: [
      { ref: 'deepseek/deepseek-chat', provider_id: 'deepseek', spec: { provider: 'deepseek', model: 'deepseek-chat', display_name: 'DeepSeek Chat', wire_api: 'openai-completions', inputs: ['text'] } },
      { ref: 'custom/unmarked', provider_id: 'custom', spec: { provider: 'custom', model: 'unmarked', display_name: 'Unmarked', wire_api: 'openai-completions' } },
    ],
  }],
};

const makeSession = (overrides: Partial<Session> = {}): Session => ({
  id: 'ses_img', projectId: '', title: 'Image Session', updatedAt: '19:30',
  modelId: 'openai/gpt-5', status: 'idle', bindingMode: 'unbound_chat', localDir: null, activeRunId: '',
  ...overrides,
});

function makeWorkbench(overrides: Partial<WorkbenchStateContextValue> = {}): WorkbenchStateContextValue {
  const session = overrides.activeSession ?? makeSession();
  const messages = overrides.activeMessages ?? [];
  return {
    theme: 'light', setTheme: vi.fn(), toggleTheme: vi.fn(), groupedModels: GROUPED_MODELS,
    models: [
      { id: 'openai/gpt-5', label: 'GPT-5', provider: 'openai', wireProtocol: 'OpenAI Responses', contextWindow: '200K', inputs: ['text', 'image'] },
      { id: 'deepseek/deepseek-chat', label: 'DeepSeek Chat', provider: 'deepseek', wireProtocol: 'OpenAI Completions', contextWindow: '128K', inputs: ['text'] },
      { id: 'custom/unmarked', label: 'Unmarked', provider: 'custom', wireProtocol: 'OpenAI Completions', contextWindow: '128K' },
    ],
    projects: [], sessions: [session], activeSessionId: session.id, activeSession: session,
    selectSession: vi.fn(), setSessionModel: vi.fn(), inboxPausedBySession: {}, toggleSessionPause: vi.fn(),
    messagesBySession: { [session.id]: messages }, activeMessages: messages,
    isRunActive: false, isRunPaused: false, runStateBySession: { [session.id]: 'idle' },
    queuedSteers: [], cancelQueuedSteer: vi.fn(), flushQueuedSteerNow: vi.fn(),
    abortActiveRun: vi.fn(), resumeActiveRun: vi.fn(), sendUserMessage: vi.fn(async () => true),
    contextActionBusy: null, compactSession: vi.fn(async () => null),
    handoffSession: vi.fn(async () => null), forkSessionFromStep: vi.fn(async () => null), forkSessionAtMessage: vi.fn(async () => null),
    packs: [], enabledPacks: { coding: false, inspector: false, automation: false },
    togglePack: vi.fn(), applyPackPreset: vi.fn(), sidebarPrefs: [],
    setSidebarViewVisible: vi.fn(), moveSidebarView: vi.fn(), rightSidebarCollapsed: true,
    setRightSidebarCollapsed: vi.fn(), activeSidebarTabId: null, setActiveSidebarTabId: vi.fn(),
    focusedDiffActionId: null, focusedFilePath: null, inspectActionInFiles: vi.fn(),
    activeStageMode: 'dialogue', setActiveStageMode: vi.fn(),
    runtimeCapabilities: { version: '0.4.0', webui_embedded: false, modules: ['core'], packs: [] },
    runtimeConnected: true, settingsOpen: false, settingsInitialTab: 'models',
    openSettings: vi.fn(), closeSettings: vi.fn(), toastMessage: null, notify: vi.fn(),
    ...overrides,
  };
}

function setTextarea(el: HTMLTextAreaElement, value: string) {
  Object.getOwnPropertyDescriptor(window.HTMLTextAreaElement.prototype, 'value')?.set?.call(el, value);
  el.dispatchEvent(new Event('input', { bubbles: true }));
}

function dispatchPaste(el: HTMLElement, files: File[], plainText = '') {
  const ev = new Event('paste', { bubbles: true, cancelable: true });
  Object.defineProperty(ev, 'clipboardData', {
    value: { files, items: files.map((f) => ({ kind: 'file', type: f.type, getAsFile: () => f })), getData: (t: string) => (t === 'text/plain' ? plainText : '') },
  });
  el.dispatchEvent(ev);
  return ev;
}

function dispatchDrop(el: HTMLElement, type: 'dragenter' | 'drop', files: File[]) {
  const ev = new Event(type, { bubbles: true, cancelable: true });
  Object.defineProperty(ev, 'dataTransfer', { value: { files, types: ['Files'], dropEffect: 'none' } });
  el.dispatchEvent(ev);
}

const flush = async () => { await Promise.resolve(); await Promise.resolve(); };

describe('P0 image attachments: ingestion, validation, payloads, text-only guard & lightbox', () => {
  let container: HTMLDivElement;
  let root: Root;
  let uploadCounter = 0;
  let failNextUpload = false;

  const renderDialogue = (overrides: Partial<WorkbenchStateContextValue> = {}) =>
    act(() => root.render(<WorkbenchStateContext.Provider value={makeWorkbench(overrides)}><DialogueView /></WorkbenchStateContext.Provider>));

  beforeEach(() => {
    (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
    uploadCounter = 0;
    failNextUpload = false;
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
    let blobSeq = 0;
    vi.spyOn(URL, 'createObjectURL').mockImplementation(() => `blob:test-${++blobSeq}`);
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {});
    vi.stubGlobal('fetch', vi.fn(async (_url: string, init?: RequestInit) => {
      if (failNextUpload) {
        failNextUpload = false;
        return Response.json({ error: { code: 'internal_error', message: 'disk busy' } }, { status: 500 });
      }
      const id = (++uploadCounter).toString(16).padStart(64, 'a');
      return Response.json({ id, url: `eri-attachment://${id}`, mime: new Headers(init?.headers).get('Content-Type') || 'image/png', size_bytes: 16 });
    }));
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('supports paste, stage drag-drop, picker, retry/remove, validation caps, session isolation & preview lightbox', async () => {
    const sendUserMessage = vi.fn(async () => true);
    renderDialogue({ sendUserMessage });

    const textarea = container.querySelector('textarea') as HTMLTextAreaElement;
    expect(dispatchPaste(textarea, [], '普通文本').defaultPrevented).toBe(false);

    failNextUpload = true;
    await act(async () => { dispatchPaste(textarea, [makeImageFile('shot.png')]); await flush(); });
    expect(container.querySelector('[data-testid="composer-image-item"]')?.getAttribute('data-attachment-status')).toBe('error');
    await act(async () => { (container.querySelector('[aria-label^="重试上传"]') as HTMLButtonElement).click(); await flush(); });
    expect(container.querySelector('[data-testid="composer-image-item"]')?.getAttribute('data-attachment-status')).toBe('ready');

    const stage = container.querySelector('[data-testid="dialogue-stage"]') as HTMLElement;
    act(() => dispatchDrop(stage, 'dragenter', [makeImageFile('drag.webp', 'image/webp')]));
    expect(container.querySelector('[data-testid="composer-dropzone"]')?.getAttribute('data-dragging')).toBe('true');
    await act(async () => { dispatchDrop(stage, 'drop', [makeImageFile('drag.webp', 'image/webp')]); await flush(); });
    expect(container.querySelectorAll('[data-testid="composer-image-item"]')).toHaveLength(2);

    const pickerInput = container.querySelector('[data-testid="composer-image-input"]') as HTMLInputElement;
    expect(pickerInput.accept).toBe('image/png,image/jpeg,image/webp,image/gif');
    await act(async () => {
      Object.defineProperty(pickerInput, 'files', {
        configurable: true,
        value: [
          makeImageFile('bad.svg', 'image/svg+xml'),
          makeImageFile('huge.png', 'image/png', MAX_ATTACHMENT_BYTES + 1),
          makeImageFile('ok3.jpg', 'image/jpeg'),
          makeImageFile('ok4.gif', 'image/gif'),
          makeImageFile('ok5.png', 'image/png'),
          makeImageFile('overflow6.png', 'image/png'),
        ],
      });
      pickerInput.dispatchEvent(new Event('change', { bubbles: true }));
      await flush();
    });
    expect(container.querySelectorAll('[data-testid="composer-image-item"]')).toHaveLength(5);
    expect(container.querySelector('[data-testid="image-validation-notice"]')?.textContent).toContain('仅支持 PNG、JPEG、WebP、GIF');

    await act(async () => { (container.querySelector('[aria-label^="预览待发送图片"]') as HTMLButtonElement).click(); await flush(); });
    const lb = document.querySelector('[data-testid="image-lightbox-dialog"]');
    expect(lb).not.toBeNull();
    expect(document.activeElement).toBe(lb);
    await act(async () => { (document.querySelector('[aria-label="关闭图片预览"]') as HTMLButtonElement).click(); });

    renderDialogue({ activeSession: makeSession({ id: 'ses_other' }), sendUserMessage });
    expect(container.querySelector('[data-testid="composer-image-strip"]')).toBeNull();
    renderDialogue({ activeSession: makeSession({ id: 'ses_img' }), sendUserMessage });
    expect(container.querySelectorAll('[data-testid="composer-image-item"]')).toHaveLength(5);

    await act(async () => { (container.querySelector('[aria-label^="移除图片"]') as HTMLButtonElement).click(); });
    expect(container.querySelectorAll('[data-testid="composer-image-item"]')).toHaveLength(4);

    await act(async () => { (container.querySelector('[aria-label="发送消息"]') as HTMLButtonElement).click(); await flush(); });
    expect(sendUserMessage).toHaveBeenCalledWith(
      '',
      'send',
      expect.objectContaining({ attachments: expect.arrayContaining([expect.objectContaining({ url: expect.stringMatching(/^eri-attachment:\/\/[0-9a-f]{64}$/) })]) }),
    );
    expect(container.querySelector('[data-testid="composer-image-strip"]')).toBeNull();
  });

  it('blocks text-only models and restores text + images on 422 image_input_unsupported', async () => {
    const sendUserMessage = vi.fn(async () => true);
    renderDialogue({ activeSession: makeSession({ modelId: 'deepseek/deepseek-chat' }), sendUserMessage });

    const textarea = container.querySelector('textarea') as HTMLTextAreaElement;
    act(() => setTextarea(textarea, '请分析这张报错截图'));
    await act(async () => { dispatchPaste(textarea, [makeImageFile('err.png')]); await flush(); });

    expect(container.querySelector('[data-testid="image-unsupported-notice"]')?.textContent).toContain(IMAGE_INPUT_UNSUPPORTED_MESSAGE);
    await act(async () => { textarea.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })); await flush(); });
    expect(sendUserMessage).not.toHaveBeenCalled();
    expect(textarea.value).toBe('请分析这张报错截图');
    expect(container.querySelectorAll('[data-testid="composer-image-item"]')).toHaveLength(1);

    const rejectSend = vi.fn(async (_text, _mode, opts) => {
      opts?.onError?.(new ApiError(422, IMAGE_INPUT_UNSUPPORTED_CODE as ApiErrorCode, 'unsupported'));
      return false;
    });
    renderDialogue({ activeSession: makeSession({ modelId: 'custom/unmarked' }), sendUserMessage: rejectSend });
    await act(async () => { (container.querySelector('[aria-label="发送消息"]') as HTMLButtonElement).click(); await flush(); });
    expect(rejectSend).toHaveBeenCalledTimes(1);
    expect(textarea.value).toBe('请分析这张报错截图');
    expect(container.querySelectorAll('[data-testid="composer-image-item"]')).toHaveLength(1);
    expect(container.querySelector('[data-testid="image-unsupported-notice"]')).not.toBeNull();
  });

  it('sends {text} without images and {blocks} for image-only or mixed input in MessagingDomain', async () => {
    const sentBodies: DTO.UserInput[] = [];
    const steeredBodies: DTO.UserInput[] = [];
    const createSession = vi.fn(async (opts?: { title?: string }) => makeSession({ id: 'ses_new', title: opts?.title ?? '' }));
    let activeSid = '';
    const client = {
      sendMessage: vi.fn(async (sid: string, body: DTO.UserInput) => {
        sentBodies.push(body);
        return { event_id: 'ev_1', idempotency_key: body.idempotency_key ?? '', session_id: sid, run_id: 'run_1', status: 'pending', deduplicated: false };
      }),
      steer: vi.fn(async (sid: string, body: DTO.UserInput) => {
        steeredBodies.push(body);
        return { event_id: 'ev_2', idempotency_key: body.idempotency_key ?? '', session_id: sid, run_id: 'run_1', disposition: 'merged_active_run', duplicate: false, event_status: 'pending' };
      }),
    } as unknown as ApiClient;

    const domain = new MessagingDomain({
      client, getEventState: () => null, getActiveSessionId: () => activeSid,
      getDraftProjectId: () => '', getDraftModelId: () => 'openai/gpt-5', getDraftThinkingLevel: () => '',
      getGroupedModels: () => GROUPED_MODELS,
      getModels: () => [{ id: 'openai/gpt-5', label: 'GPT-5', provider: 'openai', wireProtocol: 'OpenAI Responses', contextWindow: '200K', inputs: ['text', 'image'] }],
      getRunStateBySession: () => ({}), getInboxPausedBySession: () => ({}), getActiveRunId: () => undefined,
      getMergedSessions: () => new Map([['ses_new', { id: 'ses_new', active_model: 'openai/gpt-5' } as never]]),
      createSession: async (opts) => { const s = await createSession(opts); activeSid = s.id; return s; },
      patchSessionWithRetry: vi.fn(), emit: vi.fn(), notify: vi.fn(),
    });

    const id1 = makeId('1');
    const att1 = { id: id1, url: `eri-attachment://${id1}`, mime: 'image/png' };
    expect(await domain.sendUserMessage('', 'send', { attachments: [att1] })).toBe(true);
    expect(createSession).toHaveBeenCalledWith(expect.objectContaining({ title: '图片对话' }));
    expect(sentBodies[0]).toMatchObject({ blocks: [{ type: 'media', media: { url: att1.url, mime: 'image/png' } }] });
    expect('text' in sentBodies[0]).toBe(false);

    expect(await domain.sendUserMessage('看图说明', 'send', { attachments: [att1] })).toBe(true);
    expect(sentBodies[1]).toMatchObject({ blocks: [{ type: 'media', media: { url: att1.url, mime: 'image/png' } }, { type: 'text', text: '看图说明' }] });
    expect('text' in sentBodies[1]).toBe(false);

    expect(await domain.sendUserMessage('纯文本消息', 'send')).toBe(true);
    expect(sentBodies[2]).toMatchObject({ text: '纯文本消息' });
    expect('blocks' in sentBodies[2]).toBe(false);

    expect(await domain.sendUserMessage('', 'steer', { attachments: [att1] })).toBe(true);
    expect(steeredBodies[0]).toMatchObject({ blocks: [{ type: 'media', media: { url: att1.url, mime: 'image/png' } }] });
  });

  it('adapts and renders history eri-attachment:// thumbnails with multi-image lightbox', async () => {
    const id1 = makeId('b');
    const id2 = makeId('c');
    const adapted: Message[] = buildDialogueMessages(
      'ses_img',
      [{
        id: 'msg_u1', session_id: 'ses_img', seq: 1, step_no: 0, role: 'user', created_at: '2026-12-29T10:00:00Z',
        metadata: {}, usage: null, cost: { status: 'unknown', cost_usd: null },
        content: [
          { type: 'media', media: { url: `eri-attachment://${id1}`, mime: 'image/png' } },
          { type: 'media', media: { url: `eri-attachment://${id2}`, mime: 'image/jpeg' } },
          { type: 'text', text: '对比这两张图' },
        ],
      }],
      [], [], {}, [],
    );

    expect(adapted[0].content).toBe('对比这两张图');
    expect(adapted[0].attachments?.map((a) => a.src)).toEqual([`/api/attachments/${id1}`, `/api/attachments/${id2}`]);

    renderDialogue({ activeMessages: adapted });
    const thumbs = container.querySelectorAll('[data-testid="message-image-thumb"]');
    expect(thumbs).toHaveLength(2);
    expect((thumbs[0].querySelector('img') as HTMLImageElement).getAttribute('src')).toBe(`/api/attachments/${id1}`);

    await act(async () => { (thumbs[0] as HTMLButtonElement).click(); await flush(); });
    expect((document.querySelector('[data-testid="image-lightbox-img"]') as HTMLImageElement).getAttribute('src')).toBe(`/api/attachments/${id1}`);
    await act(async () => { (document.querySelector('[aria-label="下一张图片"]') as HTMLButtonElement).click(); });
    expect((document.querySelector('[data-testid="image-lightbox-img"]') as HTMLImageElement).getAttribute('src')).toBe(`/api/attachments/${id2}`);
  });
});
