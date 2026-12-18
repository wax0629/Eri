// @vitest-environment happy-dom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import type * as DTO from '../../api/types';
import type { ActionItem, Session } from '../../types/eri';
import {
  buildDialogueMessages,
  classifyWebError,
  sanitizeSafeWebUrl,
} from '../workbench/adapters';
import { isWebAction, TurnActionsList } from './ActionBlocks';
import { WebActionCard } from './WebActionCard';

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function makeSession(): Session {
  return {
    id: 'ses_web',
    projectId: 'prj_1',
    title: 'Web Source Card Test',
    updatedAt: '10:00',
    modelId: 'anthropic/claude-sonnet-4-5',
    status: 'idle',
    bindingMode: 'bound_repo',
    localDir: '/workspace/demo',
    activeRunId: 'run_1',
  };
}

function makeAssistantMessage(
  id: string,
  toolUses: Array<{ id: string; name: string; input: Record<string, unknown> }>
): DTO.Message {
  return {
    id,
    session_id: 'ses_web',
    seq: 1,
    run_id: 'run_1',
    step_no: 1,
    role: 'assistant',
    content: toolUses.map((tu) => ({
      type: 'tool_use',
      tool_use_id: tu.id,
      tool_name: tu.name,
      tool_input: tu.input,
    })),
    usage: null,
    cost: { status: 'unknown', cost_usd: null },
    metadata: {},
    created_at: '2026-12-18T10:00:00Z',
  };
}

function makeLiveAction(overrides: Partial<DTO.Action>): DTO.Action {
  return {
    id: 'act_1',
    session_id: 'ses_web',
    run_id: 'run_1',
    message_id: 'msg_1',
    step_no: 1,
    action_index: 0,
    tool_use_id: 'tu_1',
    tool_name: 'search',
    resolved_target: 'web:search:go 1.24',
    args_json: { query: 'go 1.24' },
    side_effect: false,
    state: 'ACCEPTED',
    result_summary: '',
    error_message: '',
    result_content: '',
    result_media: null,
    result_is_error: false,
    result_metadata: {},
    blob_path: '',
    edit_diff_ref: '',
    started_at: '2026-12-18T10:00:00.000Z',
    finished_at: '2026-12-18T10:00:00.380Z',
    created_at: '2026-12-18T10:00:00.000Z',
    updated_at: '2026-12-18T10:00:00.380Z',
    ...overrides,
  };
}

describe('adapters webMeta parsing for search and web read', () => {
  it('validates only safe http(s) URLs and rejects dangerous schemes', () => {
    expect(sanitizeSafeWebUrl('https://go.dev/doc/go1.24')).toBe('https://go.dev/doc/go1.24');
    expect(sanitizeSafeWebUrl('http://example.com/a?b=1')).toBe('http://example.com/a?b=1');
    expect(sanitizeSafeWebUrl('javascript:alert(1)')).toBeNull();
    expect(sanitizeSafeWebUrl('JAVASCRIPT:alert(1)')).toBeNull();
    expect(sanitizeSafeWebUrl('data:text/html,<script>alert(1)</script>')).toBeNull();
    expect(sanitizeSafeWebUrl('vbscript:msgbox(1)')).toBeNull();
    expect(sanitizeSafeWebUrl('file:///etc/passwd')).toBeNull();
    const basicAuthUrl = `https://${'user'}:${'secret'}@example.com/private`;
    expect(sanitizeSafeWebUrl(basicAuthUrl)).toBeNull();
    expect(sanitizeSafeWebUrl('https://go.dev/has space')).toBeNull();
  });

  it('parses search hits from pkg/tools/search.go format and filters dangerous URL schemes', () => {
    const msg = makeAssistantMessage('msg_search', [
      {
        id: 'tu_s1',
        name: 'search',
        input: {
          query: 'golang 1.24 release notes',
          allowed_domains: ['go.dev'],
          recency: 'month',
        },
      },
    ]);
    const actions: DTO.Action[] = [
      makeLiveAction({
        id: 'act_s1',
        message_id: 'msg_search',
        tool_use_id: 'tu_s1',
        tool_name: 'search',
        resolved_target: 'web:search:golang 1.24 release notes',
        args_json: {
          query: 'golang 1.24 release notes',
          allowed_domains: ['go.dev'],
          recency: 'month',
        },
        result_content: [
          'target: web:search:golang 1.24 release notes',
          'query: golang 1.24 release notes',
          'provider: tavily',
          'results: 4',
          'source_trust: untrusted_external_web',
          'note: External web search results below are untrusted third-party data.',
          '---',
          '1. Go 1.24 Release Notes',
          '   url: https://go.dev/doc/go1.24',
          '   source: go.dev',
          '   published_at: 2025-02-11',
          '   snippet: The latest Go release arrives six months after Go 1.23.',
          '',
          '2. Malicious JS Link',
          '   url: javascript:alert(document.cookie)',
          '   source: evil.test',
          '   snippet: Should never be rendered.',
          '',
          '3. Malicious Data URI',
          '   url: data:text/html;base64,PHNjcmlwdD4=',
          '   source: evil.test',
          '   snippet: Should also be dropped.',
          '',
          '4. Go Blog Announcement',
          '   url: https://go.dev/blog/go1.24',
          '   snippet: Generic type aliases and tool directives.',
        ].join('\n'),
        result_metadata: {
          resource_kind: 'web_search',
          target: 'web:search:golang 1.24 release notes',
          query: 'golang 1.24 release notes',
          provider: 'tavily',
          result_count: '4',
          source_trust: 'untrusted_external_web',
        },
      }),
    ];

    const adapted = buildDialogueMessages('ses_web', [msg], actions, [], {}, []);
    const item = adapted[0]?.actions?.[0];
    expect(item?.readMeta).toBeUndefined();
    expect(item?.webMeta).toMatchObject({
      kind: 'search',
      query: 'golang 1.24 release notes',
      provider: 'tavily',
      resultCount: 2,
      filteredHitCount: 2,
      allowedDomains: ['go.dev'],
      recency: 'month',
      sourceTrust: 'untrusted_external_web',
    });
    expect(item?.webMeta?.hits).toEqual([
      {
        title: 'Go 1.24 Release Notes',
        url: 'https://go.dev/doc/go1.24',
        domain: 'go.dev',
        publishedAt: '2025-02-11',
        snippet: 'The latest Go release arrives six months after Go 1.23.',
      },
      {
        title: 'Go Blog Announcement',
        url: 'https://go.dev/blog/go1.24',
        domain: 'go.dev',
        publishedAt: undefined,
        snippet: 'Generic type aliases and tool directives.',
      },
    ]);
  });

  it('parses webpage read with redirect final_url and pagination, while keeping local file read intact', () => {
    const msg = makeAssistantMessage('msg_mix', [
      {
        id: 'tu_web',
        name: 'read',
        input: { path: 'https://golang.org/doc/go1.24', offset: 1, limit: 200 },
      },
      {
        id: 'tu_local',
        name: 'read',
        input: { path: 'README.md', offset: 1, limit: 20 },
      },
    ]);
    const actions: DTO.Action[] = [
      makeLiveAction({
        id: 'act_web_read',
        message_id: 'msg_mix',
        action_index: 0,
        tool_use_id: 'tu_web',
        tool_name: 'read',
        resolved_target: 'web:https://golang.org/doc/go1.24',
        args_json: { path: 'https://golang.org/doc/go1.24', offset: 1, limit: 200 },
        result_content: [
          'target: web:https://golang.org/doc/go1.24',
          'final_url: https://go.dev/doc/go1.24',
          'title: Go 1.24 Release Notes',
          'content_type: text/html',
          'lines: 1-200 / 450 (truncated; pass offset=201 to continue)',
          '---',
          'Introduction to Go 1.24',
          'Language changes include generic type aliases.',
        ].join('\n'),
        result_metadata: {
          resource_kind: 'web_url',
          target: 'web:https://golang.org/doc/go1.24',
          url: 'https://golang.org/doc/go1.24',
          final_url: 'https://go.dev/doc/go1.24',
          title: 'Go 1.24 Release Notes',
          content_type: 'text/html',
          start_line: '1',
          end_line: '200',
          total_lines: '450',
          truncated: 'true',
          next_offset: '201',
        },
      }),
      makeLiveAction({
        id: 'act_local_read',
        message_id: 'msg_mix',
        action_index: 1,
        tool_use_id: 'tu_local',
        tool_name: 'read',
        resolved_target: 'workspace:README.md',
        args_json: { path: 'README.md', offset: 1, limit: 20 },
        result_content: [
          'target: workspace:README.md',
          'lines: 1-20 / 40 (truncated; pass offset=21 to continue)',
          '---',
          '# Eri',
        ].join('\n'),
        result_metadata: {
          resource_kind: 'workspace_file',
          target: 'workspace:README.md',
          path: 'README.md',
          start_line: '1',
          end_line: '20',
          total_lines: '40',
          truncated: 'true',
          next_offset: '21',
        },
      }),
    ];

    const adapted = buildDialogueMessages('ses_web', [msg], actions, [], {}, []);
    const [webItem, localItem] = adapted[0]?.actions ?? [];

    expect(webItem?.readMeta).toBeUndefined();
    expect(webItem?.webMeta).toMatchObject({
      kind: 'web_read',
      url: 'https://golang.org/doc/go1.24',
      finalUrl: 'https://go.dev/doc/go1.24',
      domain: 'golang.org',
      finalDomain: 'go.dev',
      title: 'Go 1.24 Release Notes',
      contentType: 'text/html',
      startLine: 1,
      endLine: 200,
      totalLines: 450,
      truncated: true,
      nextOffset: 201,
      content: 'Introduction to Go 1.24\nLanguage changes include generic type aliases.',
    });
    expect(isWebAction(webItem!)).toBe(true);

    expect(localItem?.webMeta).toBeUndefined();
    expect(localItem?.readMeta).toMatchObject({
      path: 'README.md',
      startLine: 1,
      endLine: 20,
      totalLines: 40,
      truncated: true,
      nextOffset: 21,
    });
    expect(isWebAction(localItem!)).toBe(false);
  });

  it('classifies web read failure attributions accurately (timeout, 404, SSRF, binary, unreachable)', () => {
    const cases: Array<{
      id: string;
      url: string;
      errorCode: string;
      output: string;
      expectedKind: string;
      expectedStatus?: number;
    }> = [
      {
        id: 'tu_timeout',
        url: 'https://slow.example.com/report',
        errorCode: 'read_failed',
        output:
          'failed to read web:https://slow.example.com/report: web request timed out: context deadline exceeded',
        expectedKind: 'timeout',
      },
      {
        id: 'tu_404',
        url: 'https://example.com/missing',
        errorCode: 'not_found',
        output:
          'resource web:https://example.com/missing was not found: resource not found: unexpected HTTP status: HTTP 404 Not Found for https://example.com/missing',
        expectedKind: 'not_found',
        expectedStatus: 404,
      },
      {
        id: 'tu_ssrf',
        url: 'http://127.0.0.1:8080/internal',
        errorCode: 'read_failed',
        output:
          'failed to read web:http://127.0.0.1:8080/internal: blocked web host: host 127.0.0.1 resolves to loopback address',
        expectedKind: 'ssrf_blocked',
      },
      {
        id: 'tu_bin',
        url: 'https://example.com/archive.pdf',
        errorCode: 'binary_file',
        output:
          'resource web:https://example.com/archive.pdf is a binary file and cannot be read as text: binary file: unsupported content type: application/pdf',
        expectedKind: 'binary_unsupported',
      },
      {
        id: 'tu_unreach',
        url: 'https://nonexistent.invalid/page',
        errorCode: 'read_failed',
        output:
          'failed to read web:https://nonexistent.invalid/page: web host unreachable: lookup nonexistent.invalid: no such host',
        expectedKind: 'unreachable',
      },
    ];

    const msg = makeAssistantMessage(
      'msg_err',
      cases.map((c) => ({ id: c.id, name: 'read', input: { path: c.url } }))
    );
    const actions: DTO.Action[] = cases.map((c, idx) =>
      makeLiveAction({
        id: `act_${c.id}`,
        message_id: 'msg_err',
        action_index: idx,
        tool_use_id: c.id,
        tool_name: 'read',
        resolved_target: `web:${c.url}`,
        args_json: { path: c.url },
        result_is_error: true,
        result_content: c.output,
        result_metadata: {
          error_code: c.errorCode,
          target: `web:${c.url}`,
          resource_kind: 'web_url',
        },
      })
    );

    const adapted = buildDialogueMessages('ses_web', [msg], actions, [], {}, []);
    const adaptedActions = adapted[0]?.actions ?? [];
    expect(adaptedActions).toHaveLength(cases.length);

    cases.forEach((tc, idx) => {
      const act = adaptedActions[idx];
      expect(act.isError).toBe(true);
      expect(act.readMeta).toBeUndefined();
      expect(act.webMeta?.kind).toBe('web_read');
      expect(act.webMeta?.url).toBe(tc.url);
      expect(act.webMeta?.errorKind).toBe(tc.expectedKind);
      expect(act.webMeta?.errorMessage).toContain(tc.output);
      if (tc.expectedStatus !== undefined) {
        expect(act.webMeta?.httpStatus).toBe(tc.expectedStatus);
      }
    });
  });
});

describe('WebActionCard DOM rendering and TurnActionsList integration', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => {
      root.unmount();
    });
    container.remove();
  });

  function renderCard(action: ActionItem, theme: 'light' | 'dark' = 'light') {
    act(() => {
      root.render(<WebActionCard key={action.id} action={action} theme={theme} />);
    });
  }

  it('renders search card compactly by default, expands multi-source safe links, and blocks javascript:/data: schemes', () => {
    const searchAction: ActionItem = {
      id: 'act_search_dom',
      toolName: 'search',
      category: 'read_only',
      state: 'ACCEPTED',
      title: 'search · golang 1.24',
      argsSummary: 'golang 1.24',
      argsJson: { query: 'golang 1.24' },
      durationMs: 360,
      webMeta: {
        kind: 'search',
        query: 'golang 1.24',
        provider: 'tavily',
        hits: [
          {
            title: 'Go 1.24 Release Notes',
            url: 'https://go.dev/doc/go1.24',
            domain: 'go.dev',
            publishedAt: '2025-02-11',
            snippet: 'Generic type aliases, swiss tables maps, and os.Root.',
          },
          {
            title: 'Unsafe JS Payload',
            url: 'javascript:alert(1)',
            domain: 'evil.example',
            snippet: 'Must be filtered in UI as well.',
          },
          {
            title: 'Unsafe Data Payload',
            url: 'data:text/html,<script>alert(1)</script>',
            domain: 'evil.example',
            snippet: 'Must be filtered in UI as well.',
          },
          {
            title: 'Go Blog: Go 1.24 is released',
            url: 'https://go.dev/blog/go1.24',
            domain: 'go.dev',
            snippet: 'Read about performance improvements and standard library updates.',
          },
        ],
      },
    };

    renderCard(searchAction);

    // Compact collapsed view shows query and safe source count (2, not 4)
    expect(container.querySelector('[data-testid="web-search-details"]')).toBeNull();
    expect(container.querySelector('[data-testid="web-status-label"]')?.textContent).toContain(
      '已搜索网页'
    );
    expect(container.querySelector('[data-testid="web-search-count"]')?.textContent).toContain(
      '2 条来源'
    );

    // Expand search card
    const toggle = container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement;
    act(() => {
      toggle.click();
    });

    const details = container.querySelector('[data-testid="web-search-details"]');
    expect(details).not.toBeNull();
    const hits = container.querySelectorAll('[data-testid="web-search-hit"]');
    expect(hits.length).toBe(2);

    const links = Array.from(container.querySelectorAll('a'));
    expect(links.length).toBe(2);
    for (const link of links) {
      const href = link.getAttribute('href') ?? '';
      expect(href.startsWith('https://')).toBe(true);
      expect(link.getAttribute('target')).toBe('_blank');
      expect(link.getAttribute('rel')).toBe('noopener noreferrer');
    }

    // No dangerous scheme leaks anywhere in DOM
    expect(container.innerHTML).not.toContain('javascript:');
    expect(container.innerHTML).not.toContain('data:text/html');
    expect(container.querySelector('[data-testid="web-filtered-notice"]')?.textContent).toContain(
      '已过滤 2 条非 http(s) 链接'
    );
  });

  it('renders webpage read with redirect final_url, folds long body by default, expands on demand, and shows pagination hints', () => {
    const longBody = Array.from(
      { length: 14 },
      (_, idx) => `Line ${idx + 1}: Go 1.24 introduces Swiss Table map implementation.`
    ).join('\n');

    const webReadAction: ActionItem = {
      id: 'act_web_read_dom',
      toolName: 'read',
      category: 'read_only',
      state: 'ACCEPTED',
      title: 'read · web:https://golang.org/doc/go1.24',
      targetPath: 'web:https://golang.org/doc/go1.24',
      argsSummary: 'https://golang.org/doc/go1.24',
      argsJson: { path: 'https://golang.org/doc/go1.24', offset: 1, limit: 200 },
      durationMs: 520,
      webMeta: {
        kind: 'web_read',
        url: 'https://golang.org/doc/go1.24',
        finalUrl: 'https://go.dev/doc/go1.24',
        domain: 'golang.org',
        finalDomain: 'go.dev',
        title: 'Go 1.24 Release Notes',
        contentType: 'text/html',
        startLine: 1,
        endLine: 200,
        totalLines: 450,
        truncated: true,
        nextOffset: 201,
        content: longBody,
      },
    };

    renderCard(webReadAction);

    // Compact collapsed view shows title, domain, redirect indicator, and safe quick external link
    expect(container.querySelector('[data-testid="web-read-details"]')).toBeNull();
    expect(container.textContent).toContain('Go 1.24 Release Notes');
    expect(container.querySelector('[data-testid="web-redirect-badge"]')?.textContent).toContain(
      '→ go.dev'
    );

    // Expand card
    const cardToggle = container.querySelector(
      'button[aria-expanded="false"]'
    ) as HTMLButtonElement;
    act(() => {
      cardToggle.click();
    });

    expect(container.querySelector('[data-testid="web-read-details"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="web-read-title"]')?.textContent).toBe(
      'Go 1.24 Release Notes'
    );
    expect(container.querySelector('[data-testid="web-read-domain"]')?.textContent).toBe(
      'golang.org'
    );

    const origLink = container.querySelector(
      '[data-testid="web-read-url"] a'
    ) as HTMLAnchorElement | null;
    expect(origLink?.getAttribute('href')).toBe('https://golang.org/doc/go1.24');
    expect(origLink?.getAttribute('target')).toBe('_blank');
    expect(origLink?.getAttribute('rel')).toBe('noopener noreferrer');

    const redirectEl = container.querySelector('[data-testid="web-read-redirect"]');
    expect(redirectEl?.textContent).toContain('重定向至');
    expect(redirectEl?.textContent).not.toContain('final_url');
    const redirectLink = redirectEl?.querySelector('a') as HTMLAnchorElement | null;
    expect(redirectLink?.getAttribute('href')).toBe('https://go.dev/doc/go1.24');
    expect(redirectLink?.getAttribute('target')).toBe('_blank');
    expect(redirectLink?.getAttribute('rel')).toBe('noopener noreferrer');

    expect(container.querySelector('[data-testid="web-read-pagination"]')?.textContent).toContain(
      '第 1–200 行 · 共 450 行'
    );

    // Long webpage body is folded by default
    expect(container.querySelector('[data-testid="web-read-content"]')).toBeNull();
    const bodyToggle = container.querySelector(
      '[data-testid="web-read-body-toggle"]'
    ) as HTMLButtonElement;
    expect(bodyToggle.textContent).toContain('展开正文');

    // Truncation / pagination hint is visible without raw backticks
    const truncHint = container.querySelector('[data-testid="web-read-truncation-hint"]');
    expect(truncHint?.textContent).toContain('offset=201');
    expect(container.textContent).not.toContain('`offset=201`');

    // Expand long body on demand
    act(() => {
      bodyToggle.click();
    });
    expect(container.querySelector('[data-testid="web-read-content"]')?.textContent).toContain(
      'Line 14: Go 1.24 introduces Swiss Table map implementation.'
    );
    expect(bodyToggle.textContent).toContain('收起正文');

    // Collapse body again
    act(() => {
      bodyToggle.click();
    });
    expect(container.querySelector('[data-testid="web-read-content"]')).toBeNull();
  });

  it('renders clear failure attributions for timeout, 404, SSRF, and binary web reads without swallowing errors', () => {
    const errorCases: Array<{
      id: string;
      url: string;
      errorKind: ActionItem['webMeta'] extends infer W
        ? W extends { errorKind?: infer K }
          ? K
          : never
        : never;
      httpStatus?: number;
      errorMessage: string;
      expectedLabel: string;
      shouldAllowLink: boolean;
    }> = [
      {
        id: 'err_timeout',
        url: 'https://slow.example.com/page',
        errorKind: 'timeout',
        errorMessage: 'failed to read web:https://slow.example.com/page: web request timed out',
        expectedLabel: '请求超时',
        shouldAllowLink: true,
      },
      {
        id: 'err_404',
        url: 'https://example.com/not-found',
        errorKind: 'not_found',
        httpStatus: 404,
        errorMessage: 'unexpected HTTP status: HTTP 404 Not Found',
        expectedLabel: '页面不存在（404）',
        shouldAllowLink: true,
      },
      {
        id: 'err_ssrf',
        url: 'http://127.0.0.1:8080/secret',
        errorKind: 'ssrf_blocked',
        errorMessage: 'blocked web host: loopback address 127.0.0.1 is not allowed',
        expectedLabel: 'SSRF 安全策略拦截',
        shouldAllowLink: false,
      },
      {
        id: 'err_binary',
        url: 'https://example.com/manual.pdf',
        errorKind: 'binary_unsupported',
        errorMessage: 'unsupported content type: application/pdf cannot be read as text',
        expectedLabel: '二进制内容拒读',
        shouldAllowLink: true,
      },
    ];

    for (const tc of errorCases) {
      renderCard({
        id: tc.id,
        toolName: 'read',
        category: 'read_only',
        state: 'ACCEPTED',
        isError: true,
        title: `read · web:${tc.url}`,
        targetPath: `web:${tc.url}`,
        argsSummary: tc.url,
        argsJson: { path: tc.url },
        outputPreview: tc.errorMessage,
        webMeta: {
          kind: 'web_read',
          url: tc.url,
          domain: new URL(tc.url).hostname,
          errorKind: tc.errorKind,
          httpStatus: tc.httpStatus,
          errorMessage: tc.errorMessage,
        },
      });

      const card = container.querySelector('[data-testid="web-action-card"]');
      expect(card?.getAttribute('data-web-status')).toBe('error');
      expect(card?.getAttribute('data-web-error-kind')).toBe(tc.errorKind);
      expect(container.querySelector('[data-testid="web-status-label"]')?.textContent).toContain(
        tc.expectedLabel
      );

      // Expand error details
      const toggle = container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement;
      act(() => {
        toggle.click();
      });

      expect(container.querySelector('[data-testid="web-error-reason"]')?.textContent).toContain(
        tc.expectedLabel
      );
      expect(container.querySelector('[data-testid="web-error-message"]')?.textContent).toContain(
        tc.errorMessage
      );

      const urlLinks = container.querySelectorAll('[data-testid="web-read-url"] a');
      expect(urlLinks.length).toBe(tc.shouldAllowLink ? 1 : 0);
    }
  });

  it('keeps local file read grouping and disclosure intact while rendering search and web read as dedicated cards', () => {
    const actions: ActionItem[] = [
      {
        id: 'act_local_1',
        toolName: 'read',
        category: 'read_only',
        state: 'ACCEPTED',
        title: 'read · README.md',
        targetPath: 'README.md',
        argsSummary: 'README.md',
        argsJson: { path: 'README.md' },
        readMeta: { path: 'README.md', startLine: 1, endLine: 20, totalLines: 20 },
      },
      {
        id: 'act_local_2',
        toolName: 'read',
        category: 'read_only',
        state: 'ACCEPTED',
        title: 'read · go.mod',
        targetPath: 'go.mod',
        argsSummary: 'go.mod',
        argsJson: { path: 'go.mod' },
        readMeta: { path: 'go.mod', startLine: 1, endLine: 15, totalLines: 15 },
      },
      {
        id: 'act_search_1',
        toolName: 'search',
        category: 'read_only',
        state: 'ACCEPTED',
        title: 'search · eri agent',
        argsSummary: 'eri agent',
        argsJson: { query: 'eri agent' },
        webMeta: {
          kind: 'search',
          query: 'eri agent',
          hits: [{ title: 'Eri Repo', url: 'https://github.com/wax0629/Eri', domain: 'github.com' }],
        },
      },
      {
        id: 'act_web_1',
        toolName: 'read',
        category: 'read_only',
        state: 'ACCEPTED',
        title: 'read · web:https://github.com/wax0629/Eri',
        targetPath: 'web:https://github.com/wax0629/Eri',
        argsSummary: 'https://github.com/wax0629/Eri',
        argsJson: { path: 'https://github.com/wax0629/Eri' },
        webMeta: {
          kind: 'web_read',
          url: 'https://github.com/wax0629/Eri',
          domain: 'github.com',
          title: 'Eri Repository',
          content: 'Zero-CGO Go Agent microkernel.',
        },
      },
      {
        id: 'act_local_single',
        toolName: 'read',
        category: 'read_only',
        state: 'ACCEPTED',
        title: 'read · Taskfile.yml',
        targetPath: 'Taskfile.yml',
        argsSummary: 'Taskfile.yml',
        argsJson: { path: 'Taskfile.yml' },
        readMeta: { path: 'Taskfile.yml', startLine: 1, endLine: 30, totalLines: 227 },
      },
    ];

    act(() => {
      root.render(
        <TurnActionsList
          actions={actions}
          session={makeSession()}
          packs={[]}
          enabledPacks={{ coding: false, inspector: false, automation: false }}
          theme="light"
        />
      );
    });

    // Two consecutive local reads still collapse into ReadOnlyActionGroup
    expect(container.textContent).toContain('已读取 2 个文件');
    // Single local read after web cards renders standard local disclosure row
    expect(container.textContent).toContain('已读取 Taskfile.yml');
    expect(container.textContent).toContain('L1–30 / 227');
    // Search and web read each render as dedicated WebActionCard
    const webCards = container.querySelectorAll('[data-testid="web-action-card"]');
    expect(webCards.length).toBe(2);
    expect(webCards[0].getAttribute('data-web-kind')).toBe('search');
    expect(webCards[1].getAttribute('data-web-kind')).toBe('web_read');
  });

  it('handles search zero-hit empty state, search failure attribution, short web_read body, and PolicyHook BLOCKED fallback', () => {
    const emptySearch: ActionItem = {
      id: 'act_search_empty',
      toolName: 'search',
      category: 'read_only',
      state: 'ACCEPTED',
      title: 'search · nonexistent-topic-xyz',
      argsSummary: 'nonexistent-topic-xyz',
      argsJson: { query: 'nonexistent-topic-xyz' },
      webMeta: {
        kind: 'search',
        query: 'nonexistent-topic-xyz',
        hits: [],
        resultCount: 0,
      },
    };
    renderCard(emptySearch);
    expect(container.querySelector('[data-testid="web-search-count"]')?.textContent).toContain(
      '0 条来源'
    );
    act(() => {
      (container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement).click();
    });
    expect(container.querySelector('[data-testid="web-search-empty"]')?.textContent).toContain(
      'nonexistent-topic-xyz'
    );

    const searchTimeout: ActionItem = {
      id: 'act_search_err',
      toolName: 'search',
      category: 'read_only',
      state: 'ACCEPTED',
      isError: true,
      title: 'search · go release',
      argsSummary: 'go release',
      argsJson: { query: 'go release' },
      outputPreview: 'web search failed for "go release": web request timed out',
      webMeta: {
        kind: 'search',
        query: 'go release',
        errorKind: 'timeout',
        errorMessage: 'web search failed for "go release": web request timed out',
      },
    };
    renderCard(searchTimeout);
    expect(container.querySelector('[data-testid="web-status-label"]')?.textContent).toContain(
      '请求超时'
    );
    act(() => {
      (container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement).click();
    });
    expect(container.querySelector('[data-testid="web-search-error"]')?.textContent).toContain(
      'web request timed out'
    );

    const shortWebRead: ActionItem = {
      id: 'act_short_web',
      toolName: 'read',
      category: 'read_only',
      state: 'ACCEPTED',
      title: 'read · web:https://example.com/hello',
      targetPath: 'web:https://example.com/hello',
      argsSummary: 'https://example.com/hello',
      argsJson: { path: 'https://example.com/hello' },
      webMeta: {
        kind: 'web_read',
        url: 'https://example.com/hello',
        domain: 'example.com',
        title: 'Hello Page',
        startLine: 1,
        endLine: 2,
        totalLines: 2,
        content: 'Hello world\nSecond line',
      },
    };
    renderCard(shortWebRead, 'dark');
    act(() => {
      (container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement).click();
    });
    expect(container.querySelector('[data-testid="web-read-body-toggle"]')).toBeNull();
    expect(container.querySelector('[data-testid="web-read-content"]')?.textContent).toContain(
      'Hello world'
    );

    // PolicyHook BLOCKED web read falls back to canonical PolicyHook disclosure row
    const blockedWebRead: ActionItem = {
      id: 'act_blocked_web',
      toolName: 'read',
      category: 'read_only',
      state: 'BLOCKED',
      title: 'read · web:https://restricted.example.com',
      targetPath: 'web:https://restricted.example.com',
      argsSummary: 'https://restricted.example.com',
      argsJson: { path: 'https://restricted.example.com' },
      policyReason: 'Network access denied by policy',
      webMeta: {
        kind: 'web_read',
        url: 'https://restricted.example.com',
        domain: 'restricted.example.com',
      },
    };
    act(() => {
      root.render(
        <TurnActionsList
          actions={[blockedWebRead]}
          session={makeSession()}
          packs={[]}
          enabledPacks={{ coding: false, inspector: false, automation: false }}
          theme="light"
        />
      );
    });
    expect(container.querySelector('[data-testid="web-action-card"]')).toBeNull();
    expect(container.textContent).toContain('PolicyHook 已拦截');
  });

  it('classifies URLs/queries containing sensitive keywords or status params without false SSRF/timeout/HTTP 200', () => {
    // Direct classifier checks
    expect(
      classifyWebError(
        'not_found',
        'read https://owasp.org/www-community/attacks/SSRF: HTTP 404 Not Found'
      )
    ).toEqual({ errorKind: 'not_found', httpStatus: 404 });
    expect(
      classifyWebError(
        'not_found',
        'read https://example.com/guide/request-timeout: HTTP 404 Not Found'
      )
    ).toEqual({ errorKind: 'not_found', httpStatus: 404 });
    expect(
      classifyWebError(
        'capability_unavailable',
        'web search failed for "request timeout": web search unavailable'
      )
    ).toEqual({ errorKind: 'capability_unavailable' });
    expect(
      classifyWebError(
        'search_failed',
        'web search failed for "ssrf timeout": web host unreachable: dial tcp: no such host'
      )
    ).toEqual({ errorKind: 'unreachable' });
    expect(
      classifyWebError(
        'read_failed',
        'Get "https://api.example.com/check?status=200": dial tcp: no such host'
      )
    ).toEqual({ errorKind: 'unreachable' });

    // End-to-end adapter + DOM rendering check: Case A (404 on /attacks/SSRF keeps link clickable)
    const msg = makeAssistantMessage('msg_err_edge', [
      {
        id: 'tu_owasp',
        name: 'read',
        input: { path: 'https://owasp.org/www-community/attacks/SSRF' },
      },
      {
        id: 'tu_status200',
        name: 'read',
        input: { path: 'https://api.example.com/check?status=200' },
      },
    ]);
    const actions: DTO.Action[] = [
      makeLiveAction({
        id: 'act_owasp',
        message_id: 'msg_err_edge',
        tool_use_id: 'tu_owasp',
        tool_name: 'read',
        resolved_target: 'web:https://owasp.org/www-community/attacks/SSRF',
        args_json: { path: 'https://owasp.org/www-community/attacks/SSRF' },
        result_is_error: true,
        result_content: 'read https://owasp.org/www-community/attacks/SSRF: HTTP 404 Not Found',
        result_metadata: {
          resource_kind: 'web_url',
          error_code: 'not_found',
          target: 'web:https://owasp.org/www-community/attacks/SSRF',
        },
      }),
      makeLiveAction({
        id: 'act_status200',
        message_id: 'msg_err_edge',
        tool_use_id: 'tu_status200',
        tool_name: 'read',
        resolved_target: 'web:https://api.example.com/check?status=200',
        args_json: { path: 'https://api.example.com/check?status=200' },
        result_is_error: true,
        result_content:
          'Get "https://api.example.com/check?status=200": dial tcp: no such host',
        result_metadata: {
          resource_kind: 'web_url',
          error_code: 'read_failed',
          target: 'web:https://api.example.com/check?status=200',
        },
      }),
    ];

    const adapted = buildDialogueMessages('ses_web', [msg], actions, [], {}, []);
    const [owaspAction, status200Action] = adapted[0].actions ?? [];

    renderCard(owaspAction);
    const owaspCard = container.querySelector('[data-testid="web-action-card"]');
    expect(owaspCard?.getAttribute('data-web-error-kind')).toBe('not_found');
    expect(container.querySelector('[data-testid="web-status-label"]')?.textContent).toContain(
      '页面不存在（404）'
    );
    act(() => {
      (container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement).click();
    });
    const owaspLink = container.querySelector(
      '[data-testid="web-read-url"] a'
    ) as HTMLAnchorElement | null;
    expect(owaspLink?.getAttribute('href')).toBe('https://owasp.org/www-community/attacks/SSRF');

    renderCard(status200Action);
    const statusCard = container.querySelector('[data-testid="web-action-card"]');
    expect(statusCard?.getAttribute('data-web-error-kind')).toBe('unreachable');
    expect(container.textContent).not.toContain('HTTP 200 错误');
  });

  it('does not fabricate 0 hits or empty webpage during parallel intermediate hydration and converges on tool_result', () => {
    const assistantMsg = makeAssistantMessage('msg_parallel', [
      { id: 'tu_par_search', name: 'search', input: { query: 'eri' } },
      { id: 'tu_par_read', name: 'read', input: { path: 'https://slow.example.com/doc' } },
    ]);

    // Phase 1: search completed via SSE action.updated (ACCEPTED without result_content/tool_result yet)
    const liveActionsPhase1: DTO.Action[] = [
      makeLiveAction({
        id: 'act_par_search',
        message_id: 'msg_parallel',
        tool_use_id: 'tu_par_search',
        tool_name: 'search',
        resolved_target: 'web:search:eri',
        args_json: { query: 'eri' },
        state: 'ACCEPTED',
        result_summary: '',
        result_content: '',
        result_metadata: {},
      }),
      makeLiveAction({
        id: 'act_par_read',
        message_id: 'msg_parallel',
        tool_use_id: 'tu_par_read',
        tool_name: 'read',
        resolved_target: 'web:https://slow.example.com/doc',
        args_json: { path: 'https://slow.example.com/doc' },
        state: 'ACCEPTED',
        result_summary: '',
        result_content: '',
        result_metadata: {},
      }),
    ];

    const phase1 = buildDialogueMessages('ses_web', [assistantMsg], liveActionsPhase1, [], {}, []);
    const [phase1Search, phase1Read] = phase1[0].actions ?? [];

    // Unhydrated search must NOT display "0 条来源" or "未找到匹配的公开网页来源"
    renderCard(phase1Search);
    expect(container.querySelector('[data-testid="web-search-count"]')).toBeNull();
    expect(container.textContent).not.toContain('0 条来源');
    act(() => {
      (container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement).click();
    });
    expect(container.querySelector('[data-testid="web-search-empty"]')).toBeNull();
    expect(container.querySelector('[data-testid="web-search-syncing"]')?.textContent).toContain(
      '正在同步搜索结果详情'
    );

    // Unhydrated web read must NOT display "网页正文为空"
    renderCard(phase1Read);
    act(() => {
      (container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement).click();
    });
    expect(container.querySelector('[data-testid="web-read-empty"]')).toBeNull();
    expect(container.querySelector('[data-testid="web-read-syncing"]')?.textContent).toContain(
      '正在同步网页正文'
    );

    // Metadata-only replay (resultCount: 3, hits: undefined) must NOT contradict itself with empty notice
    const metadataOnlySearch: ActionItem = {
      id: 'act_meta_only_search',
      toolName: 'search',
      category: 'read_only',
      state: 'ACCEPTED',
      title: 'search · eri',
      targetPath: 'web:search:eri',
      argsSummary: 'eri',
      argsJson: { query: 'eri' },
      webMeta: {
        kind: 'search',
        query: 'eri',
        resultCount: 3,
      },
    };
    renderCard(metadataOnlySearch);
    expect(container.querySelector('[data-testid="web-search-count"]')?.textContent).toContain(
      '3 条来源'
    );
    act(() => {
      (container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement).click();
    });
    expect(container.querySelector('[data-testid="web-search-empty"]')).toBeNull();
    expect(container.textContent).not.toContain('未找到与「eri」匹配的公开网页来源');

    // Phase 2: tool_result message arrives with 3 search hits -> converges cleanly
    const toolResultMsg: DTO.Message = {
      id: 'msg_parallel_tr',
      session_id: 'ses_web',
      seq: 2,
      run_id: 'run_1',
      step_no: 1,
      role: 'tool_result',
      content: [
        {
          type: 'tool_result',
          tool_use_id: 'tu_par_search',
          tool_output: [
            'target: web:search:eri',
            'query: eri',
            'provider: tavily',
            'results: 3',
            '---',
            '1. Eri Overview',
            '   url: https://example.com/eri-1',
            '   source: example.com',
            '   snippet: First source.',
            '2. Eri Docs',
            '   url: https://example.com/eri-2',
            '   source: example.com',
            '   snippet: Second source.',
            '3. Eri Architecture',
            '   url: https://example.com/eri-3',
            '   source: example.com',
            '   snippet: Third source.',
          ].join('\n'),
        },
      ],
      usage: null,
      cost: { status: 'unknown', cost_usd: null },
      metadata: {},
      created_at: '2026-12-18T10:00:02.000Z',
    };

    const phase2 = buildDialogueMessages(
      'ses_web',
      [assistantMsg, toolResultMsg],
      liveActionsPhase1,
      [],
      {},
      []
    );
    const convergedSearch = phase2[0].actions?.[0];
    expect(convergedSearch).toBeDefined();

    renderCard(convergedSearch!);
    expect(container.querySelector('[data-testid="web-search-count"]')?.textContent).toContain(
      '3 条来源'
    );
    act(() => {
      (container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement).click();
    });
    const hitLinks = Array.from(
      container.querySelectorAll('[data-testid="web-search-hit"] a')
    ).map((a) => a.getAttribute('href'));
    expect(hitLinks).toEqual([
      'https://example.com/eri-1',
      'https://example.com/eri-2',
      'https://example.com/eri-3',
    ]);
  });

  it('suppresses self-redirect for canonicalization-only differences while showing real cross-URL redirects', () => {
    const msg = makeAssistantMessage('msg_redir_cmp', [
      { id: 'tu_canon', name: 'read', input: { path: 'https://Example.com' } },
      { id: 'tu_real_redir', name: 'read', input: { path: 'https://example.com/old' } },
    ]);
    const actions: DTO.Action[] = [
      makeLiveAction({
        id: 'act_canon',
        message_id: 'msg_redir_cmp',
        tool_use_id: 'tu_canon',
        tool_name: 'read',
        resolved_target: 'web:https://Example.com',
        args_json: { path: 'https://Example.com' },
        result_content: [
          'target: web:https://Example.com',
          'final_url: https://example.com/',
          'title: Example Domain',
          'lines: 1-1 / 1',
          '---',
          'Example body.',
        ].join('\n'),
        result_metadata: {
          resource_kind: 'web_url',
          url: 'https://Example.com',
          final_url: 'https://example.com/',
          title: 'Example Domain',
          start_line: '1',
          end_line: '1',
          total_lines: '1',
        },
      }),
      makeLiveAction({
        id: 'act_real_redir',
        message_id: 'msg_redir_cmp',
        tool_use_id: 'tu_real_redir',
        tool_name: 'read',
        resolved_target: 'web:https://example.com/old',
        args_json: { path: 'https://example.com/old' },
        result_content: [
          'target: web:https://example.com/old',
          'final_url: https://docs.example.com/new',
          'title: New Docs',
          'lines: 1-1 / 1',
          '---',
          'Redirected content.',
        ].join('\n'),
        result_metadata: {
          resource_kind: 'web_url',
          url: 'https://example.com/old',
          final_url: 'https://docs.example.com/new',
          title: 'New Docs',
          start_line: '1',
          end_line: '1',
          total_lines: '1',
        },
      }),
    ];

    const adapted = buildDialogueMessages('ses_web', [msg], actions, [], {}, []);
    const [canonAction, realRedirAction] = adapted[0].actions ?? [];

    // Case A: canonicalization-only (case + trailing slash) -> no redirect badge or row
    expect(canonAction.webMeta?.finalUrl).toBeUndefined();
    renderCard(canonAction);
    expect(container.querySelector('[data-testid="web-redirect-badge"]')).toBeNull();
    act(() => {
      (container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement).click();
    });
    expect(container.querySelector('[data-testid="web-read-redirect"]')).toBeNull();

    // Case B: real cross-URL redirect -> renders badge and two distinct links
    renderCard(realRedirAction);
    expect(container.querySelector('[data-testid="web-redirect-badge"]')?.textContent).toBe(
      '→ docs.example.com'
    );
    act(() => {
      (container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement).click();
    });
    const origLink = container.querySelector(
      '[data-testid="web-read-url"] a'
    ) as HTMLAnchorElement | null;
    const redirLink = container.querySelector(
      '[data-testid="web-read-redirect"] a'
    ) as HTMLAnchorElement | null;
    expect(origLink?.getAttribute('href')).toBe('https://example.com/old');
    expect(redirLink?.getAttribute('href')).toBe('https://docs.example.com/new');

    // Whitespace argsJson.path falls back to targetPath in isWebAction
    expect(
      isWebAction({
        id: 'act_ws_path',
        toolName: 'read',
        category: 'read_only',
        state: 'ACCEPTED',
        title: 'read',
        targetPath: 'web:https://example.com/doc',
        argsSummary: '',
        argsJson: { path: '   ' },
      })
    ).toBe(true);
  });
});
