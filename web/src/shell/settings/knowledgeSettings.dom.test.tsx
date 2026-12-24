// @vitest-environment happy-dom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { KnowledgeApi, MemoryFileResponse, MemoryScope } from '../../api/knowledge';
import { ApiError } from '../../api/transport';
import { WorkbenchStateContext, type Project, type Session, type WorkbenchStateContextValue } from '../../types/eri';
import { SettingsModal } from '../SettingsModal';
import { KnowledgeSettingsTab, type KnowledgeSettingsTabProps } from './KnowledgeSettingsTab';

let container: HTMLDivElement;
let root: Root;

const PROJECTS: Project[] = [
  { id: 'prj_alpha', name: 'Alpha Repo', syncStatus: 'local_only', originDevice: 'mac', defaultLocalDir: '/repo/alpha' },
  { id: 'prj_beta', name: 'Beta Repo', syncStatus: 'local_only', originDevice: 'mac', defaultLocalDir: '/repo/beta' },
];
const ENABLED_CAPS = { version: '0.2.0', modules: ['pkg/modules/knowledge'], packs: [], webui_embedded: false };

const makeFile = (path: string, content: string, version: string, scope: MemoryScope = 'global', project_id?: string): MemoryFileResponse => ({
  scope, project_id, path, content, version, size_bytes: content.length, lines: content.split('\n').length, updated_at: '2026-12-24T08:00:00Z',
});

const toListItem = (f: MemoryFileResponse) => ({
  path: f.path, version: f.version, size_bytes: f.size_bytes, lines: f.lines, updated_at: f.updated_at, is_index: f.path === 'MEMORY.md',
});

function makeClient(overrides: Partial<KnowledgeApi> = {}): KnowledgeApi {
  return {
    listMemory: vi.fn(async () => ({ scope: 'global' as const, items: [] })),
    getMemoryFile: vi.fn(async () => { throw new ApiError(404, 'not_found', 'not found'); }),
    putMemoryFile: vi.fn(async () => ({ scope: 'global' as const, path: 'MEMORY.md', created: true, version: 'sha256:v1', bytes_written: 4 })),
    deleteMemoryFile: vi.fn(async () => undefined),
    listSkills: vi.fn(async () => ({ items: [], agents_md: { path: '', loaded: false, truncated: false, lines: 0, total_lines: 0 } })),
    ...overrides,
  };
}

function setInputValue(el: HTMLInputElement | HTMLTextAreaElement, value: string) {
  const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  Object.getOwnPropertyDescriptor(proto, 'value')?.set?.call(el, value);
  el.dispatchEvent(new Event('input', { bubbles: true }));
  el.dispatchEvent(new Event('change', { bubbles: true }));
}

function clickButton(text: string) {
  const btn = [...container.querySelectorAll('button')].find((el) => el.textContent?.includes(text));
  expect(btn, `expected button "${text}"`).toBeTruthy();
  btn!.click();
}

async function renderTab(props: Partial<KnowledgeSettingsTabProps> = {}) {
  const client = props.knowledgeClient ?? makeClient();
  await act(async () => {
    root.render(
      <KnowledgeSettingsTab
        open
        activeSessionId="ses_1"
        activeSessionTitle="Demo Session"
        activeProjectId="prj_alpha"
        projects={PROJECTS}
        runtimeCapabilities={ENABLED_CAPS}
        knowledgeClient={client}
        notify={vi.fn()}
        {...props}
      />,
    );
  });
  return client;
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  container = document.createElement('div');
  document.body.appendChild(container);
  root = createRoot(container);
});

afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.restoreAllMocks();
});

describe('KnowledgeSettingsTab DOM flows', () => {
  it('lists global & project memory, switches projects, and creates a file with create_only', async () => {
    const store: Record<string, MemoryFileResponse> = {
      'global:MEMORY.md': makeFile('MEMORY.md', '# Global Index\n', 'sha256:g1'),
      'project:prj_alpha:topics/arch.md': makeFile('topics/arch.md', '# Alpha Arch\n', 'sha256:p1', 'project', 'prj_alpha'),
    };
    const keyOf = (scope: MemoryScope, path: string, projectId?: string) => (scope === 'global' ? `global:${path}` : `project:${projectId}:${path}`);

    const client = makeClient({
      listMemory: vi.fn(async ({ scope, project_id }) => ({
        scope,
        project_id,
        items: Object.values(store).filter((f) => f.scope === scope && (scope === 'global' || f.project_id === project_id)).map(toListItem),
      })),
      getMemoryFile: vi.fn(async ({ scope, project_id, path }) => {
        const hit = store[keyOf(scope, path, project_id)];
        if (!hit) throw new ApiError(404, 'not_found', 'missing');
        return hit;
      }),
      putMemoryFile: vi.fn(async (input) => {
        const created = makeFile(input.path, input.content, 'sha256:created1', input.scope, input.project_id);
        store[keyOf(input.scope, input.path, input.project_id)] = created;
        return { scope: input.scope, project_id: input.project_id, path: input.path, created: true, version: created.version, bytes_written: created.size_bytes };
      }),
    });

    await renderTab({ knowledgeClient: client });
    expect(container.textContent).toContain('MEMORY.md');
    expect(container.textContent).toContain('索引');
    expect(container.textContent).toContain('保存后新会话生效，不破坏当前会话缓存');

    await act(async () => clickButton('项目记忆'));
    expect(client.listMemory).toHaveBeenCalledWith({ scope: 'project', project_id: 'prj_alpha' }, expect.any(AbortSignal));
    expect(container.textContent).toContain('topics/arch.md');

    await act(async () => clickButton('新建'));
    await act(async () => {
      setInputValue(container.querySelector<HTMLInputElement>('input[aria-label="记忆文件路径"]')!, 'topics/testing.md');
      setInputValue(container.querySelector<HTMLTextAreaElement>('textarea[aria-label="记忆文件内容"]')!, '# Testing rules\n');
    });
    await act(async () => clickButton('创建并保存'));

    expect(client.putMemoryFile).toHaveBeenCalledWith({
      scope: 'project', project_id: 'prj_alpha', path: 'topics/testing.md', content: '# Testing rules\n', create_only: true,
    });
    expect(container.textContent).toContain('topics/testing.md');
  });

  it('handles 409 conflict with remote comparison, save_conflict_draft echo, and reload remote', async () => {
    let remote = makeFile('MEMORY.md', 'initial line', 'sha256:v1');
    const client = makeClient({
      listMemory: vi.fn(async () => ({ scope: 'global' as const, items: [toListItem(remote)] })),
      getMemoryFile: vi.fn(async () => remote),
      putMemoryFile: vi.fn(async (input) => {
        remote = makeFile('MEMORY.md', 'remote updated content', 'sha256:v2');
        throw new ApiError(409, 'conflict', 'memory file version conflict', {
          current_version: remote.version,
          current_content: remote.content,
          ...(input.save_conflict_draft ? { conflict_draft_path: 'MEMORY.conflict-a1b2c3d4.md' } : {}),
        });
      }),
    });

    await renderTab({ knowledgeClient: client });
    const textarea = () => container.querySelector<HTMLTextAreaElement>('textarea[aria-label="记忆文件内容"]')!;
    await act(async () => setInputValue(textarea(), 'my local edits'));
    await act(async () => clickButton('保存'));
    expect(container.textContent).toContain('检测到版本冲突');
    expect(container.textContent).toContain('remote updated content');
    expect(textarea().value).toBe('my local edits');

    await act(async () => clickButton('保留我的修改并保存冲突草稿'));
    expect(client.putMemoryFile).toHaveBeenLastCalledWith({
      scope: 'global', project_id: undefined, path: 'MEMORY.md', content: 'my local edits', expected_version: 'sha256:v1', save_conflict_draft: true,
    });
    expect(container.textContent).toContain('MEMORY.conflict-a1b2c3d4.md');

    await act(async () => clickButton('重新加载远端版本'));
    expect(textarea().value).toBe('remote updated content');
    expect(container.textContent).not.toContain('检测到版本冲突');
  });

  it('blocks 422 secret_detected with rule name without losing user draft', async () => {
    const file = makeFile('MEMORY.md', 'clean', 'sha256:v1');
    const client = makeClient({
      listMemory: vi.fn(async () => ({ scope: 'global' as const, items: [toListItem(file)] })),
      getMemoryFile: vi.fn(async () => file),
      putMemoryFile: vi.fn(async () => { throw new ApiError(422, 'secret_detected', 'plaintext secret detected', { rule: 'openai_api_key' }); }),
    });

    await renderTab({ knowledgeClient: client });
    const textarea = container.querySelector<HTMLTextAreaElement>('textarea[aria-label="记忆文件内容"]')!;
    const secretDraft = 'keep this note + sk-test-secret-value';
    await act(async () => setInputValue(textarea, secretDraft));
    await act(async () => clickButton('保存'));
    expect(container.textContent).toContain('检测到明文密钥');
    expect(container.textContent).toContain('openai_api_key');
    expect(textarea.value).toBe(secretDraft);
  });

  it('requires two-step confirmation for DELETE /api/memory/file with expected_version and clears selection after 204', async () => {
    const file = makeFile('topics/obsolete.md', 'old note', 'sha256:del1');
    let deleted = false;
    const client = makeClient({
      listMemory: vi.fn(async () => ({ scope: 'global' as const, items: deleted ? [] : [toListItem(file)] })),
      getMemoryFile: vi.fn(async () => file),
      deleteMemoryFile: vi.fn(async () => { deleted = true; }),
    });

    await renderTab({ knowledgeClient: client });
    await act(async () => container.querySelector<HTMLButtonElement>('button[aria-label="删除 topics/obsolete.md"]')!.click());
    expect(client.deleteMemoryFile).not.toHaveBeenCalled();
    expect(container.textContent).toContain('确认彻底删除');

    await act(async () => clickButton('确认真删'));
    expect(client.deleteMemoryFile).toHaveBeenCalledWith({ scope: 'global', project_id: undefined, path: 'topics/obsolete.md', expected_version: 'sha256:del1' });
    expect(container.querySelector('textarea[aria-label="记忆文件内容"]')).toBeNull();
  });

  it('queries GET /api/skills with mutually exclusive session_id / project_id / none and renders AGENTS.md truncation + archived skills', async () => {
    const client = makeClient({
      listSkills: vi.fn(async () => ({
        items: [
          { name: 'go-testing', description: 'Run Go tests cleanly', source: 'workspace', path: '/repo/alpha/.agents/skills/go-testing/SKILL.md', archived: false },
          { name: 'legacy-pack-skill', description: 'Archived helper', source: 'pack:ops', path: '/home/.eri/packs/ops/skills/legacy/SKILL.md', archived: true },
        ],
        agents_md: { path: '/repo/alpha/AGENTS.md', loaded: true, truncated: true, lines: 120, total_lines: 340 },
      })),
    });

    await renderTab({ activeSessionId: 'ses_99', activeProjectId: 'prj_alpha', knowledgeClient: client });
    await act(async () => clickButton('技能与规则'));
    expect(client.listSkills).toHaveBeenLastCalledWith({ session_id: 'ses_99' }, expect.any(AbortSignal));
    expect(container.textContent).toContain('/repo/alpha/AGENTS.md');
    expect(container.textContent).toContain('已截断');
    expect(container.textContent).toContain('120 / 340 行');
    expect(container.textContent).toContain('go-testing');
    expect(container.textContent).toContain('pack:ops');
    expect(container.textContent).toContain('archived');
    expect(container.textContent).toContain('不进入 L0 索引');

    await renderTab({ activeSessionId: '', activeProjectId: 'prj_alpha', knowledgeClient: client });
    expect(client.listSkills).toHaveBeenLastCalledWith({ project_id: 'prj_alpha' }, expect.any(AbortSignal));

    await renderTab({ activeSessionId: '', activeProjectId: '', projects: [], knowledgeClient: client });
    expect(client.listSkills).toHaveBeenLastCalledWith({}, expect.any(AbortSignal));
  });

  it('renders calm unavailable empty state when knowledge module is not mounted or returns 404', async () => {
    const clientCap = makeClient();
    await renderTab({ runtimeCapabilities: { version: '0.2.0', modules: ['pkg/modules/workspace'], packs: [], webui_embedded: false }, knowledgeClient: clientCap });
    expect(container.textContent).toContain('知识模块未启用');
    expect(clientCap.listMemory).not.toHaveBeenCalled();

    const client404 = makeClient({ listMemory: vi.fn(async () => { throw new ApiError(404, 'not_found', 'route not found'); }) });
    await renderTab({ runtimeCapabilities: null, knowledgeClient: client404 });
    expect(container.textContent).toContain('知识模块未启用');
  });

  it('integrates KnowledgeSettingsTab into SettingsModal without requiring extra props', async () => {
    const client = makeClient();
    const session: Session = {
      id: 'ses_modal', projectId: 'prj_alpha', title: 'Modal Session', updatedAt: '10:00',
      modelId: 'mock/eval', status: 'idle', bindingMode: 'bound_repo', localDir: '/repo/alpha', activeRunId: '',
    };
    const workbench = {
      theme: 'light', settingsOpen: true, settingsInitialTab: 'knowledge', closeSettings: vi.fn(),
      packs: [], enabledPacks: { coding: false, inspector: false, automation: false },
      projects: PROJECTS, activeSessionId: session.id, activeSession: session,
      runtimeCapabilities: ENABLED_CAPS, runtimeConnected: true, notify: vi.fn(),
    } as unknown as WorkbenchStateContextValue;

    await act(async () => {
      root.render(
        <WorkbenchStateContext.Provider value={workbench}>
          <SettingsModal knowledgeClient={client} />
        </WorkbenchStateContext.Provider>,
      );
    });
    expect(document.body.textContent).toContain('记忆与技能');
    expect(client.listMemory).toHaveBeenCalledWith({ scope: 'global' }, expect.any(AbortSignal));
  });
});
