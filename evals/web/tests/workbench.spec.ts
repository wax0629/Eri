import fs from 'node:fs';
import path from 'node:path';
import { test as base, expect, type Locator, type Page } from '@playwright/test';
import {
  createUnknownActionFixture,
  isTargetEnabled,
  startEvalServer,
  startStubSearchServer,
  type CleanupFn,
  type RegisterCleanup,
} from '../harness/env.js';

const test = base.extend<{ onCleanup: RegisterCleanup }>({
  onCleanup: async ({}, use) => {
    const stack: CleanupFn[] = [];
    await use((fn) => { stack.push(fn); });
    for (const fn of stack.reverse()) {
      await fn();
    }
  },
});

interface PageMonitors {
  consoleErrors: string[];
  pageErrors: string[];
  failedStatic: string[];
  unexpectedExternal: string[];
  requestedUrls: string[];
  loadedScripts: Array<{ url: string; bodyPromise: Promise<string> }>;
}

const ALLOWED_FONT_HOSTS = new Set(['fonts.googleapis.com', 'fonts.gstatic.com']);
const LAZY_LIB_URL_RE = /\/assets\/.*(pierre|shiki|FilesPanel|InlineActionDiffCard|diffs|trees|wasm)[^/]*\.(js|mjs|css|wasm)(\?|$)/i;
const LAZY_LIB_BODY_RE = /oniguruma|createHighlighter|pierre-dark|pierre-light|file-tree|@pierre\/(?:diffs|trees)|"patterns":\s*\[\s*\{|"repository":\s*\{/i;

async function preparePage(page: Page, baseURL: string, opts?: { captureScripts?: boolean }): Promise<PageMonitors> {
  const baseOrigin = new URL(baseURL).origin;
  const m: PageMonitors = {
    consoleErrors: [],
    pageErrors: [],
    failedStatic: [],
    unexpectedExternal: [],
    requestedUrls: [],
    loadedScripts: [],
  };
  await page.route('**/*', (route) => {
    const raw = route.request().url();
    if (!/^https?:\/\//i.test(raw)) return route.continue();
    const parsed = new URL(raw);
    if (parsed.origin === baseOrigin) return route.continue();
    if (ALLOWED_FONT_HOSTS.has(parsed.hostname)) {
      return route.fulfill({ status: 200, contentType: 'text/css', body: '' });
    }
    m.unexpectedExternal.push(raw);
    return route.abort();
  });
  page.on('console', (msg) => { if (msg.type() === 'error') m.consoleErrors.push(msg.text()); });
  page.on('pageerror', (err) => m.pageErrors.push(err.message));
  page.on('request', (req) => m.requestedUrls.push(req.url()));
  page.on('requestfailed', (req) => {
    const raw = req.url();
    if (!/^https?:\/\//i.test(raw)) return;
    const parsed = new URL(raw);
    if (parsed.origin === baseOrigin && !parsed.pathname.startsWith('/api/')) {
      m.failedStatic.push(`FAILED ${raw}: ${req.failure()?.errorText ?? 'unknown'}`);
    }
  });
  page.on('response', (res) => {
    const raw = res.url();
    if (!/^https?:\/\//i.test(raw)) return;
    const parsed = new URL(raw);
    if (parsed.origin !== baseOrigin || parsed.pathname.startsWith('/api/')) return;
    if (res.status() >= 400) m.failedStatic.push(`${res.status()} ${raw}`);
    else if (opts?.captureScripts && /\.(?:m?js)$/i.test(parsed.pathname)) {
      m.loadedScripts.push({ url: raw, bodyPromise: res.text() });
    }
  });
  return m;
}

function assertClean(m: PageMonitors): void {
  expect(m.consoleErrors, 'zero console.error').toEqual([]);
  expect(m.pageErrors, 'zero pageerror').toEqual([]);
  expect(m.failedStatic, 'zero static resource 404/4xx/5xx/failed').toEqual([]);
  expect(m.unexpectedExternal, 'zero unexpected external network requests').toEqual([]);
}

async function switchTheme(page: Page, mode: 'light' | 'dark'): Promise<void> {
  if ((await page.evaluate(() => document.documentElement.getAttribute('data-theme'))) === mode) return;
  const toggle = page.locator('header button[aria-label*="外观"], header button[title*="外观"]').first();
  await expect(toggle).toBeVisible();
  await toggle.click();
  await expect(page.locator('html')).toHaveAttribute('data-theme', mode);
}

async function assertZeroPressOffset(page: Page, locator: Locator, label: string): Promise<void> {
  await expect(locator).toBeVisible();
  const before = await locator.boundingBox();
  expect(before, `${label} boundingBox`).not.toBeNull();
  await page.mouse.move(before!.x + before!.width / 2, before!.y + before!.height / 2);
  await page.mouse.down();
  const active = await locator.evaluate((el) =>
    new Promise<{ matchedActive: boolean; left: number; top: number; width: number; height: number; transform: string; translate: string; scale: string }>((resolve) =>
      requestAnimationFrame(() => requestAnimationFrame(() => {
        const r = el.getBoundingClientRect();
        const st = getComputedStyle(el);
        resolve({
          matchedActive: el.matches(':active'),
          left: r.left,
          top: r.top,
          width: r.width,
          height: r.height,
          transform: st.transform,
          translate: st.translate,
          scale: st.scale,
        });
      }))
    )
  );
  // Release pointer outside target so non-Radix toggle buttons do not mutate layout mid-loop.
  await page.mouse.move(1, 1);
  await page.mouse.up();
  const openMenu = page.locator('[role="menu"]');
  if (await openMenu.isVisible().catch(() => false)) {
    await page.keyboard.press('Escape');
    await expect(openMenu).toBeHidden();
  }
  await expect(page.locator('body')).not.toHaveAttribute('data-scroll-locked', /.+/);
  expect(active.matchedActive, `${label} entered :active state`).toBe(true);
  expect(Math.abs(active.left - before!.x), `${label} active dx <= 0.1px`).toBeLessThanOrEqual(0.1);
  expect(Math.abs(active.top - before!.y), `${label} active dy <= 0.1px`).toBeLessThanOrEqual(0.1);
  expect(Math.abs(active.width - before!.width), `${label} active dw <= 0.1px`).toBeLessThanOrEqual(0.1);
  expect(Math.abs(active.height - before!.height), `${label} active dh <= 0.1px`).toBeLessThanOrEqual(0.1);
  expect(active.transform, `${label} no :active transform`).toBe('none');
  expect(active.translate, `${label} no :active translate`).toBe('none');
  expect(active.scale, `${label} no :active scale`).toBe('none');
}

const msgText = (c: unknown): string =>
  typeof c === 'string'
    ? c
    : Array.isArray(c)
      ? c.map((p) => (p && typeof p === 'object' && 'text' in p ? String((p as { text?: unknown }).text ?? '') : '')).join('\n')
      : '';

const normalizeWs = (s: string): string => s.replace(/\s+/g, ' ').trim();

test.describe('Eri Web 1440x900 Black-Box Evals (#192)', () => {
  test('[required] W1: zero console/page errors and zero static 404 across light & dark themes', async ({ page, onCleanup }) => {
    const { server } = await startEvalServer(onCleanup, []);
    const m = await preparePage(page, server.baseURL);
    await page.goto(server.baseURL, { waitUntil: 'networkidle' });
    await expect(page.locator('main')).toBeVisible();
    for (const theme of ['light', 'dark', 'light'] as const) {
      await switchTheme(page, theme);
      await expect.poll(() =>
        page.locator('img[src*="/brand/svg/"]').evaluateAll((els) =>
          els.length > 0 && els.every((el) => (el as HTMLImageElement).complete && (el as HTMLImageElement).naturalWidth > 0)
        ), { message: `brand SVG loaded in ${theme}` }
      ).toBe(true);
      await page.waitForTimeout(350);
    }
    assertClean(m);
  });

  test('[required] W2: zero right-sidebar DOM (#7 U1) and zero Pierre/Shiki chunks on pure dialogue (#7 U5)', async ({ page, onCleanup }) => {
    const { server, llm } = await startEvalServer(onCleanup, [{ text: 'Pure dialogue response without sidebar.' }]);
    const sid = await server.createSession('Pure Dialogue Eval');
    const { run } = await server.waitRunTerminal((await server.sendMessage(sid, 'hello pure dialogue')).runId);
    expect(run.status).toBe('completed');
    llm.assertDrained();

    const m = await preparePage(page, server.baseURL, { captureScripts: true });
    await page.goto(server.baseURL, { waitUntil: 'networkidle' });
    await expect(page.locator('main')).toContainText('Pure dialogue response without sidebar.');
    for (const theme of ['light', 'dark'] as const) {
      await switchTheme(page, theme);
      const rightShells = await page.evaluate(() => {
        const main = document.querySelector('main');
        if (!main) return -1;
        const outsideMain = (el: Element) => !main.contains(el);
        const explicitShells = [...document.querySelectorAll('[data-panel-id="right-sidebar"], [aria-label="侧栏视图"]')].filter(outsideMain);
        const mainPanel = main.closest('[data-panel]');
        const stageGroup = mainPanel?.parentElement ?? main.parentElement;
        const trailingStagePanels = stageGroup
          ? [...stageGroup.children].filter((el) => {
              if (!outsideMain(el) || el === mainPanel || el === main) return false;
              const isAfterMain = Boolean((mainPanel ?? main).compareDocumentPosition(el) & Node.DOCUMENT_POSITION_FOLLOWING);
              return isAfterMain && (el.matches('aside, [role="complementary"], [data-panel]') || Boolean(el.querySelector('aside, [role="complementary"]')));
            })
          : [];
        return new Set([...explicitShells, ...trailingStagePanels]).size;
      });
      expect(rightShells, `zero right-sidebar DOM shells outside <main> (${theme})`).toBe(0);
    }
    const forbiddenUrls = m.requestedUrls.filter((u) => LAZY_LIB_URL_RE.test(u));
    expect(forbiddenUrls, 'pure dialogue first load must not fetch Pierre/Shiki chunks').toEqual([]);
    expect(m.loadedScripts.length, 'entry JS bundle observed').toBeGreaterThan(0);
    for (const script of m.loadedScripts) {
      const body = await script.bodyPromise;
      expect(LAZY_LIB_BODY_RE.test(body), `loaded script ${script.url} must not contain Pierre/Shiki/grammar payloads`).toBe(false);
    }
    assertClean(m);
  });

  test('[required] W3: 720px track alignment (#7 U3) and 0px button press offset in light & dark themes', async ({ page, onCleanup }) => {
    const proseMarker = 'Track alignment verification prose paragraph for measuring visible reading edges.';
    const fx = await createUnknownActionFixture(onCleanup, { userText: 'alignment prose check', assistantText: proseMarker });
    const m = await preparePage(page, fx.server.baseURL);
    await page.goto(fx.server.baseURL, { waitUntil: 'networkidle' });
    await expect(page.locator('main')).toContainText(proseMarker);
    await expect(page.locator(`[data-action-id="${fx.actionId}"][data-action-state="UNKNOWN"]`).first()).toBeVisible();

    for (const theme of ['light', 'dark'] as const) {
      await switchTheme(page, theme);
      const metrics = await page.evaluate(({ actionId, marker }) => {
        const findBorderedShell = (el: Element | null): Element | null => {
          for (let cur = el?.parentElement ?? null; cur && cur.tagName !== 'MAIN'; cur = cur.parentElement) {
            const st = getComputedStyle(cur);
            if (Number.parseFloat(st.borderTopWidth) > 0 && Number.parseFloat(st.borderLeftWidth) > 0) return cur;
          }
          return null;
        };
        const hasStableGutter = (el: Element | null): boolean => {
          for (let cur = el; cur && cur.tagName !== 'BODY'; cur = cur.parentElement) {
            if (getComputedStyle(cur).scrollbarGutter.includes('stable')) return true;
          }
          return false;
        };
        const prose = [...document.querySelectorAll('main p')].find((p) => (p.textContent ?? '').includes(marker)) ?? null;
        const unknown = document.querySelector(`[data-action-id="${actionId}"][data-action-state="UNKNOWN"]`);
        const composer = findBorderedShell(document.querySelector('main textarea'));
        if (!prose || !unknown || !composer) return null;
        const pick = (el: Element) => { const r = el.getBoundingClientRect(); return { left: r.left, right: r.right, width: r.width }; };
        return {
          prose: pick(prose),
          unknown: pick(unknown),
          composer: pick(composer),
          streamStableGutter: hasStableGutter(prose),
          composerStableGutter: hasStableGutter(composer),
        };
      }, { actionId: fx.actionId, marker: proseMarker });

      expect(metrics, `visible 720px track elements in ${theme}`).not.toBeNull();
      const boxes = [metrics!.prose, metrics!.unknown, metrics!.composer];
      const leftSpread = Math.max(...boxes.map((b) => b.left)) - Math.min(...boxes.map((b) => b.left));
      const rightSpread = Math.max(...boxes.map((b) => b.right)) - Math.min(...boxes.map((b) => b.right));
      expect(leftSpread, `max-min left spread <= 1px across prose/UNKNOWN/composer (${theme})`).toBeLessThanOrEqual(1);
      expect(rightSpread, `max-min right spread <= 1px across prose/UNKNOWN/composer (${theme})`).toBeLessThanOrEqual(1);
      for (const [name, box] of [['prose', metrics!.prose], ['unknown', metrics!.unknown], ['composer', metrics!.composer]] as const) {
        expect(Math.abs(box.width - 720), `${name} width == 720px (${theme})`).toBeLessThanOrEqual(1);
      }
      expect(metrics!.streamStableGutter && metrics!.composerStableGutter, `stable scrollbar-gutter lock (${theme})`).toBe(true);

      await assertZeroPressOffset(page, page.locator('header button').first(), `header-sidebar-toggle (${theme})`);
      await assertZeroPressOffset(page, page.locator('header button[aria-label*="外观"], header button[title*="外观"]').first(), `theme-toggle (${theme})`);
      await assertZeroPressOffset(page, page.locator('main [aria-haspopup="menu"]').first(), `model-selector (${theme})`);
    }
    assertClean(m);
  });

  test('[target:192-3] W4: multi-step tool run renders ordered tools and 1 Eri header above first tool', async ({ page, onCleanup }) => {
    test.skip(!isTargetEnabled(['192', '192-3', '192-4a', '192-4b']), 'target:192-3 not enabled (set ERI_EVAL_TARGET=192 or 192-3)');
    const { server, home, llm } = await startEvalServer(onCleanup, [
      { toolCalls: [{ id: 'call_bash_1', name: 'bash', args: { command: 'echo step-one-done' } }] },
      { toolCalls: [{ id: 'call_read_2', name: 'read', args: { path: 'sample.txt' } }] },
      { text: 'Multi-step tools aggregated cleanly.' },
    ]);
    fs.writeFileSync(path.join(home.workDir, 'sample.txt'), 'hello from sample file\n', 'utf8');
    const sid = await server.createSession('Single Turn Eval');
    await server.bindWorkspace(sid);
    const { run, actions } = await server.waitRunTerminal((await server.sendMessage(sid, 'run two tools and summarize')).runId);
    expect(run.status).toBe('completed');
    expect(actions.map((a) => a.tool_name)).toEqual(['bash', 'read']);
    llm.assertDrained();

    const m = await preparePage(page, server.baseURL);
    await page.goto(server.baseURL, { waitUntil: 'networkidle' });
    const summary = page.locator('main').getByText('Multi-step tools aggregated cleanly.');
    await expect(summary).toBeVisible();

    const assertAggregatedTurn = async (phase: string) => {
      const a0 = page.locator(`main [data-action-id="${actions[0].id}"]`).first();
      const a1 = page.locator(`main [data-action-id="${actions[1].id}"]`).first();
      await expect(a0, `step 1 bash tool rendered (${phase})`).toBeVisible();
      await expect(a1, `step 2 read tool rendered (${phase})`).toBeVisible();
      await expect(a0, `step 1 mentions bash/command (${phase})`).toContainText(/step-one-done|bash/i);
      await expect(a1, `step 2 mentions sample.txt (${phase})`).toContainText(/sample\.txt|read/i);
      const [b0, b1, bs] = await Promise.all([a0.boundingBox(), a1.boundingBox(), summary.boundingBox()]);
      expect(b0 && b1 && bs, `turn boxes available (${phase})`).toBeTruthy();
      expect(b0!.y + b0!.height, `bash strictly above read without overlap (${phase})`).toBeLessThanOrEqual(b1!.y + 1);
      expect(b1!.y + b1!.height, `read strictly above final summary (${phase})`).toBeLessThanOrEqual(bs!.y + 2);

      const headers = await page.evaluate(() => {
        const main = document.querySelector('main');
        if (!main) return [];
        const rows: Array<{ top: number; hasModel: boolean }> = [];
        const walker = document.createTreeWalker(main, NodeFilter.SHOW_TEXT);
        for (let node = walker.nextNode(); node; node = walker.nextNode()) {
          const text = (node.textContent ?? '').trim();
          if (!/^Eri(?:\s*[·•|-]?\s*Mock Eval Model)?$/i.test(text)) continue;
          const parent = node.parentElement;
          if (!parent || parent.closest('[data-action-id], code, pre, textarea')) continue;
          const range = document.createRange();
          range.selectNodeContents(node);
          const r = range.getBoundingClientRect();
          if (r.width === 0 || r.height === 0) continue;
          if (rows.some((row) => Math.abs(row.top - r.top) < 8)) continue;
          const headerRowText = parent.parentElement?.textContent ?? parent.textContent ?? '';
          rows.push({ top: r.top, hasModel: /Mock Eval Model/i.test(headerRowText) });
        }
        return rows;
      });
      expect(headers.length, `multi-step Run must render exactly 1 Eri turn header (${phase})`).toBe(1);
      expect(headers[0].hasModel, `single turn header displays model label (${phase})`).toBe(true);
      expect(headers[0].top, `turn header positioned above first tool (${phase})`).toBeLessThan(b0!.y);
    };

    await assertAggregatedTurn('light');
    await switchTheme(page, 'dark');
    await assertAggregatedTurn('dark');
    await page.reload({ waitUntil: 'networkidle' });
    await expect(summary).toBeVisible();
    await assertAggregatedTurn('after reload');
    assertClean(m);
  });

  test('[target:192-3] W5: synthetic length_continue renders as collapsed note, never right-aligned user bubble', async ({ page, onCleanup }) => {
    test.skip(!isTargetEnabled(['192', '192-3', '192-4a', '192-4b']), 'target:192-3 not enabled (set ERI_EVAL_TARGET=192 or 192-3)');
    const { server, llm } = await startEvalServer(onCleanup, [
      { text: 'Normal first answer.' },
      { text: 'First truncated part...', finishReason: 'length' },
      { text: 'Second completed part.' },
    ]);
    const sid = await server.createSession('Synthetic Message Eval');
    const r1 = await server.waitRunTerminal((await server.sendMessage(sid, 'human prompt alpha')).runId);
    const r2 = await server.waitRunTerminal((await server.sendMessage(sid, 'human prompt beta')).runId);
    expect(r1.run.status).toBe('completed');
    expect(r2.run.status).toBe('completed');
    llm.assertDrained();

    const userMsgs = (await server.listMessages(sid)).filter((msg) => msg.role === 'user');
    const synthLen = userMsgs.find((msg) => msg.metadata?.synthetic === true && msg.metadata?.source === 'length_continue');
    expect(synthLen, 'backend persisted length_continue synthetic message').toBeDefined();
    const fullSynth = normalizeWs(msgText(synthLen!.content));
    expect(fullSynth.length).toBeGreaterThan(20);

    const m = await preparePage(page, server.baseURL);
    await page.goto(server.baseURL, { waitUntil: 'networkidle' });
    await expect(page.locator('main')).toContainText('Second completed part.');

    for (const theme of ['light', 'dark'] as const) {
      await switchTheme(page, theme);
      const streamInfo = await page.evaluate(() => {
        const main = document.querySelector('main');
        const textarea = main?.querySelector('textarea');
        const composerRoot = textarea?.closest('form') ?? textarea?.parentElement?.parentElement?.parentElement ?? null;
        const prose = [...(main?.querySelectorAll('p') ?? [])].find((p) => (p.textContent ?? '').includes('Second completed part.'));
        let stream: Element | null = prose?.parentElement ?? null;
        while (stream && stream !== main) {
          if (stream.textContent?.includes('human prompt alpha') && stream.textContent?.includes('Second completed part.')) break;
          stream = stream.parentElement;
        }
        if (!main || !stream) return null;
        const sr = stream.getBoundingClientRect();
        const rightBlocks: Element[] = [];
        for (const el of stream.querySelectorAll('article, div, section')) {
          if (composerRoot?.contains(el)) continue;
          const r = el.getBoundingClientRect();
          if (r.width === 0 || r.height === 0) continue;
          const st = getComputedStyle(el);
          const isFlexEnd = st.alignItems === 'flex-end' || st.alignItems === 'end' || st.justifyContent === 'flex-end' || st.justifyContent === 'end';
          const first = el.firstElementChild?.getBoundingClientRect();
          const isGeomRight = Boolean(first && first.width > 0 && Math.abs(first.right - r.right) <= 2 && first.left > sr.left + 20 && r.width >= sr.width - 4);
          if (isFlexEnd || isGeomRight) rightBlocks.push(el);
        }
        // Keep outermost distinct bubble containers to avoid double-counting nested wrappers.
        const bubbles = rightBlocks
          .filter((el) => !rightBlocks.some((other) => other !== el && other.contains(el)))
          .map((el) => (el.textContent ?? '').replace(/\s+/g, ' ').trim());
        return {
          bubbles,
          streamText: (stream.textContent ?? '').replace(/\s+/g, ' ').trim(),
        };
      });
      expect(streamInfo, `reading stream located in ${theme}`).not.toBeNull();
      expect(streamInfo!.bubbles.length, `only 2 human user bubbles in ${theme} (got ${streamInfo!.bubbles.length})`).toBe(2);
      expect(streamInfo!.bubbles[0]).toContain('human prompt alpha');
      expect(streamInfo!.bubbles[1]).toContain('human prompt beta');
      for (const b of streamInfo!.bubbles) expect(b, `synthetic message must not be a user bubble (${theme})`).not.toContain(fullSynth.slice(0, 24));
      expect(streamInfo!.streamText, `synthetic message collapsed by default (${theme})`).not.toContain(fullSynth);

      const noteTriggers = page.locator('main button[aria-expanded]:not([aria-haspopup]), main details > summary');
      const noteIndices: number[] = [];
      const total = await noteTriggers.count();
      for (let i = 0; i < total; i += 1) {
        const ok = await noteTriggers.nth(i).evaluate((el) => {
          const textarea = document.querySelector('main textarea');
          const composerArea = textarea?.parentElement?.parentElement?.parentElement;
          if (composerArea?.contains(el) || el.closest('[data-action-id]')) return false;
          if (el.tagName === 'SUMMARY') return !el.closest('details')?.hasAttribute('open');
          return el.getAttribute('aria-expanded') === 'false';
        });
        if (ok) noteIndices.push(i);
      }
      expect(noteIndices.length, `at least 1 collapsed synthetic note trigger in reading stream (${theme})`).toBeGreaterThanOrEqual(1);

      let revealedIndex = -1;
      for (const idx of noteIndices) {
        const trigger = noteTriggers.nth(idx);
        await trigger.click();
        const afterText = normalizeWs(await page.locator('main').innerText());
        if (afterText.includes(fullSynth)) {
          revealedIndex = idx;
          const hasFork = await trigger.evaluate((el) => {
            const box = el.closest('details, article, section, div');
            return Boolean(box && /从此处\s*Fork/i.test(box.textContent ?? ''));
          });
          expect(hasFork, `synthetic note must not expose user Fork action (${theme})`).toBe(false);
          await trigger.click();
          expect(normalizeWs(await page.locator('main').innerText()), `re-collapsing hides synthetic text (${theme})`).not.toContain(fullSynth);
          break;
        }
        await trigger.click();
      }
      expect(revealedIndex, `expanding synthetic note must reveal full length_continue prompt (${theme})`).toBeGreaterThanOrEqual(0);
    }
    assertClean(m);
  });

  test('[target:192-3] W6a: search HTTP 202 anti-bot surfaces real HTTP 202 cause and never displays Web 能力未启用', async ({ page, onCleanup }) => {
    test.skip(!isTargetEnabled(['192', '192-3', '192-4a', '192-4b']), 'target:192-3 not enabled (set ERI_EVAL_TARGET=192 or 192-3)');
    const stub = await startStubSearchServer(onCleanup, 202);
    const { server, llm } = await startEvalServer(onCleanup, [
      { toolCalls: [{ id: 'call_search_antibot', name: 'search', args: { query: 'eri antibot challenge check' } }] },
      { text: 'Upstream search request failed; cannot proceed.' },
    ], { ERI_WEB_SEARCH_PROVIDER: 'tavily', TAVILY_API_KEY: 'tvly-eval-web-00000000', ERI_WEB_SEARCH_ENDPOINT: stub.url });

    const sid = await server.createSession('Search Antibot Eval');
    const { run, actions } = await server.waitRunTerminal((await server.sendMessage(sid, 'search web for antibot challenge')).runId);
    expect(run.status).toBe('completed');
    expect(stub.getRequests()).toBe(1);
    expect(actions.length).toBe(1);
    expect(actions[0].result_is_error).toBe(true);
    expect(actions[0].result_content).toContain('202');
    llm.assertDrained();

    const m = await preparePage(page, server.baseURL);
    await page.goto(server.baseURL, { waitUntil: 'networkidle' });
    await expect(page.locator('main')).toContainText('Upstream search request failed');
    const actionNode = page.locator(`main [data-action-id="${actions[0].id}"]`).first();
    await expect(actionNode, 'search action disclosure rendered').toBeVisible();

    for (const theme of ['light', 'dark'] as const) {
      await switchTheme(page, theme);
      expect(await page.locator('main').innerText(), `collapsed main must never show "Web 能力未启用" (${theme})`).not.toContain('Web 能力未启用');
      const collapsedText = await actionNode.innerText();
      expect(collapsedText, `search query rendered in disclosure (${theme})`).toContain('eri antibot challenge check');
      expect(collapsedText, `collapsed search disclosure must not show "Web 能力未启用" (${theme})`).not.toContain('Web 能力未启用');

      const toggle = actionNode.locator('button[aria-expanded], details > summary').first();
      await expect(toggle, `search disclosure must provide an interactive expand trigger (${theme})`).toBeVisible();
      await toggle.click();
      await expect.poll(() =>
        toggle.evaluate((el) => (el.tagName === 'SUMMARY' ? Boolean(el.closest('details')?.hasAttribute('open')) : el.getAttribute('aria-expanded') === 'true'))
      ).toBe(true);
      const expandedText = await actionNode.innerText();
      expect(expandedText, `expanded search disclosure must not show "Web 能力未启用" (${theme})`).not.toContain('Web 能力未启用');
      expect(expandedText, `expanded search disclosure must surface truthful HTTP 202 cause (${theme})`).toMatch(/HTTP\s*202|202\s*Accepted|反爬/i);
      await toggle.click();
    }
    assertClean(m);
  });

  test('[target:192-4a] W6b: crash-orphaned UNKNOWN card verifies accept and discard flows with persisted terminal UI', async ({ page, onCleanup }) => {
    test.skip(!isTargetEnabled(['192', '192-4a', '192-4b']), 'target:192-4a not enabled (set ERI_EVAL_TARGET=192 or 192-4a)');

    const runResolveFlow = async (mode: 'accepted' | 'discarded') => {
      const fx = await createUnknownActionFixture(onCleanup);
      const m = await preparePage(page, fx.server.baseURL);
      await page.goto(fx.server.baseURL, { waitUntil: 'networkidle' });
      const card = page.locator(`main [data-action-id="${fx.actionId}"][data-action-state="UNKNOWN"]`).first();
      await expect(card, `UNKNOWN card rendered (${mode})`).toBeVisible();

      const acceptBtn = card.locator('button', { hasText: /已核对正常|标记完成|确认正常/ }).first();
      const discardBtn = card.locator('button', { hasText: /放弃|跳过/ }).first();
      for (const theme of ['light', 'dark'] as const) {
        await switchTheme(page, theme);
        await expect(acceptBtn, `accept button visible (${mode}/${theme})`).toBeVisible();
        await expect(acceptBtn, `accept button enabled (${mode}/${theme})`).toBeEnabled();
        await expect(discardBtn, `discard button visible (${mode}/${theme})`).toBeVisible();
        await expect(discardBtn, `discard button enabled (${mode}/${theme})`).toBeEnabled();
        const isDistinct = await acceptBtn.evaluate((a, b) => a !== b, await discardBtn.elementHandle());
        expect(isDistinct, `accept and discard must be two distinct buttons (${mode}/${theme})`).toBe(true);
      }

      const resolveResp = page.waitForResponse(
        (res) => res.request().method() === 'POST' && res.url().includes(`/api/actions/${fx.actionId}/resolve`)
      );
      await (mode === 'accepted' ? acceptBtn : discardBtn).click();
      expect((await resolveResp).status()).toBe(200);
      await expect(page.locator(`[data-action-id="${fx.actionId}"][data-action-state="UNKNOWN"]`)).toHaveCount(0);

      const assertTerminalUI = async (stage: string) => {
        const node = page.locator(`main [data-action-id="${fx.actionId}"]`).first();
        await expect(node, `resolved action node remains visible (${mode}/${stage})`).toBeVisible();
        const stateAttr = await node.getAttribute('data-action-state');
        const text = await node.innerText();
        expect(stateAttr, `not UNKNOWN (${mode}/${stage})`).not.toBe('UNKNOWN');
        if (mode === 'accepted') {
          expect(stateAttr, `accepted must not render BLOCKED (${stage})`).not.toBe('BLOCKED');
          expect(text, `accepted UI must not claim discarded/blocked (${stage})`).not.toMatch(/放弃|跳过|BLOCKED/);
        } else {
          expect(stateAttr, `discarded must not render ACCEPTED (${stage})`).not.toBe('ACCEPTED');
          expect(
            stateAttr === 'BLOCKED' || /放弃|跳过|拦截|失败|BLOCKED/.test(text),
            `discarded UI must reflect blocked/discarded state (${stage}): attr=${stateAttr} text=${text}`
          ).toBe(true);
        }
      };

      await assertTerminalUI('live');
      const persisted = await fx.server.listActions(fx.runId);
      expect(persisted[0].state).toBe(mode === 'accepted' ? 'ACCEPTED' : 'BLOCKED');
      expect(persisted[0].result_metadata?.resolution_decision).toBe(mode);

      await page.reload({ waitUntil: 'networkidle' });
      await expect(page.locator(`[data-action-id="${fx.actionId}"][data-action-state="UNKNOWN"]`)).toHaveCount(0);
      await assertTerminalUI('after reload');
      assertClean(m);
    };

    await runResolveFlow('accepted');
    await runResolveFlow('discarded');
  });
});
