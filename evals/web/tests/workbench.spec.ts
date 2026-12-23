import fs from 'node:fs';
import path from 'node:path';
import { expect, test, type Locator, type Page } from '@playwright/test';
import { isTargetEnabled, startStubSearchServer, withServer, withUnknownActionFixture } from '../harness/env.js';

interface PageMonitors {
  consoleErrors: string[];
  pageErrors: string[];
  failedStatic: string[];
  unexpectedExternal: string[];
  requestedUrls: string[];
  loadedScripts: Array<{ url: string; bodyPromise: Promise<string> }>;
}

const ALLOWED_EXTERNAL_HOSTS = new Set(['fonts.googleapis.com', 'fonts.gstatic.com']);
const LAZY_LIB_URL_RE = /\/assets\/.*(pierre|shiki|FilesPanel|InlineActionDiffCard|diffs|trees|wasm)[^/]*\.(js|mjs|css|wasm)(\?|$)/i;
const LAZY_LIB_BODY_RE = /oniguruma|createHighlighter|pierre-dark|file-tree|@pierre\/(?:diffs|trees)/i;

async function preparePage(page: Page, baseURL: string): Promise<PageMonitors> {
  const m: PageMonitors = {
    consoleErrors: [],
    pageErrors: [],
    failedStatic: [],
    unexpectedExternal: [],
    requestedUrls: [],
    loadedScripts: [],
  };
  // Only stub web/index.html Google Fonts in offline runs; abort and record any other external host.
  await page.route(/^https?:\/\/(?!127\.0\.0\.1|localhost)/, (route) => {
    const url = route.request().url();
    if (ALLOWED_EXTERNAL_HOSTS.has(new URL(url).hostname)) {
      return route.fulfill({ status: 200, contentType: 'text/css', body: '' });
    }
    m.unexpectedExternal.push(url);
    return route.abort();
  });
  page.on('console', (msg) => { if (msg.type() === 'error') m.consoleErrors.push(msg.text()); });
  page.on('pageerror', (err) => m.pageErrors.push(err.message));
  page.on('request', (req) => m.requestedUrls.push(req.url()));
  page.on('response', (res) => {
    const u = res.url();
    if (!u.startsWith(baseURL) || u.startsWith(`${baseURL}/api/`)) return;
    if (res.status() >= 400) m.failedStatic.push(`${res.status()} ${u}`);
    else if (/\.(?:m?js)(\?|$)/i.test(u)) {
      m.loadedScripts.push({ url: u, bodyPromise: res.text().catch(() => '') });
    }
  });
  return m;
}

function assertClean(m: PageMonitors): void {
  expect(m.consoleErrors, 'zero console.error').toEqual([]);
  expect(m.pageErrors, 'zero pageerror').toEqual([]);
  expect(m.failedStatic, 'zero static resource 404/4xx/5xx').toEqual([]);
  expect(m.unexpectedExternal, 'zero unexpected external network requests').toEqual([]);
}

async function switchTheme(page: Page, mode: 'light' | 'dark'): Promise<void> {
  if ((await page.evaluate(() => document.documentElement.getAttribute('data-theme'))) === mode) return;
  const toggle = page.locator('button[aria-label*="深色外观"], button[aria-label*="浅色外观"]').first();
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
    new Promise<{ left: number; top: number; width: number; height: number; transform: string }>((resolve) =>
      requestAnimationFrame(() => requestAnimationFrame(() => {
        const r = el.getBoundingClientRect();
        resolve({ left: r.left, top: r.top, width: r.width, height: r.height, transform: getComputedStyle(el).transform });
      }))
    )
  );
  // Release pointer outside target so non-Radix toggle buttons do not mutate layout mid-loop.
  await page.mouse.move(1, 1);
  await page.mouse.up();
  if (await page.locator('[role="menu"]').isVisible().catch(() => false)) await page.keyboard.press('Escape');
  expect(Math.abs(active.left - before!.x), `${label} active dx <= 0.5px`).toBeLessThanOrEqual(0.5);
  expect(Math.abs(active.top - before!.y), `${label} active dy <= 0.5px`).toBeLessThanOrEqual(0.5);
  expect(Math.abs(active.width - before!.width), `${label} active dw <= 0.5px`).toBeLessThanOrEqual(0.5);
  expect(Math.abs(active.height - before!.height), `${label} active dh <= 0.5px`).toBeLessThanOrEqual(0.5);
  expect(active.transform, `${label} no :active scale/transform`).toBe('none');
}

const msgText = (c: unknown): string =>
  typeof c === 'string'
    ? c
    : Array.isArray(c)
      ? c.map((p) => (p && typeof p === 'object' && 'text' in p ? String((p as { text?: unknown }).text ?? '') : '')).join('\n')
      : '';

test.describe('Eri Web 1440x900 Black-Box Evals (#192)', () => {
  test('[required] W1: zero console/page errors and zero static 404 across light & dark themes', async ({ page }) => {
    await withServer([], undefined, async ({ server }) => {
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
      }
      assertClean(m);
    });
  });

  test('[required] W2: zero right-sidebar DOM (#7 U1) and zero Pierre/Shiki chunks on pure dialogue (#7 U5)', async ({ page }) => {
    await withServer([{ text: 'Pure dialogue response without sidebar.' }], undefined, async ({ server }) => {
      const sid = await server.createSession('Pure Dialogue Eval');
      await server.waitRunTerminal((await server.sendMessage(sid, 'hello pure dialogue')).runId);
      const m = await preparePage(page, server.baseURL);
      await page.goto(server.baseURL, { waitUntil: 'networkidle' });
      await expect(page.locator('main')).toContainText('Pure dialogue response without sidebar.');
      for (const theme of ['light', 'dark'] as const) {
        await switchTheme(page, theme);
        await expect(page.locator('aside[aria-label="侧栏视图"]')).toHaveCount(0);
        await expect(page.locator('[data-panel-id="right-sidebar"]')).toHaveCount(0);
        const trailingAsides = await page.evaluate(() => {
          const main = document.querySelector('main');
          if (!main) return -1;
          return [...document.querySelectorAll('aside')].filter(
            (el) => Boolean(main.compareDocumentPosition(el) & Node.DOCUMENT_POSITION_FOLLOWING)
          ).length;
        });
        expect(trailingAsides, `zero right-sidebar <aside> DOM shells after <main> (${theme})`).toBe(0);
      }
      const forbiddenUrls = m.requestedUrls.filter((u) => LAZY_LIB_URL_RE.test(u));
      expect(forbiddenUrls, 'pure dialogue first load must not fetch Pierre/Shiki chunks').toEqual([]);
      expect(m.loadedScripts.length, 'entry JS bundle observed').toBeGreaterThan(0);
      for (const script of m.loadedScripts) {
        const body = await script.bodyPromise;
        expect(LAZY_LIB_BODY_RE.test(body), `entry bundle ${script.url} must not statically inline Pierre/Shiki`).toBe(false);
      }
      assertClean(m);
    });
  });

  test('[required] W3: 720px track alignment (#7 U3) and 0px button press offset in light & dark themes', async ({ page }) => {
    await withUnknownActionFixture(async ({ server }) => {
      const m = await preparePage(page, server.baseURL);
      await page.goto(server.baseURL, { waitUntil: 'networkidle' });
      await expect(page.locator('[data-action-state="UNKNOWN"]').first()).toBeVisible();
      for (const theme of ['light', 'dark'] as const) {
        await switchTheme(page, theme);
        const metrics = await page.evaluate(() => {
          const findTrack = (el: Element | null): Element | null => {
            const tagged = el?.closest('[data-flip-stage="true"]');
            if (tagged) return tagged;
            for (let cur = el?.parentElement ?? null; cur && cur.tagName !== 'MAIN'; cur = cur.parentElement) {
              const w = cur.getBoundingClientRect().width;
              if (w >= 680 && w <= 740) return cur;
            }
            return null;
          };
          const findBorderedShell = (el: Element | null): Element | null => {
            const explicit = el?.closest('.eri-composer-shell');
            if (explicit) return explicit;
            for (let cur = el?.parentElement ?? null; cur && cur.tagName !== 'MAIN'; cur = cur.parentElement) {
              const st = getComputedStyle(cur);
              if (Number.parseFloat(st.borderTopWidth) > 0 && Number.parseFloat(st.borderLeftWidth) > 0) return cur;
            }
            return findTrack(el);
          };
          const hasStableGutter = (el: Element | null): boolean => {
            for (let cur = el; cur && cur.tagName !== 'BODY'; cur = cur.parentElement) {
              if (getComputedStyle(cur).scrollbarGutter.includes('stable')) return true;
            }
            return false;
          };
          const unknown = document.querySelector('[data-action-state="UNKNOWN"]');
          const stream = findTrack(unknown) ?? unknown?.closest('article') ?? null;
          const textarea = document.querySelector('textarea');
          const composer = findBorderedShell(textarea);
          if (!unknown || !stream || !composer) return null;
          const pick = (el: Element) => { const r = el.getBoundingClientRect(); return { left: r.left, right: r.right, width: r.width }; };
          return {
            unknown: pick(unknown),
            stream: pick(stream),
            composer: pick(composer),
            streamStableGutter: hasStableGutter(stream),
            composerStableGutter: hasStableGutter(composer),
          };
        });
        expect(metrics, `720px track elements in ${theme}`).not.toBeNull();
        expect(Math.abs(metrics!.stream.width - 720), `stream width == 720px (${theme})`).toBeLessThanOrEqual(1);
        expect(Math.abs(metrics!.composer.width - 720), `composer shell width == 720px (${theme})`).toBeLessThanOrEqual(1);
        expect(Math.abs(metrics!.stream.left - metrics!.composer.left), `stream/composer left <= 1px (${theme})`).toBeLessThanOrEqual(1);
        expect(Math.abs(metrics!.stream.right - metrics!.composer.right), `stream/composer right <= 1px (${theme})`).toBeLessThanOrEqual(1);
        expect(Math.abs(metrics!.unknown.left - metrics!.composer.left), `UNKNOWN/composer left <= 1px (${theme})`).toBeLessThanOrEqual(1);
        expect(Math.abs(metrics!.unknown.right - metrics!.composer.right), `UNKNOWN/composer right <= 1px (${theme})`).toBeLessThanOrEqual(1);
        expect(metrics!.streamStableGutter && metrics!.composerStableGutter, `stable scrollbar-gutter lock (${theme})`).toBe(true);
        await assertZeroPressOffset(page, page.locator('button[aria-label="切换项目侧栏"]'), `sidebar-toggle (${theme})`);
        await assertZeroPressOffset(page, page.locator('button[aria-label*="深色外观"], button[aria-label*="浅色外观"]').first(), `theme-toggle (${theme})`);
        await assertZeroPressOffset(page, page.locator('[data-testid="model-selector-trigger"]'), `model-selector (${theme})`);
      }
      assertClean(m);
    });
  });

  test('[target:192-3] W4: multi-step tool run renders both tools and exactly 1 Eri header', async ({ page }) => {
    test.skip(!isTargetEnabled(['192', '192-3', '192-4a', '192-4b']), 'target:192-3 not enabled (set ERI_EVAL_TARGET=192 or 192-3)');
    await withServer([
      { toolCalls: [{ id: 'call_bash_1', name: 'bash', args: { command: 'echo step-one-done' } }] },
      { toolCalls: [{ id: 'call_read_2', name: 'read', args: { path: 'sample.txt' } }] },
      { text: 'Multi-step tools aggregated cleanly.' },
    ], undefined, async ({ server, home }) => {
      fs.writeFileSync(path.join(home.workDir, 'sample.txt'), 'hello from sample file\n', 'utf8');
      const sid = await server.createSession('Single Turn Eval');
      await server.bindWorkspace(sid);
      const { run, actions } = await server.waitRunTerminal((await server.sendMessage(sid, 'run two tools and summarize')).runId);
      expect(run.status).toBe('completed');
      expect(actions.length).toBe(2);

      const m = await preparePage(page, server.baseURL);
      await page.goto(server.baseURL, { waitUntil: 'networkidle' });
      const summary = page.locator('main').getByText('Multi-step tools aggregated cleanly.');
      await expect(summary).toBeVisible();

      const assertAggregatedTurn = async (phase: string) => {
        const a0 = page.locator(`main [data-action-id="${actions[0].id}"]`).first();
        const a1 = page.locator(`main [data-action-id="${actions[1].id}"]`).first();
        await expect(a0, `step 1 bash tool rendered (${phase})`).toBeVisible();
        await expect(a1, `step 2 read tool rendered (${phase})`).toBeVisible();
        const [b0, b1, bs] = await Promise.all([a0.boundingBox(), a1.boundingBox(), summary.boundingBox()]);
        expect(b0 && b1 && bs, `turn boxes available (${phase})`).toBeTruthy();
        expect(b0!.y, `bash before read (${phase})`).toBeLessThanOrEqual(b1!.y);
        expect(b1!.y + b1!.height, `tools precede final summary (${phase})`).toBeLessThanOrEqual(bs!.y + 2);

        const headerCount = await page.evaluate(() => {
          const main = document.querySelector('main');
          if (!main) return 0;
          const ys: number[] = [];
          const walker = document.createTreeWalker(main, NodeFilter.SHOW_TEXT);
          for (let node = walker.nextNode(); node; node = walker.nextNode()) {
            const text = (node.textContent ?? '').trim();
            if (!/^Eri(?:\s*[·•|-]?\s*Mock Eval Model)?$/i.test(text)) continue;
            const parent = node.parentElement;
            if (!parent || parent.closest('[data-action-id], code, pre')) continue;
            const range = document.createRange();
            range.selectNodeContents(node);
            const r = range.getBoundingClientRect();
            if (r.width > 0 && r.height > 0 && !ys.some((y) => Math.abs(y - r.top) < 8)) ys.push(r.top);
          }
          return ys.length;
        });
        expect(headerCount, `multi-step Run must render exactly 1 Eri turn header (${phase})`).toBe(1);
      };

      await assertAggregatedTurn('light');
      await switchTheme(page, 'dark');
      await assertAggregatedTurn('dark');
      await page.reload({ waitUntil: 'networkidle' });
      await expect(summary).toBeVisible();
      await assertAggregatedTurn('after reload');
      assertClean(m);
    });
  });

  test('[target:192-3] W5: synthetic user messages render as collapsed notes, never right-aligned user bubbles', async ({ page }) => {
    test.skip(!isTargetEnabled(['192', '192-3', '192-4a', '192-4b']), 'target:192-3 not enabled (set ERI_EVAL_TARGET=192 or 192-3)');
    await withServer([
      { toolCalls: [{ id: 'call_missing_1', name: 'read', args: { path: 'missing-for-synthetic-eval.txt' } }] },
      { text: 'All done.' },
      { text: 'Blocked by missing file; cannot proceed.' },
      { text: 'First truncated part...', finishReason: 'length' },
      { text: 'Second completed part.' },
    ], undefined, async ({ server }) => {
      const sid = await server.createSession('Synthetic Message Eval');
      await server.bindWorkspace(sid);
      await server.waitRunTerminal((await server.sendMessage(sid, 'human prompt alpha')).runId);
      await server.waitRunTerminal((await server.sendMessage(sid, 'human prompt beta')).runId);

      const userMsgs = (await server.listMessages(sid)).filter((msg) => msg.role === 'user');
      const synthComp = userMsgs.find((msg) => msg.metadata?.synthetic === true && msg.metadata?.source === 'completion_check');
      const synthLen = userMsgs.find((msg) => msg.metadata?.synthetic === true && msg.metadata?.source === 'length_continue');
      expect(synthComp, 'backend persisted completion_check synthetic message').toBeDefined();
      expect(synthLen, 'backend persisted length_continue synthetic message').toBeDefined();
      const synthSnippets = [msgText(synthComp!.content), msgText(synthLen!.content)].map((t) => t.trim().slice(0, 24)).filter(Boolean);

      const m = await preparePage(page, server.baseURL);
      await page.goto(server.baseURL, { waitUntil: 'networkidle' });
      await expect(page.locator('main')).toContainText('Second completed part.');
      for (const theme of ['light', 'dark'] as const) {
        await switchTheme(page, theme);
        const bubbles = await page.evaluate(() => {
          const stream = document.querySelector('main [data-flip-stage="true"]') ?? document.querySelector('main');
          if (!stream) return [];
          const rows = [...stream.children].filter((el) => el.tagName !== 'SCRIPT' && (el.textContent ?? '').trim().length > 0);
          return rows.filter((row) => {
            const st = getComputedStyle(row);
            if (st.alignItems === 'flex-end' || st.alignItems === 'end' || st.justifyContent === 'flex-end' || st.justifyContent === 'end') return true;
            const rr = row.getBoundingClientRect();
            const first = row.firstElementChild?.getBoundingClientRect();
            return Boolean(first && first.width > 0 && Math.abs(first.right - rr.right) <= 2 && first.left > rr.left + 20);
          }).map((el) => (el.textContent ?? '').trim());
        });
        expect(bubbles.length, `only 2 human user bubbles in ${theme} (got ${bubbles.length})`).toBe(2);
        expect(bubbles[0]).toContain('human prompt alpha');
        expect(bubbles[1]).toContain('human prompt beta');
        const collapsedMain = await page.locator('main').innerText();
        for (const s of synthSnippets) {
          for (const b of bubbles) expect(b, `synthetic "${s}" must not be a user bubble`).not.toContain(s);
          expect(collapsedMain, `synthetic "${s}" must be collapsed by default (${theme})`).not.toContain(s);
        }

        const allTriggers = page.locator('main button[aria-expanded], main details > summary');
        const noteIndices: number[] = [];
        const total = await allTriggers.count();
        for (let i = 0; i < total; i += 1) {
          const isCollapsedNote = await allTriggers.nth(i).evaluate((el) => {
            if (el.closest('[data-action-id]')) return false;
            if (el.tagName === 'SUMMARY') return !el.closest('details')?.hasAttribute('open');
            return el.getAttribute('aria-expanded') === 'false';
          });
          if (isCollapsedNote) noteIndices.push(i);
        }
        for (const idx of noteIndices) await allTriggers.nth(idx).click();
        const expandedMain = await page.locator('main').innerText();
        for (const s of synthSnippets) {
          expect(expandedMain, `expanding synthetic note must reveal "${s}" (${theme})`).toContain(s);
        }
        for (const idx of noteIndices) await allTriggers.nth(idx).click();
      }
      assertClean(m);
    });
  });

  test('[target:192-3] W6a: search HTTP 202 anti-bot surfaces 202 cause and never displays Web 能力未启用', async ({ page }) => {
    test.skip(!isTargetEnabled(['192', '192-3', '192-4a', '192-4b']), 'target:192-3 not enabled (set ERI_EVAL_TARGET=192 or 192-3)');
    const stub = await startStubSearchServer(202);
    try {
      await withServer([
        { toolCalls: [{ id: 'call_search_202', name: 'search', args: { query: 'eri antibot 202 test' } }] },
        { text: 'Upstream search request failed; cannot proceed.' },
        { text: 'Confirmed blocked by upstream search failure.' },
      ], { ERI_WEB_SEARCH_PROVIDER: 'tavily', TAVILY_API_KEY: 'tvly-eval-web-00000000', ERI_WEB_SEARCH_ENDPOINT: stub.url }, async ({ server }) => {
        const sid = await server.createSession('Search 202 Eval');
        const { actions } = await server.waitRunTerminal((await server.sendMessage(sid, 'search web for antibot test')).runId);
        expect(stub.getRequests()).toBe(1);
        expect(actions[0].result_is_error).toBe(true);
        expect(actions[0].result_content).toContain('202');

        const m = await preparePage(page, server.baseURL);
        await page.goto(server.baseURL, { waitUntil: 'networkidle' });
        await expect(page.locator('main')).toContainText('Upstream search request failed');
        const actionNode = page.locator(`main [data-action-id="${actions[0].id}"]`).first();
        await expect(actionNode, 'search action disclosure rendered').toBeVisible();

        for (const theme of ['light', 'dark'] as const) {
          await switchTheme(page, theme);
          expect(await page.locator('main').innerText(), `HTTP 202 collapsed main must never show "Web 能力未启用" (${theme})`).not.toContain('Web 能力未启用');
          const collapsedText = await actionNode.innerText();
          expect(collapsedText, `search query rendered in disclosure (${theme})`).toContain('eri antibot 202 test');
          expect(collapsedText, `search disclosure collapsed must not show "Web 能力未启用" (${theme})`).not.toContain('Web 能力未启用');

          const toggle = actionNode.locator('button[aria-expanded]').first();
          let expanded = false;
          if ((await toggle.count()) > 0 && (await toggle.getAttribute('aria-expanded')) === 'false') {
            await toggle.click();
            await expect(toggle).toHaveAttribute('aria-expanded', 'true');
            expanded = true;
          }
          const expandedText = await actionNode.innerText();
          expect(expandedText, `search disclosure expanded must not show "Web 能力未启用" (${theme})`).not.toContain('Web 能力未启用');
          expect(expandedText, `search disclosure must surface truthful 202 cause (${theme})`).toContain('202');
          if (expanded) await toggle.click();
        }
        assertClean(m);
      });
    } finally {
      await stub.close();
    }
  });

  test('[target:192-4a] W6b: crash-orphaned UNKNOWN card exposes dual buttons, resolves via UI, and persists', async ({ page }) => {
    test.skip(!isTargetEnabled(['192', '192-4a', '192-4b']), 'target:192-4a not enabled (set ERI_EVAL_TARGET=192 or 192-4a)');
    await withUnknownActionFixture(async ({ server, runId, actionId }) => {
      const m = await preparePage(page, server.baseURL);
      await page.goto(server.baseURL, { waitUntil: 'networkidle' });
      const card = page.locator('[data-action-state="UNKNOWN"]').first();
      await expect(card).toBeVisible();
      const acceptBtn = card.locator('button', { hasText: /已核对正常|标记完成|确认正常/ }).first();
      const discardBtn = card.locator('button', { hasText: /放弃|跳过/ }).first();

      for (const theme of ['light', 'dark'] as const) {
        await switchTheme(page, theme);
        await expect(card, `UNKNOWN card visible in ${theme}`).toBeVisible();
        await expect(acceptBtn, `UNKNOWN accept button visible in ${theme}`).toBeVisible();
        await expect(acceptBtn, `UNKNOWN accept button enabled in ${theme}`).toBeEnabled();
        await expect(discardBtn, `UNKNOWN discard button visible in ${theme}`).toBeVisible();
        await expect(discardBtn, `UNKNOWN discard button enabled in ${theme}`).toBeEnabled();
      }

      const resolveResp = page.waitForResponse(
        (res) => res.request().method() === 'POST' && res.url().includes(`/api/actions/${actionId}/resolve`)
      );
      await acceptBtn.click();
      expect((await resolveResp).status()).toBe(200);
      await expect(page.locator('[data-action-state="UNKNOWN"]')).toHaveCount(0);
      const persisted = await server.listActions(runId);
      expect(persisted[0].state).toBe('ACCEPTED');
      expect(persisted[0].result_metadata?.resolution_decision).toBe('accepted');

      await page.reload({ waitUntil: 'networkidle' });
      await expect(page.locator('[data-action-state="UNKNOWN"]')).toHaveCount(0);
      assertClean(m);
    });
  });
});
