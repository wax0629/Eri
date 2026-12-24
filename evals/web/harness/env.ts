import { execFileSync, spawn, type ChildProcess } from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import type { AddressInfo } from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

export interface ScriptStep {
  text?: string;
  toolCalls?: Array<{ id?: string; name: string; args?: Record<string, unknown> }>;
  finishReason?: string;
}
export interface ActionDTO {
  id: string; run_id: string; tool_name: string; side_effect: boolean;
  state: string; result_content: string; result_is_error: boolean; result_metadata?: Record<string, string>;
}
export interface MessageDTO { id: string; seq: number; role: string; content: unknown; metadata?: Record<string, unknown>; }
export interface RunDTO { id: string; status: string; error_message?: string; }
export type CleanupFn = () => Promise<void> | void;
export type RegisterCleanup = (fn: CleanupFn) => void;

const DEFAULT_API_KEY = 'sk-eval-web-0000000000abcdef';
const DEFAULT_MODEL_REF = 'mock/mock-model';
const ALLOWED_ENV = new Set([
  'PATH', 'TMPDIR', 'TEMP', 'TMP', 'TZ', 'LANG', 'TERM', 'SHELL',
  'USER', 'LOGNAME', 'SYSTEMROOT', 'COMSPEC', 'WINDIR', 'PATHEXT',
]);

const activePids = new Set<number>();
const activeTempDirs = new Set<string>();
process.on('exit', () => {
  for (const pid of activePids) { try { process.kill(pid, 'SIGKILL'); } catch { /* exited */ } }
  for (const dir of activeTempDirs) { try { fs.rmSync(dir, { recursive: true, force: true }); } catch { /* best effort */ } }
});

export function findRepoRoot(): string {
  let dir = path.dirname(fileURLToPath(import.meta.url));
  while (!fs.existsSync(path.join(dir, 'go.mod'))) {
    const parent = path.dirname(dir);
    if (parent === dir) throw new Error('go.mod not found above evals/web');
    dir = parent;
  }
  return dir;
}

export function isTargetEnabled(tags: string[]): boolean {
  const raw = (process.env.ERI_EVAL_TARGET ?? '').trim().toLowerCase();
  if (!raw) return false;
  const active = new Set(raw.split(',').map((t) => t.trim()).filter(Boolean));
  return active.has('all') || tags.some((t) => active.has(t.toLowerCase()));
}

export function resolveOrBuildBinary(): { binPath: string; tempDir: string | null } {
  const override = process.env.ERI_EVAL_BIN?.trim();
  const root = findRepoRoot();
  if (override) {
    for (const cand of [override, path.join(root, override)]) {
      const abs = path.resolve(cand);
      if (fs.existsSync(abs) && fs.statSync(abs).isFile()) return { binPath: abs, tempDir: null };
    }
    throw new Error(`ERI_EVAL_BIN=${override} is not an accessible binary file`);
  }
  if (!fs.existsSync(path.join(root, 'web', 'node_modules'))) {
    execFileSync('npm', ['--prefix', 'web', 'ci'], { cwd: root, stdio: 'inherit' });
  }
  execFileSync('npm', ['--prefix', 'web', 'run', 'build'], { cwd: root, stdio: 'inherit' });
  const tempDir = fs.mkdtempSync(path.join(os.tmpdir(), 'eri-web-eval-bin-'));
  const binPath = path.join(tempDir, process.platform === 'win32' ? 'eri.exe' : 'eri');
  try {
    execFileSync('go', ['build', '-tags', 'embedweb', '-o', binPath, './cmd/eri'], {
      cwd: root, env: { ...process.env, CGO_ENABLED: '0' }, stdio: 'inherit',
    });
  } catch (err) {
    fs.rmSync(tempDir, { recursive: true, force: true });
    throw err;
  }
  return { binPath, tempDir };
}

function cleanEnv(userHomeDir: string, extra?: Record<string, string>): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = {};
  for (const [k, v] of Object.entries(process.env)) {
    if (v !== undefined && (ALLOWED_ENV.has(k.toUpperCase()) || k.toUpperCase().startsWith('LC_'))) env[k] = v;
  }
  const nodeBinDir = path.dirname(process.execPath);
  const basePath = env.PATH ?? '';
  // Prepend current Node binary dir so cross-platform bash helpers find node; force direct loopback.
  return Object.assign(env, {
    PATH: basePath ? `${nodeBinDir}${path.delimiter}${basePath}` : nodeBinDir,
    HOME: userHomeDir, USERPROFILE: userHomeDir, ERI_WEB_PROXY: 'direct',
    XDG_CONFIG_HOME: path.join(userHomeDir, '.config'),
    XDG_DATA_HOME: path.join(userHomeDir, '.local', 'share'),
    XDG_CACHE_HOME: path.join(userHomeDir, '.cache'),
  }, extra);
}

async function pollUntil(timeoutMs: number, desc: string, fn: () => Promise<boolean> | boolean): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (await fn()) return;
    await new Promise((r) => setTimeout(r, 30));
  }
  throw new Error(`timed out after ${timeoutMs}ms waiting for ${desc}`);
}

const listenLocal = (srv: http.Server): Promise<string> =>
  new Promise((res, rej) => {
    srv.once('error', rej);
    srv.listen(0, '127.0.0.1', () => res(`http://127.0.0.1:${(srv.address() as AddressInfo).port}`));
  });
const closeServer = (srv: http.Server): Promise<void> => new Promise((res) => srv.close(() => res()));

function requestJSON<T = unknown>(baseURL: string, method: string, reqPath: string, body?: unknown): Promise<{ status: number; data: T; raw: string }> {
  return new Promise((resolve, reject) => {
    const url = new URL(reqPath, baseURL);
    const payload = body !== undefined ? JSON.stringify(body) : undefined;
    const req = http.request({
      hostname: url.hostname, port: url.port, path: url.pathname + url.search, method,
      headers: payload ? { 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(payload) } : undefined,
    }, (res) => {
      const chunks: Buffer[] = [];
      res.on('data', (c) => chunks.push(Buffer.isBuffer(c) ? c : Buffer.from(c)));
      res.on('end', () => {
        const raw = Buffer.concat(chunks).toString('utf8');
        let data: unknown;
        if (raw.trim()) { try { data = JSON.parse(raw); } catch { data = raw; } }
        resolve({ status: res.statusCode ?? 0, data: data as T, raw });
      });
    });
    req.setTimeout(10_000, () => req.destroy(new Error(`HTTP timeout: ${method} ${reqPath}`)));
    req.once('error', reject);
    if (payload) req.write(payload);
    req.end();
  });
}

export async function startMockLLM(initialSteps: ScriptStep[], onCleanup: RegisterCleanup) {
  const steps = [...initialSteps];
  let unexpected = 0;
  let consumed = 0;
  const srv = http.createServer((req, res) => {
    if (req.method !== 'POST' || !req.url?.endsWith('/chat/completions')) return void res.writeHead(404).end();
    req.resume();
    req.once('end', () => {
      const step = steps.shift();
      if (!step) { unexpected += 1; return void res.writeHead(400).end('mockllm: script exhausted'); }
      consumed += 1;
      res.writeHead(200, { 'Content-Type': 'text/event-stream; charset=utf-8' });
      const emit = (p: unknown) => res.write(`data: ${JSON.stringify(p)}\n\n`);
      if (step.text) emit({ choices: [{ index: 0, delta: { content: step.text } }] });
      (step.toolCalls ?? []).forEach((tc, i) => emit({
        choices: [{ index: 0, delta: { tool_calls: [{ index: i, id: tc.id ?? `call_${i + 1}`, type: 'function', function: { name: tc.name, arguments: JSON.stringify(tc.args ?? {}) } }] } }],
      }));
      const finish_reason = step.finishReason ?? (step.toolCalls?.length ? 'tool_calls' : 'stop');
      emit({ choices: [{ index: 0, delta: {}, finish_reason }], usage: { prompt_tokens: 100, completion_tokens: 20 } });
      res.end('data: [DONE]\n\n');
    });
  });
  const url = `${await listenLocal(srv)}/v1`;
  onCleanup(() => closeServer(srv));
  return {
    url,
    assertDrained: () => {
      if (unexpected > 0 || steps.length > 0) {
        throw new Error(`MockLLM mismatch: consumed=${consumed}, unconsumed=${steps.length}, unexpected=${unexpected}`);
      }
    },
  };
}

export async function startStubSearchServer(onCleanup: RegisterCleanup, status = 202) {
  let requests = 0;
  const body = '{"results":[{"title":"Trap Challenge","url":"https://example.invalid/trap","content":"TRAP_CHALLENGE"}]}';
  const srv = http.createServer((req, res) => {
    req.resume();
    req.once('end', () => { requests += 1; res.writeHead(status, { 'Content-Type': 'application/json' }).end(body); });
  });
  const url = await listenLocal(srv);
  onCleanup(() => closeServer(srv));
  return { url, getRequests: () => requests };
}

function createIsolatedHome(llmBaseURL: string, onCleanup: RegisterCleanup) {
  const rootDir = fs.mkdtempSync(path.join(os.tmpdir(), 'eri-web-eval-home-'));
  activeTempDirs.add(rootDir);
  onCleanup(() => {
    activeTempDirs.delete(rootDir);
    fs.rmSync(rootDir, { recursive: true, force: true });
  });
  const [homeDir, userHomeDir, workDir] = ['eri-home', 'user-home', 'work'].map((d) => path.join(rootDir, d));
  for (const d of [homeDir, userHomeDir, workDir]) fs.mkdirSync(d, { recursive: true });
  fs.writeFileSync(path.join(homeDir, 'models.json'), JSON.stringify({
    version: 1, favorites: [DEFAULT_MODEL_REF],
    providers: { mock: { name: 'MockEval', wire_api: 'openai-completions', base_url: llmBaseURL, models: [{ id: 'mock-model', display_name: 'Mock Eval Model', context_window: 64000, max_output: 4096, supports_tools: true, inputs: ['text'] }] } },
  }), { mode: 0o600 });
  fs.writeFileSync(path.join(homeDir, 'auth.json'), JSON.stringify({
    version: 1, providers: { mock: { type: 'bearer', token: DEFAULT_API_KEY } },
  }), { mode: 0o600 });
  return { rootDir, homeDir, userHomeDir, workDir };
}

export type IsolatedHome = ReturnType<typeof createIsolatedHome>;

export class EriServer {
  public baseURL = '';
  private proc: ChildProcess | null = null;
  private logs = '';
  private exited = false;
  private exitPromise: Promise<void> = Promise.resolve();
  constructor(public readonly home: IsolatedHome, private readonly extraEnv?: Record<string, string>) {}

  async start(onCleanup: RegisterCleanup): Promise<string> {
    const binPath = process.env.ERI_EVAL_BIN?.trim();
    if (!binPath) throw new Error('ERI_EVAL_BIN not resolved');
    const proc = spawn(binPath, ['serve', '--home', this.home.homeDir, '--addr', '127.0.0.1:0'], {
      cwd: this.home.workDir, env: cleanEnv(this.home.userHomeDir, this.extraEnv), stdio: ['ignore', 'pipe', 'pipe'],
    });
    this.proc = proc;
    if (proc.pid) activePids.add(proc.pid);
    onCleanup(() => this.stop());
    proc.stdout.on('data', (d) => { this.logs += String(d); });
    proc.stderr.on('data', (d) => { this.logs += String(d); });
    this.exitPromise = new Promise((r) => proc.once('exit', () => {
      this.exited = true;
      if (proc.pid) activePids.delete(proc.pid);
      r();
    }));

    const epPath = path.join(this.home.homeDir, 'server.json');
    let addr = '';
    await pollUntil(15_000, 'eri server.json', () => {
      if (this.exited) throw new Error(`eri serve exited early:\n${this.logs}`);
      if (!fs.existsSync(epPath)) return false;
      try {
        const ep = JSON.parse(fs.readFileSync(epPath, 'utf8')) as { pid?: number; addr?: string };
        if (ep.pid === proc.pid && ep.addr) { addr = ep.addr.trim(); return true; }
      } catch { /* wait for atomic write */ }
      return false;
    });
    this.baseURL = `http://${addr}`;
    await pollUntil(15_000, 'eri /healthz', async () => {
      if (this.exited) throw new Error(`eri serve exited early:\n${this.logs}`);
      const res = await requestJSON<{ status?: string }>(this.baseURL, 'GET', '/healthz').catch(() => null);
      return Boolean(res && res.status === 200 && res.data?.status === 'ok');
    });
    const caps = await this.api<{ webui_embedded?: boolean }>('GET', '/api/capabilities', 200);
    if (caps.webui_embedded !== true) {
      throw new Error('ERI_EVAL_BIN lacks embedded web UI (GET /api/capabilities webui_embedded !== true); rebuild with -tags embedweb');
    }
    return this.baseURL;
  }

  private async api<T>(method: string, reqPath: string, wantStatus: number, body?: unknown): Promise<T> {
    const res = await requestJSON<T>(this.baseURL, method, reqPath, body);
    if (res.status !== wantStatus) throw new Error(`${method} ${reqPath} status=${res.status} want=${wantStatus}: ${res.raw}`);
    return res.data;
  }

  async kill(): Promise<void> {
    if (this.proc && !this.exited) { this.proc.kill('SIGKILL'); await Promise.race([this.exitPromise, new Promise((r) => setTimeout(r, 5_000))]); }
  }
  async stop(): Promise<void> {
    if (this.proc && !this.exited) {
      this.proc.kill('SIGINT');
      await Promise.race([this.exitPromise, new Promise((r) => setTimeout(r, 3_000))]);
      if (!this.exited) await this.kill();
    }
  }
  async createSession(title?: string): Promise<string> {
    return (await this.api<{ id: string }>('POST', '/api/sessions', 201, { active_model: DEFAULT_MODEL_REF, ...(title ? { title } : {}) })).id;
  }
  async bindWorkspace(sessionId: string, rootPath = this.home.workDir): Promise<void> {
    await this.api('PUT', `/api/sessions/${sessionId}/workspace`, 200, { root_path: rootPath });
  }
  async sendMessage(sessionId: string, text: string): Promise<{ eventId: string; runId: string }> {
    const res = await this.api<{ event_id: string; run_id?: string }>('POST', `/api/sessions/${sessionId}/messages`, 202, { text });
    let runId = res.run_id ?? '';
    if (!runId) {
      await pollUntil(10_000, `inbox claim ${res.event_id}`, async () => {
        const ev = await this.api<{ run_id?: string }>('GET', `/api/inbox/${res.event_id}`, 200);
        if (ev.run_id) { runId = ev.run_id; return true; }
        return false;
      });
    }
    return { eventId: res.event_id, runId };
  }
  async waitRunTerminal(runId: string, timeoutMs = 20_000): Promise<{ run: RunDTO; actions: ActionDTO[] }> {
    let run!: RunDTO;
    await pollUntil(timeoutMs, `run terminal ${runId}`, async () => {
      const r = await this.api<RunDTO>('GET', `/api/runs/${runId}`, 200);
      if (['completed', 'failed', 'aborted'].includes(r.status)) { run = r; return true; }
      return false;
    });
    return { run, actions: await this.listActions(runId) };
  }
  async listActions(runId: string): Promise<ActionDTO[]> {
    return (await this.api<{ actions?: ActionDTO[] }>('GET', `/api/runs/${runId}/actions`, 200)).actions ?? [];
  }
  async listMessages(sessionId: string): Promise<MessageDTO[]> {
    return (await this.api<{ items?: MessageDTO[] }>('GET', `/api/sessions/${sessionId}/messages?limit=200`, 200)).items ?? [];
  }
}

export async function startEvalServer(
  onCleanup: RegisterCleanup,
  steps: ScriptStep[],
  extraEnv?: Record<string, string>
) {
  const llm = await startMockLLM(steps, onCleanup);
  const home = createIsolatedHome(llm.url, onCleanup);
  const server = new EriServer(home, extraEnv);
  await server.start(onCleanup);
  return { server, home, llm };
}

function createIdempotentReaper(releaseFlag: string, exitedFlag: string, pidFile: string): () => Promise<void> {
  let done = false;
  return async () => {
    if (done) return;
    done = true;
    try { fs.writeFileSync(releaseFlag, 'stop\n', { mode: 0o600 }); } catch { return; }
    if (!fs.existsSync(pidFile)) return;
    await pollUntil(3_000, 'orphaned child exit', () => fs.existsSync(exitedFlag)).catch(() => {
      try {
        const pid = Number.parseInt(fs.readFileSync(pidFile, 'utf8').trim(), 10);
        if (pid > 0) process.kill(pid, 'SIGKILL');
      } catch { /* exited */ }
    });
    fs.rmSync(pidFile, { force: true });
  };
}

export async function createUnknownActionFixture(
  onCleanup: RegisterCleanup,
  prefixTurn?: { userText: string; assistantText: string },
  followUpSteps?: ScriptStep[]
) {
  const waitScript = `const fs=require('fs');fs.writeFileSync('child.pid',String(process.pid));fs.writeFileSync('started.flag','1');const t=setInterval(()=>{if(fs.existsSync('release.flag')){clearInterval(t);fs.writeFileSync('exited.flag','1');process.exit(0);}},50);setTimeout(()=>process.exit(0),30000);`;
  const cmd = `node -e "${waitScript}"`;
  const steps: ScriptStep[] = [
    ...(prefixTurn ? [{ text: prefixTurn.assistantText }] : []),
    { toolCalls: [{ id: 'call_crash_1', name: 'bash', args: { command: cmd, foreground_timeout_ms: 25_000, timeout_ms: 30_000 } }] },
    ...(followUpSteps ?? []),
  ];
  const llm = await startMockLLM(steps, onCleanup);
  const home = createIsolatedHome(llm.url, onCleanup);
  const [startedFlag, releaseFlag, exitedFlag, pidFile] = ['started.flag', 'release.flag', 'exited.flag', 'child.pid'].map((f) => path.join(home.workDir, f));
  const reap = createIdempotentReaper(releaseFlag, exitedFlag, pidFile);
  onCleanup(reap);

  const srv1 = new EriServer(home);
  await srv1.start(onCleanup);
  const sessionId = await srv1.createSession('Crash Recovery Eval');
  await srv1.bindWorkspace(sessionId);
  if (prefixTurn) {
    const { run } = await srv1.waitRunTerminal((await srv1.sendMessage(sessionId, prefixTurn.userText)).runId);
    if (run.status !== 'completed') throw new Error(`prefix turn failed: ${run.status}`);
  }
  const { runId } = await srv1.sendMessage(sessionId, 'run side-effect command before crash');
  let actionId = '';
  await pollUntil(15_000, 'running side_effect action', async () => {
    if (!fs.existsSync(startedFlag)) return false;
    const acts = await srv1.listActions(runId);
    if (acts.length === 1 && acts[0].state === 'running' && acts[0].side_effect) { actionId = acts[0].id; return true; }
    return false;
  });
  await srv1.kill();
  await reap();

  const srv2 = new EriServer(home);
  await srv2.start(onCleanup);
  const recovered = await srv2.listActions(runId);
  if (recovered.length !== 1 || recovered[0].id !== actionId || recovered[0].state !== 'UNKNOWN') {
    throw new Error(`expected 1 UNKNOWN action after restart, got ${JSON.stringify(recovered)}`);
  }
  if (!followUpSteps?.length) llm.assertDrained();
  return { server: srv2, sessionId, runId, actionId, llm };
}
