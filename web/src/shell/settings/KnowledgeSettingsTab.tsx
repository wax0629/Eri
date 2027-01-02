import { useCallback, useEffect, useMemo, useRef, useState, type MutableRefObject, type ReactNode } from 'react';
import { BookOpen, Plus, RefreshCw, Trash2 } from 'lucide-react';
import type { RuntimeCapabilities } from '../../api/types';
import {
  formatKnowledgeError,
  getMemoryConflictDetails,
  getSecretDetectedDetails,
  knowledgeApi,
  type KnowledgeApi,
  type ListSkillsQuery,
  type ListSkillsResponse,
  type MemoryConflictDetails,
  type MemoryFileResponse,
  type MemoryListItem,
  type MemoryScope,
  type SecretDetectedDetails,
} from '../../api/knowledge';
import { isApiErrorStatus } from '../../api/transport';
import type { Project } from '../../types/eri';
import { KnowledgeSkillsPane } from './KnowledgeSkillsPane';

export interface KnowledgeSettingsTabProps {
  open: boolean;
  activeSessionId?: string;
  activeSessionTitle?: string;
  activeProjectId?: string;
  projects: Project[];
  runtimeCapabilities: RuntimeCapabilities | null;
  knowledgeClient?: KnowledgeApi;
  notify?: (message: string) => void;
}

const STYLES = {
  danger: { backgroundColor: 'var(--status-danger-bg)', border: '1px solid var(--status-danger-border)', color: 'var(--status-danger-text)' },
  success: { backgroundColor: 'var(--status-success-bg)', border: '1px solid var(--status-success-border)', color: 'var(--status-success-text)' },
  warning: { backgroundColor: 'var(--status-warning-bg)', border: '1px solid var(--status-warning-border)' },
  info: { backgroundColor: 'var(--status-info-bg)', color: 'var(--status-info-text)', border: '1px solid var(--status-info-border)' },
  outline: { color: 'var(--text-secondary)', border: '1px solid var(--border-default)' },
  outlinePrimary: { color: 'var(--text-primary)', border: '1px solid var(--border-default)' },
} as const;

const formatBytes = (n: number) => (n < 1024 ? `${n} B` : `${(n / 1024).toFixed(1)} KiB`);
const isAbortError = (err: unknown) => err instanceof DOMException && err.name === 'AbortError';

function nextController(ref: MutableRefObject<AbortController | null>): AbortController {
  ref.current?.abort();
  const ctrl = new AbortController();
  ref.current = ctrl;
  return ctrl;
}

function formatUpdatedAt(iso: string): string {
  if (!iso) return '';
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' });
}

interface EditorFeedback {
  error: string | null;
  notice: string | null;
  secret: SecretDetectedDetails | null;
  conflict: MemoryConflictDetails | null;
  conflictSavedFor: string | null;
  confirmDelete: boolean;
}
const EMPTY_FB: EditorFeedback = { error: null, notice: null, secret: null, conflict: null, conflictSavedFor: null, confirmDelete: false };

function SegmentedTabs<T extends string>({ label, value, options, onChange, fullWidth, disabled }: {
  label: string; value: T; options: readonly (readonly [T, string])[]; onChange: (next: T) => void; fullWidth?: boolean; disabled?: boolean;
}) {
  return (
    <div role="tablist" aria-label={label} className={fullWidth ? 'grid grid-cols-2 rounded-lg p-0.5' : 'inline-flex items-center rounded-lg p-0.5'} style={{ backgroundColor: 'var(--bg-subtle)' }}>
      {options.map(([id, text]) => (
        <button key={id} type="button" role="tab" aria-selected={value === id} disabled={disabled} onClick={() => onChange(id)} className="eri-pressable eri-segment-btn h-6 rounded-md px-2.5 text-[12px]">{text}</button>
      ))}
    </div>
  );
}

function Banner({ tone, className = '', children }: { tone: 'danger' | 'success'; className?: string; children: ReactNode }) {
  return <div role={tone === 'danger' ? 'alert' : undefined} className={`rounded-md px-3 py-2 text-[12px] ${className}`} style={STYLES[tone]}>{children}</div>;
}

export function KnowledgeSettingsTab({
  open, activeSessionId = '', activeSessionTitle = '', activeProjectId = '', projects, runtimeCapabilities, knowledgeClient = knowledgeApi, notify,
}: KnowledgeSettingsTabProps) {
  const [subTab, setSubTab] = useState<'memory' | 'skills'>('memory');
  const [scope, setScope] = useState<MemoryScope>('global');
  const [selectedProjectId, setSelectedProjectId] = useState(() => activeProjectId || projects[0]?.id || '');
  const [moduleUnavailable, setModuleUnavailable] = useState(false);
  const [memoryItems, setMemoryItems] = useState<MemoryListItem[]>([]);
  const [listLoading, setListLoading] = useState(false);
  const [listError, setListError] = useState<string | null>(null);
  const [selectedPath, setSelectedPath] = useState<string | null>(null);
  const [loadedFile, setLoadedFile] = useState<MemoryFileResponse | null>(null);
  const [fileLoading, setFileLoading] = useState(false);
  const [draftContent, setDraftContent] = useState('');
  const [isCreating, setIsCreating] = useState(false);
  const [newPath, setNewPath] = useState('');
  const [createInitialPath, setCreateInitialPath] = useState('');
  const [busy, setBusy] = useState<'idle' | 'saving' | 'deleting'>('idle');
  const [fb, setFb] = useState<EditorFeedback>(EMPTY_FB);
  const [skillsData, setSkillsData] = useState<ListSkillsResponse | null>(null);
  const [skillsLoading, setSkillsLoading] = useState(false);
  const [skillsError, setSkillsError] = useState<string | null>(null);

  const listAbortRef = useRef<AbortController | null>(null);
  const fileAbortRef = useRef<AbortController | null>(null);
  const skillsAbortRef = useRef<AbortController | null>(null);
  const selectedPathRef = useRef<string | null>(null);
  selectedPathRef.current = selectedPath;
  const opEpochRef = useRef(0);
  const activeWriteRef = useRef(0);
  const bumpEpoch = useCallback(() => ++opEpochRef.current, []);

  const capabilitiesKnown = runtimeCapabilities !== null;
  const unavailable = (capabilitiesKnown && !runtimeCapabilities.modules.includes('pkg/modules/knowledge')) || moduleUnavailable;

  useEffect(() => { if (open) setModuleUnavailable(false); }, [open, runtimeCapabilities]);
  useEffect(() => { if (open && activeProjectId && projects.some((p) => p.id === activeProjectId)) setSelectedProjectId(activeProjectId); }, [open, activeProjectId, projects]);
  useEffect(() => {
    setSelectedProjectId((curr) => (curr && projects.some((p) => p.id === curr) ? curr : activeProjectId && projects.some((p) => p.id === activeProjectId) ? activeProjectId : (projects[0]?.id ?? '')));
  }, [activeProjectId, projects]);

  const effectiveProjectId = scope === 'project' ? selectedProjectId : '';
  const selectedProject = useMemo(() => projects.find((p) => p.id === selectedProjectId) ?? null, [projects, selectedProjectId]);
  const skillsProjectId = activeProjectId || (scope === 'project' ? selectedProjectId : '');

  const skillsQuery: ListSkillsQuery = useMemo(() => {
    const sid = activeSessionId.trim();
    if (sid) return { session_id: sid };
    const pid = skillsProjectId.trim();
    return pid ? { project_id: pid } : {};
  }, [activeSessionId, skillsProjectId]);

  const skillsScopeSummary = useMemo(() => {
    if (skillsQuery.session_id) return `当前检视作用域：当前会话 · ${activeSessionTitle ? `${activeSessionTitle} (${skillsQuery.session_id})` : skillsQuery.session_id}`;
    if (skillsQuery.project_id) return `当前检视作用域：项目 · ${projects.find((p) => p.id === skillsQuery.project_id)?.name ?? skillsQuery.project_id}`;
    return '当前检视作用域：全局默认（无绑定会话或项目）';
  }, [skillsQuery, activeSessionTitle, projects]);

  const resetSelection = useCallback(() => {
    setSelectedPath(null);
    setLoadedFile(null);
    setDraftContent('');
  }, []);

  const loadMemoryFile = useCallback(async (targetScope: MemoryScope, projectId: string, path: string): Promise<boolean> => {
    const ctrl = nextController(fileAbortRef);
    setIsCreating(false);
    setSelectedPath(path);
    setFileLoading(true);
    setFb(EMPTY_FB);
    try {
      const res = await knowledgeClient.getMemoryFile({ scope: targetScope, project_id: targetScope === 'project' ? projectId : undefined, path }, ctrl.signal);
      if (ctrl.signal.aborted) return false;
      setLoadedFile(res);
      setDraftContent(res.content);
      return true;
    } catch (error) {
      if (isAbortError(error) || ctrl.signal.aborted) return false;
      setLoadedFile(null);
      setFb({ ...EMPTY_FB, error: formatKnowledgeError(error, '读取记忆文件失败') });
      return false;
    } finally {
      if (!ctrl.signal.aborted) setFileLoading(false);
    }
  }, [knowledgeClient]);

  const loadMemoryList = useCallback(async (options?: { selectPath?: string | null; autoSelectFirst?: boolean; preserveEditor?: boolean; refreshSelected?: boolean }) => {
    if (unavailable) return;
    if (scope === 'project' && !effectiveProjectId) {
      listAbortRef.current?.abort();
      fileAbortRef.current?.abort();
      setMemoryItems([]);
      resetSelection();
      setListError(null);
      setListLoading(false);
      return;
    }
    const ctrl = nextController(listAbortRef);
    setListLoading(true);
    setListError(null);
    try {
      const res = await knowledgeClient.listMemory({ scope, project_id: scope === 'project' ? effectiveProjectId : undefined }, ctrl.signal);
      if (ctrl.signal.aborted) return;
      const items = res.items ?? [];
      setMemoryItems(items);
      if (options?.preserveEditor) return;
      if (options?.selectPath) return void (await loadMemoryFile(scope, effectiveProjectId, options.selectPath));
      if (options?.selectPath === null) return resetSelection();
      const curr = selectedPathRef.current;
      if (options?.refreshSelected && curr) {
        if (items.some((it) => it.path === curr)) return void (await loadMemoryFile(scope, effectiveProjectId, curr));
        if (items.length > 0) await loadMemoryFile(scope, effectiveProjectId, items[0].path);
        else resetSelection();
        if (!ctrl.signal.aborted) setFb({ ...EMPTY_FB, notice: `文件「${curr}」已被外部移除，已刷新列表` });
        return;
      }
      if (curr && items.some((it) => it.path === curr)) return;
      if (options?.autoSelectFirst !== false && items.length > 0) await loadMemoryFile(scope, effectiveProjectId, items[0].path);
      else resetSelection();
    } catch (error) {
      if (isAbortError(error) || ctrl.signal.aborted) return;
      if (isApiErrorStatus(error, 404, 'not_found') && !capabilitiesKnown && scope === 'global') return setModuleUnavailable(true);
      setMemoryItems([]);
      setListError(formatKnowledgeError(error, '读取记忆列表失败'));
    } finally {
      if (!ctrl.signal.aborted) setListLoading(false);
    }
  }, [capabilitiesKnown, effectiveProjectId, knowledgeClient, loadMemoryFile, resetSelection, scope, unavailable]);

  const loadSkills = useCallback(async () => {
    if (unavailable) return;
    const ctrl = nextController(skillsAbortRef);
    setSkillsLoading(true);
    setSkillsError(null);
    try {
      const res = await knowledgeClient.listSkills(skillsQuery, ctrl.signal);
      if (!ctrl.signal.aborted) setSkillsData(res);
    } catch (error) {
      if (isAbortError(error) || ctrl.signal.aborted) return;
      if (isApiErrorStatus(error, 404, 'not_found') && !capabilitiesKnown && !skillsQuery.session_id && !skillsQuery.project_id) return setModuleUnavailable(true);
      setSkillsError(formatKnowledgeError(error, '读取技能与 AGENTS.md 状态失败'));
    } finally {
      if (!ctrl.signal.aborted) setSkillsLoading(false);
    }
  }, [capabilitiesKnown, knowledgeClient, skillsQuery, unavailable]);

  useEffect(() => {
    bumpEpoch();
    activeWriteRef.current += 1;
    setBusy('idle');
    if (!open || unavailable) return;
    setIsCreating(false);
    resetSelection();
    setFb(EMPTY_FB);
    void loadMemoryList({ autoSelectFirst: true });
    return () => { listAbortRef.current?.abort(); fileAbortRef.current?.abort(); };
  }, [open, unavailable, scope, effectiveProjectId, bumpEpoch, loadMemoryList, resetSelection]);

  useEffect(() => {
    if (!open || unavailable || subTab !== 'skills') return;
    void loadSkills();
    return () => skillsAbortRef.current?.abort();
  }, [open, unavailable, subTab, loadSkills]);

  const handleStartCreate = (presetPath = '') => {
    if (busy !== 'idle') return;
    bumpEpoch();
    fileAbortRef.current?.abort();
    setIsCreating(true);
    resetSelection();
    setNewPath(presetPath);
    setCreateInitialPath(presetPath);
    setFb(EMPTY_FB);
  };

  const handleSave = async (saveConflictDraft = false) => {
    if (busy !== 'idle') return;
    if (isCreating && !newPath.trim()) {
      setFb((prev) => ({ ...prev, error: '请输入相对 .md 文件路径，例如 MEMORY.md 或 topics/preferences.md' }));
      return;
    }
    if (!isCreating && !loadedFile) return;
    const epoch = opEpochRef.current;
    const writeId = ++activeWriteRef.current;
    const creating = isCreating;
    const submittedDraft = draftContent;
    setBusy('saving');
    setFb((prev) => ({ ...prev, error: null, notice: null, secret: null }));
    try {
      const res = await knowledgeClient.putMemoryFile(
        creating
          ? { scope, project_id: scope === 'project' ? effectiveProjectId : undefined, path: newPath.trim(), content: submittedDraft, create_only: true }
          : { scope, project_id: scope === 'project' ? effectiveProjectId : undefined, path: loadedFile!.path, content: submittedDraft, expected_version: loadedFile!.version, save_conflict_draft: saveConflictDraft || undefined },
      );
      if (opEpochRef.current !== epoch) return;
      if (creating) { setIsCreating(false); setNewPath(''); setCreateInitialPath(''); }
      notify?.(`${creating ? '已创建记忆文件' : '已保存'} ${res.path}`);
      await loadMemoryList({ selectPath: res.path });
      if (opEpochRef.current !== epoch) return;
      setFb({ ...EMPTY_FB, notice: creating ? `已创建 ${res.path}` : `已保存 ${res.path}` });
    } catch (error) {
      if (opEpochRef.current !== epoch) return;
      const secret = getSecretDetectedDetails(error);
      if (secret) setFb((prev) => ({ ...prev, secret }));
      else if (creating && isApiErrorStatus(error, 409, 'conflict')) setFb((prev) => ({ ...prev, error: '目标记忆文件已存在，请更换文件名或在左侧列表选择后编辑' }));
      else {
        const details = getMemoryConflictDetails(error);
        if (details) {
          setFb((prev) => ({ ...prev, conflict: details, conflictSavedFor: details.conflict_draft_path ? submittedDraft : prev.conflictSavedFor }));
          if (details.conflict_draft_path) {
            notify?.(`已另存冲突草稿：${details.conflict_draft_path}`);
            void loadMemoryList({ preserveEditor: true });
          }
        } else {
          setFb((prev) => ({ ...prev, error: formatKnowledgeError(error, creating ? '创建记忆文件失败' : '保存记忆文件失败') }));
        }
      }
    } finally {
      if (activeWriteRef.current === writeId) setBusy('idle');
    }
  };

  const handleReloadRemote = async () => {
    if (!loadedFile || busy !== 'idle') return;
    const epoch = bumpEpoch();
    if (fb.conflict && !fb.conflict.current_version) {
      setFb(EMPTY_FB);
      await loadMemoryList({ selectPath: null, autoSelectFirst: false });
      if (opEpochRef.current === epoch) notify?.('远端文件已不存在，已刷新列表');
      return;
    }
    const ok = await loadMemoryFile(scope, effectiveProjectId, loadedFile.path);
    if (opEpochRef.current !== epoch) return;
    await loadMemoryList({ preserveEditor: true });
    if (opEpochRef.current === epoch && ok) notify?.('已重新加载远端最新版本');
  };

  const handleConfirmDelete = async () => {
    if (!loadedFile || busy !== 'idle') return;
    const epoch = opEpochRef.current;
    const writeId = ++activeWriteRef.current;
    const deletedPath = loadedFile.path;
    setBusy('deleting');
    setFb((prev) => ({ ...prev, error: null, notice: null }));
    try {
      await knowledgeClient.deleteMemoryFile({ scope, project_id: scope === 'project' ? effectiveProjectId : undefined, path: deletedPath, expected_version: loadedFile.version });
      if (opEpochRef.current !== epoch) return;
      setFb(EMPTY_FB);
      await loadMemoryList({ selectPath: null, autoSelectFirst: false });
      if (opEpochRef.current === epoch) notify?.(`已彻底删除 ${deletedPath}`);
    } catch (error) {
      if (opEpochRef.current !== epoch) return;
      const details = getMemoryConflictDetails(error);
      if (details) {
        setFb({ ...EMPTY_FB, conflict: details, error: '该文件版本已变更，已取消删除；请先核对远端最新版本' });
        void loadMemoryList({ preserveEditor: true });
      } else if (isApiErrorStatus(error, 404, 'not_found')) {
        setFb({ ...EMPTY_FB, notice: '该记忆文件已不存在，已刷新列表' });
        await loadMemoryList({ selectPath: null, autoSelectFirst: false });
      } else {
        setFb((prev) => ({ ...prev, confirmDelete: false, error: formatKnowledgeError(error, '删除记忆文件失败') }));
      }
    } finally {
      if (activeWriteRef.current === writeId) setBusy('idle');
    }
  };

  if (unavailable) {
    return (
      <div className="flex flex-1 flex-col items-center justify-center px-6 py-10 text-center">
        <BookOpen size={20} style={{ color: 'var(--text-muted)' }} aria-hidden="true" />
        <h3 className="mt-3 text-[14px] font-medium" style={{ color: 'var(--text-primary)' }}>知识模块未启用</h3>
        <p className="mt-1.5 max-w-[380px] text-[12.5px] leading-relaxed" style={{ color: 'var(--text-muted)' }}>
          当前后端未装配 pkg/modules/knowledge，记忆管理与技能检视暂不可用。使用标准 eri serve 启动即可默认启用。
        </p>
      </div>
    );
  }

  const isDirty = isCreating
    ? Boolean(draftContent || newPath.trim() !== createInitialPath.trim())
    : loadedFile !== null && draftContent !== loadedFile.content;
  const hasIndexFile = memoryItems.some((item) => item.is_index);
  const saving = busy === 'saving';
  const deleting = busy === 'deleting';
  const locked = busy !== 'idle';
  const conflictDraftAlreadySaved = Boolean(fb.conflict?.conflict_draft_path && fb.conflictSavedFor === draftContent);

  return (
    <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
      <div className="flex shrink-0 items-center justify-between gap-3 px-5 py-3 eri-hairline-b">
        <div className="flex items-center gap-3">
          <h3 className="text-[14px] font-medium" style={{ color: 'var(--text-primary)' }}>记忆与技能</h3>
          <SegmentedTabs label="记忆与技能子视图" value={subTab} options={[['memory', '记忆'], ['skills', '技能与规则']] as const} onChange={setSubTab} disabled={locked} />
        </div>
        <button type="button" onClick={() => (subTab === 'memory' ? void loadMemoryList(isCreating ? { preserveEditor: true } : { refreshSelected: true }) : void loadSkills())} disabled={locked || (subTab === 'memory' ? listLoading || fileLoading : skillsLoading)} className="eri-pressable inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md px-2.5 text-[12px] hover:bg-[var(--bg-hover)]" style={STYLES.outline}>
          <RefreshCw size={12} className={(subTab === 'memory' ? listLoading : skillsLoading) ? 'eri-run-ring' : undefined} />
          <span className="leading-none">刷新</span>
        </button>
      </div>

      {subTab === 'skills' ? (
        <KnowledgeSkillsPane scopeSummary={skillsScopeSummary} loading={skillsLoading} error={skillsError} data={skillsData} />
      ) : (
        <div className="flex min-h-0 flex-1 overflow-hidden">
          <aside aria-label="记忆文件列表" className="flex w-[216px] shrink-0 flex-col overflow-hidden eri-hairline-r" style={{ backgroundColor: 'var(--bg-canvas)' }}>
            <div className="space-y-2 px-2.5 py-2.5 eri-hairline-b">
              <SegmentedTabs label="记忆作用域" value={scope} options={[['global', '全局记忆'], ['project', '项目记忆']] as const} onChange={setScope} fullWidth disabled={locked} />
              {scope === 'project' &&
                (projects.length > 0 ? (
                  <select aria-label="选择记忆所属项目" value={selectedProjectId} disabled={locked} onChange={(e) => setSelectedProjectId(e.target.value)} className="eri-search-input h-7 w-full rounded-md px-2 text-[12px] focus:outline-none">
                    {projects.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}
                  </select>
                ) : (
                  <p className="text-[11.5px] leading-relaxed" style={{ color: 'var(--text-muted)' }}>当前暂无项目，请先在左侧栏新建项目，或切换到「全局记忆」。</p>
                ))}
            </div>

            <div className="flex items-center justify-between px-3 py-2">
              <span className="text-[11.5px] font-medium" style={{ color: 'var(--text-muted)' }}>文件（{memoryItems.length}）</span>
              <button type="button" onClick={() => handleStartCreate('')} disabled={locked || (scope === 'project' && !effectiveProjectId)} className="eri-pressable inline-flex h-6 items-center gap-1 rounded-md px-1.5 text-[11.5px] hover:bg-[var(--bg-hover)]" style={{ color: 'var(--text-secondary)' }}>
                <Plus size={12} /><span className="leading-none">新建</span>
              </button>
            </div>

            <div className="flex-1 overflow-y-auto px-2 pb-2.5">
              {listError && <Banner tone="danger" className="mb-2 px-2.5 text-[11.5px]">{listError}</Banner>}
              {scope === 'project' && !effectiveProjectId ? (
                <div className="px-2 py-6 text-center text-[12px]" style={{ color: 'var(--text-muted)' }}>暂无可用项目</div>
              ) : listLoading && memoryItems.length === 0 ? (
                <div className="px-2 py-6 text-center text-[12px]" style={{ color: 'var(--text-muted)' }}>加载记忆列表…</div>
              ) : memoryItems.length === 0 ? (
                <div className="space-y-2 px-2 py-6 text-center">
                  <p className="text-[12px]" style={{ color: 'var(--text-muted)' }}>当前作用域暂无记忆文件</p>
                  <button type="button" onClick={() => handleStartCreate('MEMORY.md')} disabled={locked} className="eri-pressable inline-flex h-7 items-center rounded-md px-2.5 text-[12px] hover:bg-[var(--bg-hover)]" style={STYLES.outlinePrimary}>新建 MEMORY.md</button>
                </div>
              ) : (
                <div className="space-y-0.5">
                  {memoryItems.map((item) => {
                    const isSelected = !isCreating && selectedPath === item.path;
                    return (
                      <button key={item.path} type="button" disabled={locked} onClick={() => { if (isSelected && loadedFile && !fb.error) return; bumpEpoch(); void loadMemoryFile(scope, effectiveProjectId, item.path); }} data-selected={isSelected ? 'true' : undefined} className="eri-pressable eri-selectable-row flex w-full flex-col gap-0.5 rounded-md px-2.5 py-2 text-left">
                        <div className="flex min-w-0 items-center justify-between gap-1.5">
                          <span title={item.path} className="truncate font-mono text-[12px]" style={{ color: isSelected ? 'var(--text-primary)' : 'var(--text-secondary)', fontWeight: isSelected ? 500 : 400 }}>{item.path}</span>
                          {item.is_index && <span className="shrink-0 rounded-xs px-1 py-0.5 text-[10.5px] leading-none" style={STYLES.info}>索引</span>}
                        </div>
                        <span className="truncate tabular-nums text-[11px]" style={{ color: 'var(--text-muted)' }}>{item.lines} 行 · {formatBytes(item.size_bytes)}</span>
                      </button>
                    );
                  })}
                </div>
              )}
            </div>
          </aside>

          <section aria-label="记忆内容编辑器" className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
            {scope === 'project' && !effectiveProjectId ? (
              <div className="flex flex-1 flex-col items-center justify-center px-6 text-center">
                <p className="text-[13px]" style={{ color: 'var(--text-secondary)' }}>当前没有可管理的项目记忆</p>
                <p className="mt-1 text-[12px]" style={{ color: 'var(--text-muted)' }}>先在左侧栏创建项目，或点击左侧「全局记忆」管理跨项目通用偏好。</p>
              </div>
            ) : fileLoading && !isCreating && (!loadedFile || loadedFile.path !== selectedPath) ? (
              <div className="flex flex-1 items-center justify-center text-[12.5px]" style={{ color: 'var(--text-muted)' }}>正在读取记忆正文…</div>
            ) : isCreating || loadedFile ? (
              <>
                {isCreating ? (
                  <div className="shrink-0 space-y-2 px-5 py-3 eri-hairline-b">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>新建记忆文件</span>
                      <span className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>{scope === 'global' ? '全局记忆' : `项目记忆 · ${selectedProject?.name ?? effectiveProjectId}`}</span>
                    </div>
                    <div className="flex items-center gap-2">
                      <input type="text" aria-label="记忆文件路径" value={newPath} readOnly={locked} onChange={(e) => setNewPath(e.target.value)} placeholder="例如 MEMORY.md 或 topics/preferences.md" className="eri-search-input h-8 min-w-0 flex-1 rounded-md px-2.5 font-mono text-[12.5px] focus:outline-none" />
                      {!hasIndexFile && newPath !== 'MEMORY.md' && <button type="button" disabled={locked} onClick={() => setNewPath('MEMORY.md')} className="eri-pressable inline-flex h-8 shrink-0 items-center rounded-md px-2.5 font-mono text-[11.5px] hover:bg-[var(--bg-hover)]" style={STYLES.outline}>MEMORY.md</button>}
                    </div>
                    <p className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>仅支持相对 .md 路径；保存后新会话生效，不破坏当前会话缓存。</p>
                  </div>
                ) : (
                  <div className="flex shrink-0 items-start justify-between gap-3 px-5 py-3 eri-hairline-b">
                    <div className="min-w-0">
                      <div className="flex items-center gap-2">
                        <span className="truncate font-mono text-[13px] font-medium" style={{ color: 'var(--text-primary)' }}>{loadedFile!.path}</span>
                        {loadedFile!.path === 'MEMORY.md' && <span className="shrink-0 rounded-xs px-1.5 py-0.5 text-[10.5px] leading-none" style={STYLES.info}>索引文件</span>}
                      </div>
                      <div className="mt-0.5 flex flex-wrap items-center gap-x-2 text-[11.5px] tabular-nums" style={{ color: 'var(--text-muted)' }}>
                        <span>{loadedFile!.lines} 行</span><span style={{ color: 'var(--text-faint)' }}>·</span><span>{formatBytes(loadedFile!.size_bytes)}</span>
                        {loadedFile!.updated_at && <><span style={{ color: 'var(--text-faint)' }}>·</span><span>更新于 {formatUpdatedAt(loadedFile!.updated_at)}</span></>}
                      </div>
                    </div>
                    <button type="button" onClick={() => setFb((prev) => ({ ...prev, confirmDelete: !prev.confirmDelete }))} disabled={locked} aria-label={`删除 ${loadedFile!.path}`} className="eri-pressable eri-text-action-danger inline-flex h-7 shrink-0 items-center gap-1 rounded-md px-2 text-[12px]">
                      <Trash2 size={12} /><span className="leading-none">删除</span>
                    </button>
                  </div>
                )}

                <div className="flex min-h-0 flex-1 flex-col gap-2.5 overflow-y-auto px-5 py-2.5">
                  {!isCreating && <p className="text-[11.5px]" style={{ color: 'var(--text-muted)' }}>保存后新会话生效，不破坏当前会话缓存。</p>}

                  {!isCreating && fb.confirmDelete && loadedFile && (
                    <Banner tone="danger" className="flex flex-wrap items-center justify-between gap-2">
                      <span>确认永久删除「{loadedFile.path}」？将从磁盘彻底移除且无法恢复。</span>
                      <div className="flex items-center gap-1.5">
                        <button type="button" onClick={() => setFb((prev) => ({ ...prev, confirmDelete: false }))} disabled={deleting} className="eri-pressable inline-flex h-6 items-center rounded-md px-2 text-[11.5px] hover:bg-[var(--bg-hover)]" style={STYLES.outlinePrimary}>取消</button>
                        <button type="button" onClick={() => void handleConfirmDelete()} disabled={deleting} className="eri-pressable eri-btn-danger-soft inline-flex h-6 items-center rounded-md px-2.5 text-[11.5px] font-medium" style={{ border: '1px solid var(--status-danger-border)' }}>{deleting ? '删除中…' : '确认删除'}</button>
                      </div>
                    </Banner>
                  )}

                  {fb.secret && <Banner tone="danger">检测到明文密钥，已拦截保存{fb.secret.rule ? `（命中规则：${fb.secret.rule}）` : ''}。当前编辑草稿已完整保留，请移除敏感凭据后重试。</Banner>}

                  {!isCreating && fb.conflict && (
                    <div role="alert" className="space-y-2 rounded-md px-3 py-2.5 text-[12px]" style={STYLES.warning}>
                      <div className="font-medium" style={{ color: 'var(--status-warning-text)' }}>{fb.conflict.current_version ? '检测到版本冲突：磁盘文件已被其他操作更新' : '检测到版本冲突：磁盘上的原文件已被删除'}</div>
                      {fb.conflict.conflict_draft_path && <div className="text-[12px]" style={{ color: 'var(--status-success-text)' }}>已保存冲突草稿：<code className="ml-1 font-mono text-[11.5px]">{fb.conflict.conflict_draft_path}</code></div>}
                      {fb.conflict.current_version && (
                        <div className="space-y-1">
                          <div className="text-[11.5px]" style={{ color: 'var(--text-secondary)' }}>远端最新版本（可与下方我的草稿对照）</div>
                          <pre className="max-h-[112px] overflow-auto whitespace-pre-wrap break-words rounded px-2.5 py-2 font-mono text-[11.5px]" style={{ backgroundColor: 'var(--bg-canvas)', color: 'var(--text-primary)', border: '1px solid var(--border-subtle)' }}>{fb.conflict.current_content || '（远端文件当前为空）'}</pre>
                        </div>
                      )}
                      <div className="flex flex-wrap items-center gap-2 pt-0.5">
                        <button type="button" onClick={() => void handleSave(true)} disabled={locked || conflictDraftAlreadySaved} className="eri-btn-primary inline-flex h-7 items-center rounded-md px-2.5 text-[12px] font-medium">{conflictDraftAlreadySaved ? '已保存冲突草稿' : '保留我的修改并保存冲突草稿'}</button>
                        <button type="button" onClick={() => void handleReloadRemote()} disabled={locked || fileLoading} className="eri-pressable inline-flex h-7 items-center rounded-md px-2.5 text-[12px] hover:bg-[var(--bg-hover)]" style={STYLES.outlinePrimary}>重新加载远端版本</button>
                      </div>
                    </div>
                  )}

                  {fb.error && <Banner tone="danger">{fb.error}</Banner>}
                  {fb.notice && !fb.conflict && !fb.secret && <Banner tone="success" className="py-1.5">{fb.notice}</Banner>}
                  {!isCreating && fb.conflict && <div className="text-[11.5px]" style={{ color: 'var(--text-secondary)' }}>我的当前草稿</div>}

                  <textarea aria-label="记忆文件内容" value={draftContent} readOnly={locked} onChange={(e) => setDraftContent(e.target.value)} placeholder={isCreating ? '# 标题\n\n使用纯文本 Markdown 记录需要长期保留的偏好或项目约定…' : undefined} className="eri-search-input min-h-[180px] flex-1 resize-none rounded-md p-3 font-mono text-[12.5px] leading-relaxed focus:outline-none" />
                </div>

                <div className="flex shrink-0 items-center justify-between gap-3 px-5 py-2.5 eri-hairline-t">
                  <span className="text-[11.5px]" style={{ color: isDirty ? 'var(--status-warning-text)' : 'var(--text-muted)' }}>{isDirty ? '有未保存更改' : isCreating ? '新建 Markdown 记忆' : '已与磁盘同步'}</span>
                  <div className="flex items-center gap-2">
                    <button type="button" onClick={() => { if (isCreating) { setIsCreating(false); setFb(EMPTY_FB); if (memoryItems[0]) void loadMemoryFile(scope, effectiveProjectId, memoryItems[0].path); } else if (loadedFile) { setDraftContent(loadedFile.content); setFb(EMPTY_FB); } }} disabled={locked || (!isCreating && !isDirty)} className="eri-pressable inline-flex h-7 items-center rounded-md px-2.5 text-[12px] hover:bg-[var(--bg-hover)]" style={STYLES.outline}>{isCreating ? '取消' : '还原'}</button>
                    <button type="button" onClick={() => void handleSave(false)} disabled={locked || (isCreating ? !newPath.trim() : !isDirty)} className="eri-btn-primary inline-flex h-7 items-center rounded-md px-3 text-[12px] font-medium">{saving ? (isCreating ? '创建中…' : '保存中…') : isCreating ? '创建并保存' : '保存'}</button>
                  </div>
                </div>
              </>
            ) : (
              <div className="flex flex-1 flex-col items-center justify-center gap-2 px-6 text-center">
                {fb.error && <Banner tone="danger" className="mb-2 max-w-[360px]">{fb.error}</Banner>}
                {fb.notice && <Banner tone="success" className="mb-2 max-w-[360px]">{fb.notice}</Banner>}
                <p className="text-[12.5px]" style={{ color: 'var(--text-muted)' }}>从左侧选择一份记忆文件查看或编辑，或新建一份 Markdown 记忆。</p>
                <button type="button" onClick={() => handleStartCreate(hasIndexFile ? '' : 'MEMORY.md')} className="eri-pressable inline-flex h-7 items-center gap-1 rounded-md px-3 text-[12px] hover:bg-[var(--bg-hover)]" style={STYLES.outlinePrimary}><Plus size={12} /><span className="leading-none">新建记忆文件</span></button>
              </div>
            )}
          </section>
        </div>
      )}
    </div>
  );
}
