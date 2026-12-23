import fs from 'node:fs';
import path from 'node:path';
import { expect, test, type Locator, type Page } from '@playwright/test';
import { isTargetEnabled, startStubSearchServer, withServer, withUnknownActionFixture } from '../harness/env.js';

interface PageMonitors {
  consoleErrors: string[];
  pageErrors: string[];
  failedStatic: string[];
  requestedUrls: string[];
}

async function preparePage(page: Page, baseURL: string): Promise<PageMonitors> {
  // Stub third-party stylesheets (e.g. Google Fonts) so air-gapped runs stay offline and deterministic.
  await page.route(/^https?:\/\/(?!127\.0\.0\.1|localhost)/, (r) => r.fulfill({ status: 200, contentType: 'text/css', body: '' }));
  const m: PageMonitors = { consoleErrors: [], pageErrors: [], failedStatic: [], requestedUrls: [] };
  page.on('console', (msg) => { if (msg.type() === 'error') m.consoleErrors.push(msg.text()); });
  page.on('pageerror', (err) => m.pageErrors.push(err.message));
  page.on('request', (req) => m.requestedUrls.push(req.url()));
  page.on('response', (res) => {
    const u = res.url();
    if (u.startsWith(baseURL) && !u.startsWith(`${baseURL}/api/`) && res.status() >= 400) {
      m.failedStatic.push(`${res.status()} ${u}`);
    }
  });
  return m;
}

function assertClean(m: PageMonitors): void {
  expect(m.consoleErrors, 'zero console.error').toEqual([]);
  expect(m.pageErrors, 'zero pageerror').toEqual([]);
  expect(m.failedStatic, 'zero static resource 404/4xx/5xx').toEqual([]);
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
        const rightAsides = await page.evaluate(() => {
          const main = document.querySelector('main')?.getBoundingClientRect();
          if (!main) return -1;
          return [...document.querySelectorAll('aside')].filter((el) => {
            const r = el.getBoundingClientRect();
            return r.width > 0 && r.left >= main.right - 2;
          }).length;
        });
        expect(rightAsides, `no visible right <aside> in ${theme}`).toBe(0);
      }
      const forbidden = m.requestedUrls.filter((u) =>
        /\/assets\/.*(pierre|shiki|FilesPanel|InlineActionDiffCard|diffs|trees|wasm)[^/]*\.(js|mjs|css|wasm)(\?|$)/i.test(u)
      );
      expect(forbidden, 'pure dialogue first load must not fetch Pierre/Shiki chunks').toEqual([]);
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
        const rects = await page.evaluate(() => {
          const findTrack = (el: Element | null): Element | null => {
            const tagged = el?.closest('[data-flip-stage="true"]');
            if (tagged) return tagged;
            for (let cur = el?.parentElement ?? null; cur && cur.tagName !== 'MAIN'; cur = cur.parentElement) {
              const w = cur.getBoundingClientRect().width;
              if (w >= 680 && w <= 740) return cur;
            }
            return null;
          };
          const unknown = document.querySelector('[data-action-state="UNKNOWN"]');
          const stream = findTrack(unknown) ?? unknown?.closest('article') ?? null;
          const composer = findTrack(document.querySelector('textarea'));
          if (!unknown || !stream || !composer) return null;
          const pick = (el: Element) => { const r = el.getBoundingClientRect(); return { left: r.left, right: r.right, width: r.width }; };
          return { unknown: pick(unknown), stream: pick(stream), composer: pick(composer) };
        });
        expect(rects, `720px track elements in ${theme}`).not.toBeNull();
        expect(Math.abs(rects!.stream.width - 720), `stream width == 720px (${theme})`).toBeLessThanOrEqual(1);
        expect(Math.abs(rects!.composer.width - 720), `composer width == 720px (${theme})`).toBeLessThanOrEqual(1);
        expect(Math.abs(rects!.stream.left - rects!.composer.left), `stream/composer left <= 1px (${theme})`).toBeLessThanOrEqual(1);
        expect(Math.abs(rects!.stream.right - rects!.composer.right), `stream/composer right <= 1px (${theme})`).toBeLessThanOrEqual(1);
        expect(Math.abs(rects!.unknown.left - rects!.composer.left), `UNKNOWN/composer left <= 1px (${theme})`).toBeLessThanOrEqual(1);
        expect(Math.abs(rects!.unknown.right - rects!.composer.right), `UNKNOWN/composer right <= 1px (${theme})`).toBeLessThanOrEqual(1);
        await assertZeroPressOffset(page, page.locator('button[aria-label="切换项目侧栏"]'), `sidebar-toggle (${theme})`);
        await assertZeroPressOffset(page, page.locator('button[aria-label*="深色外观"], button[aria-label*="浅色外观"]').first(), `theme-toggle (${theme})`);
        await assertZeroPressOffset(page, page.locator('[data-testid="model-selector-trigger"]'), `model-selector (${theme})`);
      }
      assertClean(m);
    });
  });

  test('[target:192-3] W4: multi-step tool run renders exactly 1 Eri header', async ({ page }) => {
    test.skip(!isTargetEnabled(['192', '192-3']), 'target:192-3 not enabled (set ERI_EVAL_TARGET=192 or 192-3)');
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
      await expect(page.locator('main')).toContainText('Multi-step tools aggregated cleanly.');
      const countEriHeaders = () => page.evaluate(() => {
        const main = document.querySelector('main');
        if (!main) return 0;
        const ys: number[] = [];
        for (const el of main.querySelectorAll('span, h2, h3, strong, div')) {
          if (el.children.length > 0) continue;
          const text = el.textContent?.trim() ?? '';
          if (text !== 'Eri' && !/^Eri\s+Mock Eval Model$/i.test(text)) continue;
          const r = el.getBoundingClientRect();
          if (r.width > 0 && r.height > 0 && !ys.some((y) => Math.abs(y - r.top) < 8)) ys.push(r.top);
        }
        return ys.length;
      });
      expect(await countEriHeaders(), 'multi-step Run must render exactly 1 Eri turn header').toBe(1);
      await switchTheme(page, 'dark');
      expect(await countEriHeaders(), 'single Eri turn header in dark mode').toBe(1);
      await page.reload({ waitUntil: 'networkidle' });
      await expect(page.locator('main')).toContainText('Multi-step tools aggregated cleanly.');
      expect(await countEriHeaders(), 'single Eri turn header after reload').toBe(1);
      assertClean(m);
    });
  });

  test('[target:192-3] W5: synthetic user messages never render as right-aligned user bubbles', async ({ page }) => {
    test.skip(!isTargetEnabled(['192', '192-3']), 'target:192-3 not enabled (set ERI_EVAL_TARGET=192 or 192-3)');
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
        const bubbles = await page.evaluate(() =>
          [...document.querySelectorAll('main article')].filter((article) => {
            const align = getComputedStyle(article).alignItems;
            if (align === 'flex-end' || align === 'end') return true;
            const ar = article.getBoundingClientRect();
            const first = article.firstElementChild?.getBoundingClientRect();
            return Boolean(first && first.width > 0 && Math.abs(first.right - ar.right) <= 2 && first.left > ar.left + 20);
          }).map((el) => (el.textContent ?? '').trim())
        );
        expect(bubbles.length, `only 2 human user bubbles in ${theme} (got ${bubbles.length})`).toBe(2);
        expect(bubbles[0]).toContain('human prompt alpha');
        expect(bubbles[1]).toContain('human prompt beta');
        for (const s of synthSnippets) {
          for (const b of bubbles) expect(b, `synthetic "${s}" must not be a user bubble`).not.toContain(s);
        }
      }
      assertClean(m);
    });
  });

  test('[target:192-3] W6a: search HTTP 202 anti-bot never displays Web 能力未启用', async ({ page }) => {
    test.skip(!isTargetEnabled(['192', '192-3']), 'target:192-3 not enabled (set ERI_EVAL_TARGET=192 or 192-3)');
    const stub = await startStubSearchServer(202);
    try {
      await withServer([
        { toolCalls: [{ id: 'call_search_202', name: 'search', args: { query: 'eri antibot 202 test' } }] },
        { text: 'Blocked by search provider HTTP 202 anti-bot response; cannot proceed.' },
        { text: 'Confirmed blocked by search provider HTTP 202.' },
      ], { ERI_WEB_SEARCH_PROVIDER: 'tavily', TAVILY_API_KEY: 'tvly-eval-web-00000000', ERI_WEB_SEARCH_ENDPOINT: stub.url }, async ({ server }) => {
        const sid = await server.createSession('Search 202 Eval');
        const { actions } = await server.waitRunTerminal((await server.sendMessage(sid, 'search web for antibot test')).runId);
        expect(stub.getRequests()).toBe(1);
        expect(actions[0].result_is_error).toBe(true);
        expect(actions[0].result_content).toContain('202');

        const m = await preparePage(page, server.baseURL);
        await page.goto(server.baseURL, { waitUntil: 'networkidle' });
        await expect(page.locator('main')).toContainText('Blocked by search provider HTTP 202');
        for (const theme of ['light', 'dark'] as const) {
          await switchTheme(page, theme);
          const text = await page.locator('main').innerText();
          expect(text, `search query rendered in ${theme}`).toContain('eri antibot 202 test');
          expect(text, `HTTP 202 must never show "Web 能力未启用" (${theme})`).not.toContain('Web 能力未启用');
        }
        assertClean(m);
      });
    } finally {
      await stub.close();
    }
  });

  test('[target:192-4a] W6b: crash-orphaned UNKNOWN card resolves via UI and persists', async ({ page }) => {
    test.skip(!isTargetEnabled(['192', '192-4a']), 'target:192-4a not enabled (set ERI_EVAL_TARGET=192 or 192-4a)');
    await withUnknownActionFixture(async ({ server, runId, actionId }) => {
      const m = await preparePage(page, server.baseURL);
      await page.goto(server.baseURL, { waitUntil: 'networkidle' });
      const card = page.locator('[data-action-state="UNKNOWN"]').first();
      await expect(card).toBeVisible();
      const acceptBtn = card.locator('button', { hasText: /已核对正常|标记完成|确认正常/ }).first();
      await expect(acceptBtn, 'UNKNOWN card must expose explicit accept confirmation button').toBeVisible();
      await expect(acceptBtn).toBeEnabled();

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
