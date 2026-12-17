// @vitest-environment happy-dom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type * as DTO from '../../api/types';
import type { ActionItem, Session } from '../../types/eri';
import { buildDialogueMessages } from '../workbench/adapters';
import { TurnActionsList } from './ActionBlocks';
import { ExecActionCard } from './ExecActionCard';

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function jsonResponse(body: unknown, status = 200, seq = 1): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      'Content-Type': 'application/json',
      'X-Eri-Event-Instance': 'exec_dom_test',
      'X-Eri-Snapshot-Seq': String(seq),
    },
  });
}

function makeSession(): Session {
  return {
    id: 'ses_exec',
    projectId: 'prj_1',
    title: 'Exec Card Test',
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
  toolUseId: string,
  toolName: string,
  toolInput: Record<string, unknown>
): DTO.Message {
  return {
    id,
    session_id: 'ses_exec',
    seq: 1,
    run_id: 'run_1',
    step_no: 1,
    role: 'assistant',
    content: [
      {
        type: 'tool_use',
        tool_use_id: toolUseId,
        tool_name: toolName,
        tool_input: toolInput,
      },
    ],
    usage: null,
    cost: { status: 'unknown', cost_usd: null },
    metadata: {},
    created_at: '2026-12-17T10:00:00Z',
  };
}

function makeLiveAction(overrides: Partial<DTO.Action>): DTO.Action {
  return {
    id: 'act_1',
    session_id: 'ses_exec',
    run_id: 'run_1',
    message_id: 'msg_1',
    step_no: 1,
    action_index: 0,
    tool_use_id: 'tu_1',
    tool_name: 'bash',
    resolved_target: 'bash:echo hello',
    args_json: { command: 'echo hello' },
    side_effect: true,
    state: 'ACCEPTED',
    result_summary: '',
    error_message: '',
    result_content: '',
    result_media: null,
    result_is_error: false,
    result_metadata: {},
    blob_path: '',
    edit_diff_ref: '',
    started_at: '2026-12-17T10:00:00.000Z',
    finished_at: '2026-12-17T10:00:00.420Z',
    created_at: '2026-12-17T10:00:00.000Z',
    updated_at: '2026-12-17T10:00:00.420Z',
    ...overrides,
  };
}

describe('adapters execMeta parsing for bash and task', () => {
  it('parses bash foreground success, failure, truncated blob://, backgrounded, and daemon outputs', () => {
    const messages = [
      makeAssistantMessage('msg_1', 'tu_ok', 'bash', {
        command: 'go test ./pkg/tools/...',
        cwd: '/workspace/demo',
      }),
    ];
    const actions: DTO.Action[] = [
      makeLiveAction({
        id: 'act_ok',
        tool_use_id: 'tu_ok',
        resolved_target: 'bash:go test ./pkg/tools/...',
        args_json: { command: 'go test ./pkg/tools/...', cwd: '/workspace/demo' },
        result_content: [
          'status: exited',
          'target: bash:go test ./pkg/tools/...',
          'exit_code: 0',
          'duration_ms: 420',
          'cwd: /workspace/demo',
          'total_bytes: 120000',
          'truncated: true',
          'blob_action_id: act_ok',
          'hint: Output was truncated. Use read with path="blob://act_ok" to inspect the full output.',
          '---',
          'ok  \tgithub.com/wax0629/eri/pkg/tools\t0.420s\n',
        ].join('\n'),
        result_metadata: {
          target: 'bash:go test ./pkg/tools/...',
          status: 'exited',
          backgrounded: 'false',
          daemon: 'false',
          exit_code: '0',
          duration_ms: '420',
          cwd: '/workspace/demo',
          total_bytes: '120000',
          truncated: 'true',
          blob_action_id: 'act_ok',
        },
      }),
    ];

    const adapted = buildDialogueMessages('ses_exec', messages, actions, [], {}, []);
    const item = adapted[0]?.actions?.[0];
    expect(item?.execMeta).toMatchObject({
      tool: 'bash',
      command: 'go test ./pkg/tools/...',
      status: 'exited',
      exitCode: 0,
      backgrounded: false,
      daemon: false,
      cwd: '/workspace/demo',
      durationMs: 420,
      totalBytes: 120000,
      truncated: true,
      blobRef: 'blob://act_ok',
      output: 'ok  \tgithub.com/wax0629/eri/pkg/tools\t0.420s\n',
    });
  });

  it('parses task list/status/output/input/stop structured outputs cleanly', () => {
    const msg: DTO.Message = {
      id: 'msg_task',
      session_id: 'ses_exec',
      seq: 2,
      run_id: 'run_1',
      step_no: 2,
      role: 'assistant',
      content: [
        {
          type: 'tool_use',
          tool_use_id: 'tu_list',
          tool_name: 'task',
          tool_input: { action: 'list' },
        },
        {
          type: 'tool_use',
          tool_use_id: 'tu_out',
          tool_name: 'task',
          tool_input: { action: 'output', task_id: 'tsk_42', offset: 0 },
        },
      ],
      usage: null,
      cost: { status: 'unknown', cost_usd: null },
      metadata: {},
      created_at: '2026-12-17T10:01:00Z',
    };

    const actions: DTO.Action[] = [
      makeLiveAction({
        id: 'act_list',
        message_id: 'msg_task',
        step_no: 2,
        action_index: 0,
        tool_use_id: 'tu_list',
        tool_name: 'task',
        resolved_target: 'task:list',
        args_json: { action: 'list' },
        side_effect: false,
        result_content: [
          'action: list',
          'target: task:list',
          'count: 0',
          'include_finished: false',
          '(no running tasks; pass include_finished=true to include completed tasks)',
        ].join('\n'),
        result_metadata: {
          action: 'list',
          target: 'task:list',
          count: '0',
          include_finished: 'false',
        },
      }),
      makeLiveAction({
        id: 'act_out',
        message_id: 'msg_task',
        step_no: 2,
        action_index: 1,
        tool_use_id: 'tu_out',
        tool_name: 'task',
        resolved_target: 'task:tsk_42:output',
        args_json: { action: 'output', task_id: 'tsk_42', offset: 0 },
        side_effect: false,
        result_content: [
          'action: output',
          'target: task:tsk_42:output',
          'task_id: tsk_42',
          'status: running',
          'bytes: 0-12 / 12 (running; pass offset=12 to read new output)',
          '---',
          'server boot\n',
        ].join('\n'),
        result_metadata: {
          action: 'output',
          target: 'task:tsk_42:output',
          task_id: 'tsk_42',
          status: 'running',
          offset: '0',
          next_offset: '12',
          total_bytes: '12',
          eof: 'false',
          truncated: 'false',
        },
      }),
    ];

    const adapted = buildDialogueMessages('ses_exec', [msg], actions, [], {}, []);
    const [listItem, outItem] = adapted[0]?.actions ?? [];
    expect(listItem?.execMeta).toMatchObject({
      tool: 'task',
      taskAction: 'list',
      taskCount: 0,
      includeFinished: false,
      output: '(no running tasks; pass include_finished=true to include completed tasks)',
    });
    expect(outItem?.execMeta).toMatchObject({
      tool: 'task',
      taskAction: 'output',
      taskId: 'tsk_42',
      status: 'running',
      outputOffset: 0,
      nextOffset: 12,
      totalBytes: 12,
      eof: false,
      truncated: false,
      output: 'server boot\n',
    });
  });
});

describe('ExecActionCard DOM rendering and online background task controls', () => {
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
    vi.unstubAllGlobals();
  });

  function renderCard(action: ActionItem) {
    act(() => {
      root.render(<ExecActionCard action={action} theme="light" />);
    });
  }

  it('distinguishes all 5 exec statuses and keeps output collapsed by default until expanded', () => {
    const cases: Array<{
      name: string;
      action: ActionItem;
      expectedStatus: string;
      expectedLabel: string;
    }> = [
      {
        name: 'running foreground',
        action: {
          id: 'act_run',
          toolName: 'bash',
          category: 'side_effect',
          state: 'running',
          title: 'bash · npm test',
          argsSummary: 'npm test',
          argsJson: { command: 'npm test' },
          execMeta: { tool: 'bash', command: 'npm test' },
        },
        expectedStatus: 'running',
        expectedLabel: '运行中',
      },
      {
        name: 'exited 0',
        action: {
          id: 'act_ok',
          toolName: 'bash',
          category: 'side_effect',
          state: 'ACCEPTED',
          title: 'bash · go test ./...',
          argsSummary: 'go test ./...',
          argsJson: { command: 'go test ./...' },
          execMeta: {
            tool: 'bash',
            command: 'go test ./...',
            status: 'exited',
            exitCode: 0,
            durationMs: 320,
            cwd: '/workspace/very/long/path/that/must/not/mid-word-break/demo',
            output: 'PASS\nok  \tdemo\t0.320s\n',
            truncated: true,
            blobRef: 'blob://act_ok',
          },
        },
        expectedStatus: 'exited',
        expectedLabel: '已结束 · 退出码 0',
      },
      {
        name: 'non-zero failed',
        action: {
          id: 'act_fail',
          toolName: 'bash',
          category: 'side_effect',
          state: 'ACCEPTED',
          isError: true,
          title: 'bash · exit 2',
          argsSummary: 'exit 2',
          argsJson: { command: 'exit 2' },
          execMeta: {
            tool: 'bash',
            command: 'exit 2',
            status: 'failed',
            exitCode: 2,
            output: 'fatal: build failed\n',
          },
        },
        expectedStatus: 'failed',
        expectedLabel: '退出码 2',
      },
      {
        name: 'stopped',
        action: {
          id: 'act_stop',
          toolName: 'bash',
          category: 'side_effect',
          state: 'ACCEPTED',
          isError: true,
          title: 'bash · sleep 60',
          argsSummary: 'sleep 60',
          argsJson: { command: 'sleep 60' },
          execMeta: {
            tool: 'bash',
            command: 'sleep 60',
            status: 'stopped',
            output: '',
          },
        },
        expectedStatus: 'stopped',
        expectedLabel: '已停止',
      },
      {
        name: 'daemon ready',
        action: {
          id: 'act_daemon',
          toolName: 'bash',
          category: 'side_effect',
          state: 'ACCEPTED',
          title: 'bash · npm run dev',
          argsSummary: 'npm run dev',
          argsJson: { command: 'npm run dev', daemon: true },
          execMeta: {
            tool: 'bash',
            command: 'npm run dev',
            taskId: 'tsk_daemon_1',
            status: 'running',
            daemon: true,
            backgrounded: true,
            nextOffset: 16,
            output: 'Listening :5173\n',
          },
        },
        expectedStatus: 'daemon_ready',
        expectedLabel: '后台服务就绪',
      },
    ];

    for (const tc of cases) {
      renderCard(tc.action);
      const card = container.querySelector('[data-testid="exec-action-card"]');
      expect(card?.getAttribute('data-exec-status')).toBe(tc.expectedStatus);
      expect(
        container.querySelector('[data-testid="exec-status-label"]')?.textContent
      ).toContain(tc.expectedLabel);
      // Collapsed by default
      expect(container.querySelector('[data-testid="exec-action-details"]')).toBeNull();
    }

    // Expand short exited card: should NOT duplicate short single-line command, and should hide one-shot task ID
    renderCard({
      ...cases[1].action,
      execMeta: {
        ...cases[1].action.execMeta!,
        taskId: 'tsk_oneshot_hidden',
      },
    });
    const toggleBtn = container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement;
    act(() => {
      toggleBtn.click();
    });
    expect(container.querySelector('[data-testid="exec-action-details"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="exec-command-line"]')).toBeNull();
    expect(container.textContent).not.toContain('tsk_oneshot_hidden');
    const pre = container.querySelector('[data-testid="exec-output-pre"]');
    expect(pre?.className).toContain('max-h-64');
    expect(pre?.className).toContain('overflow-x-auto');
    expect(pre?.className).toContain('overflow-y-auto');
    expect(pre?.textContent).toContain('PASS');
    const hint = container.querySelector('[data-testid="exec-truncation-hint"]');
    expect(hint?.textContent).toContain('blob://act_ok');
    expect(container.textContent).not.toContain('`blob://act_ok`');

    // Long compound command renders single-line horizontally scrollable full command strip + compact scratch cwd
    renderCard({
      ...cases[1].action,
      id: 'act_long_cmd',
      execMeta: {
        ...cases[1].action.execMeta!,
        command:
          'pwd; echo "---"; ls -a | head -30; echo "--- git ---"; git -C . log --oneline -3 2>/dev/null',
        cwd: '/Users/apple/Projects/repo/.runtime/dev/scratch/ses_6b1f5814fa7ddd85d103540e',
      },
    });
    const cmdLine = container.querySelector('[data-testid="exec-command-line"]');
    expect(cmdLine?.className).toContain('overflow-x-auto');
    expect(cmdLine?.className).toContain('whitespace-nowrap');
    expect(cmdLine?.textContent).toContain('git -C . log --oneline -3');
    const cwdLine = container.querySelector('[data-testid="exec-cwd-line"]');
    expect(cwdLine?.textContent).toContain('草稿目录');
    expect(cwdLine?.getAttribute('title')).toContain('ses_6b1f5814fa7ddd85d103540e');
  });

  it('renders consecutive task actions as dedicated ExecActionCards without collapsing into ReadOnlyActionGroup', () => {
    const actions: ActionItem[] = [
      {
        id: 'act_t1',
        toolName: 'task',
        category: 'read_only',
        state: 'ACCEPTED',
        title: 'task · task:list',
        argsSummary: 'task:list',
        argsJson: { action: 'list' },
        execMeta: {
          tool: 'task',
          taskAction: 'list',
          taskCount: 1,
          output: '- task_id=tsk_9 status=running daemon=true command="vite"\n',
        },
      },
      {
        id: 'act_t2',
        toolName: 'task',
        category: 'read_only',
        state: 'ACCEPTED',
        title: 'task · task:tsk_9:status',
        argsSummary: 'task:tsk_9:status',
        argsJson: { action: 'status', task_id: 'tsk_9' },
        execMeta: {
          tool: 'task',
          taskAction: 'status',
          taskId: 'tsk_9',
          status: 'running',
          daemon: true,
          command: 'vite',
        },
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

    const cards = container.querySelectorAll('[data-testid="exec-action-card"]');
    expect(cards.length).toBe(2);
    expect(cards[0].textContent).toContain('查看后台任务');
    expect(cards[0].textContent).toContain('共 1 个任务');
    expect(cards[1].textContent).toContain('查询任务状态');
    expect(cards[1].getAttribute('data-exec-status')).toBe('daemon_ready');
    expect(cards[1].textContent).toContain('刷新输出');
    expect(cards[1].textContent).toContain('停止任务');
  });

  it('appends incremental output on "刷新输出" and updates status on "停止任务"', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse(
          {
            task_id: 'tsk_bg_1',
            status: 'running',
            output: 'step 2: compiling\n',
            offset: 16,
            next_offset: 34,
            total_bytes: 34,
            eof: false,
            truncated: false,
          },
          200,
          1
        )
      )
      .mockResolvedValueOnce(
        jsonResponse(
          {
            task_id: 'tsk_bg_1',
            status: 'running',
            output: 'step 3: ready\n',
            offset: 34,
            next_offset: 48,
            total_bytes: 48,
            eof: false,
            truncated: false,
          },
          200,
          2
        )
      )
      .mockResolvedValueOnce(
        jsonResponse(
          {
            task_id: 'tsk_bg_1',
            kind: 'bash',
            session_id: 'ses_exec',
            command: 'go test -v ./...',
            cwd: '/workspace/demo',
            status: 'stopped',
            daemon: false,
            output_bytes: 48,
            duration_ms: 4200,
            started_at: '2026-12-17T10:00:00Z',
            finished_at: '2026-12-17T10:00:04Z',
          },
          200,
          3
        )
      );
    vi.stubGlobal('fetch', fetchMock);

    renderCard({
      id: 'act_bg',
      toolName: 'bash',
      category: 'side_effect',
      state: 'ACCEPTED',
      title: 'bash · go test -v ./...',
      argsSummary: 'go test -v ./...',
      argsJson: { command: 'go test -v ./...' },
      execMeta: {
        tool: 'bash',
        command: 'go test -v ./...',
        taskId: 'tsk_bg_1',
        status: 'running',
        backgrounded: true,
        daemon: false,
        nextOffset: 16,
        totalBytes: 16,
        output: 'step 1: started\n',
      },
    });

    const findButton = (label: string) =>
      Array.from(container.querySelectorAll('button')).find((b) =>
        b.textContent?.includes(label)
      ) as HTMLButtonElement | undefined;

    expect(findButton('刷新输出')).toBeTruthy();
    expect(findButton('停止任务')).toBeTruthy();

    // First refresh: offset=16 -> appends step 2 and auto-expands output
    await act(async () => {
      findButton('刷新输出')!.click();
    });
    expect(fetchMock).toHaveBeenNthCalledWith(
      1,
      '/api/tasks/tsk_bg_1/output?offset=16',
      expect.objectContaining({ method: 'GET' })
    );
    expect(container.querySelector('[data-testid="exec-output-pre"]')?.textContent).toBe(
      'step 1: started\nstep 2: compiling\n'
    );

    // Second refresh: offset=34 -> appends step 3
    await act(async () => {
      findButton('刷新输出')!.click();
    });
    expect(fetchMock).toHaveBeenNthCalledWith(
      2,
      '/api/tasks/tsk_bg_1/output?offset=34',
      expect.objectContaining({ method: 'GET' })
    );
    expect(container.querySelector('[data-testid="exec-output-pre"]')?.textContent).toBe(
      'step 1: started\nstep 2: compiling\nstep 3: ready\n'
    );

    // Stop task -> POST /api/tasks/tsk_bg_1/stop -> status becomes stopped and buttons hide
    await act(async () => {
      findButton('停止任务')!.click();
    });
    expect(fetchMock).toHaveBeenNthCalledWith(
      3,
      '/api/tasks/tsk_bg_1/stop',
      expect.objectContaining({ method: 'POST', body: '{}' })
    );

    const card = container.querySelector('[data-testid="exec-action-card"]');
    expect(card?.getAttribute('data-exec-status')).toBe('stopped');
    expect(
      container.querySelector('[data-testid="exec-status-label"]')?.textContent
    ).toBe('已停止');
    expect(findButton('停止任务')).toBeUndefined();
    expect(findButton('刷新输出')).toBeUndefined();
  });

  it('handles ring-buffer eviction gap, refresh transition to exited, and inline error feedback', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse(
          {
            task_id: 'tsk_evict',
            status: 'running',
            output: 'tail-chunk\n',
            offset: 2048,
            next_offset: 2059,
            total_bytes: 2059,
            eof: false,
            truncated: true,
          },
          200,
          1
        )
      )
      .mockResolvedValueOnce(
        jsonResponse(
          { error: { code: 'not_found', message: 'task expired' } },
          404,
          2
        )
      )
      .mockResolvedValueOnce(
        jsonResponse(
          {
            task_id: 'tsk_evict',
            status: 'exited',
            output: 'final-line\n',
            offset: 2059,
            next_offset: 2070,
            total_bytes: 2070,
            eof: true,
            truncated: false,
          },
          200,
          3
        )
      );
    vi.stubGlobal('fetch', fetchMock);

    renderCard({
      id: 'act_evict',
      toolName: 'task',
      category: 'read_only',
      state: 'ACCEPTED',
      title: 'task · task:tsk_evict:output',
      argsSummary: 'task:tsk_evict:output',
      argsJson: { action: 'output', task_id: 'tsk_evict' },
      execMeta: {
        tool: 'task',
        taskAction: 'output',
        taskId: 'tsk_evict',
        status: 'running',
        nextOffset: 100,
        output: 'early-chunk\n',
      },
    });

    const findButton = (label: string) =>
      Array.from(container.querySelectorAll('button')).find((b) =>
        b.textContent?.includes(label)
      ) as HTMLButtonElement | undefined;

    await act(async () => {
      findButton('刷新输出')!.click();
    });
    const preText = container.querySelector('[data-testid="exec-output-pre"]')?.textContent ?? '';
    expect(preText).toContain('early-chunk');
    expect(preText).toContain('1948 字节已从环形缓冲淘汰');
    expect(preText).toContain('tail-chunk');

    // Error on second refresh shows inline alert without losing output
    await act(async () => {
      findButton('刷新输出')!.click();
    });
    expect(container.querySelector('[data-testid="exec-control-error"]')?.textContent).toContain(
      '未找到该后台任务'
    );

    // Third refresh succeeds and transitions to exited
    await act(async () => {
      findButton('刷新输出')!.click();
    });
    expect(container.querySelector('[data-testid="exec-control-error"]')).toBeNull();
    expect(
      container.querySelector('[data-testid="exec-action-card"]')?.getAttribute('data-exec-status')
    ).toBe('exited');
    expect(container.querySelector('[data-testid="exec-output-pre"]')?.textContent).toContain(
      'final-line'
    );
    expect(findButton('停止任务')).toBeUndefined();
  });

  it('never sends POST /stop when unmounting an active background or daemon task card', () => {
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    renderCard({
      id: 'act_daemon_live',
      toolName: 'bash',
      category: 'side_effect',
      state: 'ACCEPTED',
      title: 'bash · python3 -m http.server 8000',
      argsSummary: 'python3 -m http.server 8000',
      argsJson: { command: 'python3 -m http.server 8000', daemon: true },
      execMeta: {
        tool: 'bash',
        command: 'python3 -m http.server 8000',
        taskId: 'tsk_daemon_live',
        status: 'running',
        daemon: true,
        backgrounded: true,
        output: 'Serving HTTP on 0.0.0.0 port 8000\n',
        nextOffset: 34,
      },
    });

    expect(
      container.querySelector('[data-testid="exec-action-card"]')?.getAttribute('data-exec-status')
    ).toBe('daemon_ready');

    // Unmount simulates closing tab or switching session — must NEVER stop backend task
    act(() => {
      root.unmount();
    });

    expect(fetchMock).not.toHaveBeenCalled();

    // Recreate root for afterEach cleanup symmetry
    root = createRoot(container);
  });

  it('preserves UNKNOWN and BLOCKED bash handling via GenericActionCard fallback', () => {
    const actions: ActionItem[] = [
      {
        id: 'act_unknown_bash',
        toolName: 'bash',
        category: 'side_effect',
        state: 'UNKNOWN',
        title: 'bash · rm -rf build',
        targetPath: 'rm -rf build',
        argsSummary: 'rm -rf build',
        argsJson: { command: 'rm -rf build' },
        recoveryHint: '中断待核对',
      },
      {
        id: 'act_blocked_bash',
        toolName: 'bash',
        category: 'side_effect',
        state: 'BLOCKED',
        title: 'bash · curl http://evil',
        targetPath: 'curl http://evil',
        argsSummary: 'curl http://evil',
        argsJson: { command: 'curl http://evil' },
        policyReason: '策略禁止网络命令',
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

    expect(container.querySelector('[data-testid="exec-action-card"]')).toBeNull();
    expect(container.querySelector('[data-action-state="UNKNOWN"]')).not.toBeNull();
    expect(container.querySelector('[data-action-state="BLOCKED"]')).not.toBeNull();
  });
});
