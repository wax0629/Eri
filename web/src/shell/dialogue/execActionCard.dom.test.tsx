// @vitest-environment happy-dom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type * as DTO from '../../api/types';
import type { ActionItem, Session } from '../../types/eri';
import { buildDialogueMessages, type DialogueMessageCache } from '../workbench/adapters';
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
      output: '(no running tasks; pass include_finished=true to include completed tasks)',
    });
    expect(outItem?.execMeta).toMatchObject({
      tool: 'task',
      taskAction: 'output',
      taskId: 'tsk_42',
      status: 'running',
      nextOffset: 12,
      totalBytes: 12,
      eof: false,
      truncated: false,
      output: 'server boot\n',
    });
  });

  it('falls back to prefix header parsing when body without top separator contains ---', () => {
    const msg = makeAssistantMessage('msg_hdr', 'tu_hdr', 'task', { action: 'list' });
    const actions: DTO.Action[] = [
      makeLiveAction({
        id: 'act_hdr',
        message_id: 'msg_hdr',
        tool_use_id: 'tu_hdr',
        tool_name: 'task',
        resolved_target: 'task:list',
        args_json: { action: 'list' },
        side_effect: false,
        result_content: [
          'action: list',
          'target: task:list',
          'count: 1',
          '- task_id=tsk_md status=running command="cat <<EOF',
          '---',
          'title: demo',
          'EOF"',
        ].join('\n'),
        result_metadata: {},
      }),
    ];

    const adapted = buildDialogueMessages('ses_exec', [msg], actions, [], {}, []);
    const item = adapted[0]?.actions?.[0];
    expect(item?.execMeta).toMatchObject({
      tool: 'task',
      taskAction: 'list',
      taskCount: 1,
    });
    expect(item?.execMeta?.output).not.toContain('action: list');
    expect(item?.execMeta?.output).toContain('task_id=tsk_md');
  });

  it('converges earlier running bash cards when a later task step observes terminal status (with cache)', () => {
    const cache: DialogueMessageCache = new Map();
    const step1Msg = makeAssistantMessage('msg_step1', 'tu_bash', 'bash', {
      command: 'go test -v ./...',
    });
    const step1Action = makeLiveAction({
      id: 'act_step1',
      message_id: 'msg_step1',
      step_no: 1,
      tool_use_id: 'tu_bash',
      tool_name: 'bash',
      resolved_target: 'bash:go test -v ./...',
      args_json: { command: 'go test -v ./...' },
      result_content: [
        'status: running',
        'backgrounded: true',
        'task_id: tsk_42',
        'daemon: false',
        'next_offset: 12',
        'total_bytes: 12',
        '---',
        'running...\n',
      ].join('\n'),
      result_metadata: {
        status: 'running',
        backgrounded: 'true',
        task_id: 'tsk_42',
        daemon: 'false',
        next_offset: '12',
        total_bytes: '12',
      },
    });

    const firstPass = buildDialogueMessages('ses_exec', [step1Msg], [step1Action], [], {}, [], cache);
    expect(firstPass[0]?.actions?.[0]?.execMeta?.status).toBe('running');

    const step2Msg: DTO.Message = {
      ...makeAssistantMessage('msg_step2', 'tu_task', 'task', {
        action: 'status',
        task_id: 'tsk_42',
      }),
      seq: 2,
      step_no: 2,
    };
    const step2Action = makeLiveAction({
      id: 'act_step2',
      message_id: 'msg_step2',
      step_no: 2,
      tool_use_id: 'tu_task',
      tool_name: 'task',
      resolved_target: 'task:tsk_42:status',
      args_json: { action: 'status', task_id: 'tsk_42' },
      side_effect: false,
      result_content: [
        'action: status',
        'target: task:tsk_42:status',
        'task_id: tsk_42',
        'status: failed',
        'exit_code: 1',
        'duration_ms: 4200',
        'output_bytes: 64',
        'error: exit status 1',
      ].join('\n'),
      result_metadata: {
        action: 'status',
        task_id: 'tsk_42',
        status: 'failed',
        exit_code: '1',
        duration_ms: '4200',
        output_bytes: '64',
        error: 'exit status 1',
      },
    });

    const secondPass = buildDialogueMessages(
      'ses_exec',
      [step1Msg, step2Msg],
      [step1Action, step2Action],
      [],
      {},
      [],
      cache
    );
    const convergedStep1 = secondPass[0]?.actions?.[0];
    expect(convergedStep1?.execMeta).toMatchObject({
      taskId: 'tsk_42',
      status: 'failed',
      exitCode: 1,
      durationMs: 4200,
      totalBytes: 64,
      errorMessage: 'exit status 1',
    });

    // Repeated call with same terminal observation preserves object identity for memoized rendering
    const thirdPass = buildDialogueMessages(
      'ses_exec',
      [step1Msg, step2Msg],
      [step1Action, step2Action],
      [],
      {},
      [],
      cache
    );
    expect(thirdPass[0]).toBe(secondPass[0]);

    // Rendered converged card no longer spins or exposes "停止任务"
    const host = document.createElement('div');
    document.body.appendChild(host);
    const testRoot = createRoot(host);
    try {
      act(() => {
        testRoot.render(<ExecActionCard action={convergedStep1!} theme="light" />);
      });
      const card = host.querySelector('[data-testid="exec-action-card"]');
      expect(card?.getAttribute('data-exec-status')).toBe('failed');
      expect(host.querySelector('[data-testid="exec-status-label"]')?.textContent).toContain(
        '退出码 1'
      );
      expect(host.textContent).not.toContain('停止任务');
    } finally {
      act(() => {
        testRoot.unmount();
      });
      host.remove();
    }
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
      root.render(<ExecActionCard key={action.id} action={action} theme="light" />);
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
        expectedLabel: '正在运行',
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
        expectedLabel: '已在 320ms 内运行',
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

    // Expand exited card: shows single terminal box with cwd $ command, hides one-shot task ID, no duplicate command in trigger row
    renderCard({
      ...cases[1].action,
      execMeta: {
        ...cases[1].action.execMeta!,
        command:
          'pwd; echo "---"; ls -a | head -30; echo "--- git ---"; git -C . log --oneline -3 2>/dev/null',
        cwd: '/Users/apple/Projects/repo/.runtime/dev/scratch/ses_6b1f5814fa7ddd85d103540e',
        taskId: 'tsk_oneshot_hidden',
      },
    });
    const toggleBtn = container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement;
    act(() => {
      toggleBtn.click();
    });
    expect(container.querySelector('[data-testid="exec-action-details"]')).not.toBeNull();
    // Trigger row hides the command preview while expanded so command is never duplicated
    expect(toggleBtn.textContent).not.toContain('git -C . log');
    expect(container.textContent).not.toContain('tsk_oneshot_hidden');
    const cmdLine = container.querySelector('[data-testid="exec-command-line"]');
    expect(cmdLine?.className).toContain('overflow-x-auto');
    expect(cmdLine?.className).toContain('whitespace-nowrap');
    expect(cmdLine?.textContent).toContain('git -C . log --oneline -3');
    const cwdLine = container.querySelector('[data-testid="exec-cwd-line"]');
    expect(cwdLine?.textContent).toContain('草稿目录');
    expect(cwdLine?.getAttribute('title')).toContain('ses_6b1f5814fa7ddd85d103540e');
    const pre = container.querySelector('[data-testid="exec-output-pre"]');
    expect(pre?.className).toContain('max-h-64');
    expect(pre?.className).toContain('overflow-x-auto');
    expect(pre?.className).toContain('overflow-y-auto');
    expect(pre?.textContent).toContain('PASS');
    const hint = container.querySelector('[data-testid="exec-truncation-hint"]');
    expect(hint?.textContent).toContain('blob://act_ok');
    expect(container.textContent).not.toContain('`blob://act_ok`');
    expect(container.querySelector('[data-testid="exec-action-details"]')?.textContent).toContain(
      '已结束 · 退出码 0'
    );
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
    ).toContain('已停止');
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
      )
      .mockResolvedValueOnce(
        jsonResponse(
          {
            task_id: 'tsk_evict',
            kind: 'bash',
            session_id: 'ses_exec',
            command: 'demo',
            cwd: '/workspace/demo',
            status: 'exited',
            exit_code: 0,
            daemon: false,
            output_bytes: 2070,
            duration_ms: 1500,
            started_at: '2026-12-17T10:00:00Z',
            finished_at: '2026-12-17T10:00:01Z',
          },
          200,
          4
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

  it('auto-expands alert on collapsed stop failure and keeps unread tail refreshable after stop', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse(
          { error: { code: 'runtime_closed', message: 'runtime shutting down' } },
          503,
          1
        )
      )
      .mockResolvedValueOnce(
        jsonResponse(
          {
            task_id: 'tsk_bg',
            kind: 'bash',
            session_id: 'ses_exec',
            command: 'long-runner',
            cwd: '/workspace/demo',
            status: 'stopped',
            daemon: false,
            output_bytes: 40,
            duration_ms: 2100,
            started_at: '2026-12-17T10:00:00Z',
            finished_at: '2026-12-17T10:00:02Z',
          },
          200,
          2
        )
      )
      .mockResolvedValueOnce(
        jsonResponse(
          {
            task_id: 'tsk_bg',
            status: 'stopped',
            output: 'graceful shutdown\n',
            offset: 16,
            next_offset: 40,
            total_bytes: 40,
            eof: true,
            truncated: false,
          },
          200,
          3
        )
      )
      .mockResolvedValueOnce(
        jsonResponse(
          {
            task_id: 'tsk_bg',
            kind: 'bash',
            session_id: 'ses_exec',
            command: 'long-runner',
            cwd: '/workspace/demo',
            status: 'stopped',
            daemon: false,
            output_bytes: 40,
            duration_ms: 2100,
            started_at: '2026-12-17T10:00:00Z',
            finished_at: '2026-12-17T10:00:02Z',
          },
          200,
          4
        )
      );
    vi.stubGlobal('fetch', fetchMock);

    renderCard({
      id: 'act_stop_tail',
      toolName: 'bash',
      category: 'side_effect',
      state: 'ACCEPTED',
      title: 'bash · long-runner',
      argsSummary: 'long-runner',
      argsJson: { command: 'long-runner' },
      execMeta: {
        tool: 'bash',
        command: 'long-runner',
        taskId: 'tsk_bg',
        status: 'running',
        backgrounded: true,
        nextOffset: 16,
        totalBytes: 16,
        truncated: false,
        output: 'boot\n',
      },
    });

    const findButton = (label: string) =>
      Array.from(container.querySelectorAll('button')).find((b) =>
        b.textContent?.includes(label)
      ) as HTMLButtonElement | undefined;

    // Collapsed by default
    expect(container.querySelector('[data-testid="exec-action-details"]')).toBeNull();

    // 1st click on "停止任务" fails -> card auto-expands and shows inline error alert
    await act(async () => {
      findButton('停止任务')!.click();
    });
    expect(container.querySelector('[data-testid="exec-action-details"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="exec-control-error"]')?.textContent).toContain(
      'Runtime'
    );

    // 2nd click on "停止任务" succeeds with unread bytes (16 < 40) -> hides stop, keeps refresh
    await act(async () => {
      findButton('停止任务')!.click();
    });
    expect(container.querySelector('[data-testid="exec-control-error"]')).toBeNull();
    expect(
      container.querySelector('[data-testid="exec-action-card"]')?.getAttribute('data-exec-status')
    ).toBe('stopped');
    expect(findButton('停止任务')).toBeUndefined();
    expect(findButton('刷新输出')).toBeTruthy();

    // Click "刷新输出" pulls remaining tail -> appends output and hides refresh at EOF
    await act(async () => {
      findButton('刷新输出')!.click();
    });
    expect(container.querySelector('[data-testid="exec-output-pre"]')?.textContent).toBe(
      'boot\ngraceful shutdown\n'
    );
    expect(findButton('刷新输出')).toBeUndefined();

    // Finished task(status) card with unread output_bytes guides refresh instead of claiming empty output
    renderCard({
      id: 'act_status_unread',
      toolName: 'task',
      category: 'read_only',
      state: 'ACCEPTED',
      title: 'task · task:tsk_done:status',
      argsSummary: 'task:tsk_done:status',
      argsJson: { action: 'status', task_id: 'tsk_done' },
      execMeta: {
        tool: 'task',
        taskAction: 'status',
        taskId: 'tsk_done',
        status: 'exited',
        exitCode: 0,
        totalBytes: 500,
      },
    });
    expect(findButton('刷新输出')).toBeTruthy();
    const expandBtn = container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement;
    act(() => {
      expandBtn.click();
    });
    expect(container.querySelector('[data-testid="exec-empty-output"]')?.textContent).toContain(
      '500 B'
    );
    expect(container.querySelector('[data-testid="exec-empty-output"]')?.textContent).not.toContain(
      '无标准输出'
    );
  });

  it('backfills non-zero exit code, duration, and inline error on refresh and avoids false exit code 0 during SSE', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse(
          {
            task_id: 'tsk_fail',
            status: 'failed',
            output: 'FAIL\n',
            offset: 0,
            next_offset: 5,
            total_bytes: 5,
            eof: true,
            truncated: false,
          },
          200,
          1
        )
      )
      .mockResolvedValueOnce(
        jsonResponse(
          {
            task_id: 'tsk_fail',
            kind: 'bash',
            session_id: 'ses_exec',
            command: 'make check',
            cwd: '/workspace/demo',
            status: 'failed',
            exit_code: 2,
            daemon: false,
            output_bytes: 5,
            duration_ms: 3800,
            error: 'command exited with status 2',
            started_at: '2026-12-17T10:00:00Z',
            finished_at: '2026-12-17T10:00:03Z',
          },
          200,
          2
        )
      );
    vi.stubGlobal('fetch', fetchMock);

    renderCard({
      id: 'act_bg_fail',
      toolName: 'bash',
      category: 'side_effect',
      state: 'ACCEPTED',
      title: 'bash · make check',
      argsSummary: 'make check',
      argsJson: { command: 'make check' },
      execMeta: {
        tool: 'bash',
        command: 'make check',
        taskId: 'tsk_fail',
        status: 'running',
        backgrounded: true,
        nextOffset: 0,
      },
    });

    const refreshBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('刷新输出')
    ) as HTMLButtonElement;

    await act(async () => {
      refreshBtn.click();
    });

    expect(fetchMock).toHaveBeenNthCalledWith(
      1,
      '/api/tasks/tsk_fail/output?offset=0',
      expect.objectContaining({ method: 'GET' })
    );
    expect(fetchMock).toHaveBeenNthCalledWith(
      2,
      '/api/tasks/tsk_fail',
      expect.objectContaining({ method: 'GET' })
    );
    expect(
      container.querySelector('[data-testid="exec-action-card"]')?.getAttribute('data-exec-status')
    ).toBe('failed');
    expect(container.querySelector('[data-testid="exec-status-label"]')?.textContent).toContain(
      '退出码 2'
    );
    expect(container.querySelector('[data-testid="exec-action-details"]')?.textContent).toContain(
      '3.8s'
    );
    expect(container.querySelector('[data-testid="exec-output-pre"]')?.textContent).toBe('FAIL\n');
    expect(container.querySelector('[data-testid="exec-error-message"]')?.textContent).toContain(
      'command exited with status 2'
    );

    // Mid-step SSE bash action (ACCEPTED without tool_result status/exitCode) must not falsely claim exit code 0
    renderCard({
      id: 'act_sse_pending_result',
      toolName: 'bash',
      category: 'side_effect',
      state: 'ACCEPTED',
      title: 'bash · ls',
      argsSummary: 'ls',
      argsJson: { command: 'ls' },
      execMeta: {
        tool: 'bash',
        command: 'ls',
      },
    });
    const expandBtn = container.querySelector('button[aria-expanded="false"]') as HTMLButtonElement;
    act(() => {
      expandBtn.click();
    });
    const detailsText = container.querySelector('[data-testid="exec-action-details"]')?.textContent ?? '';
    expect(detailsText).toContain('已结束');
    expect(detailsText).not.toContain('退出码 0');
  });
});
