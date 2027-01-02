import type * as DTO from '../../api/types';
import type {
  ActionDiff,
  ActionItem,
  ActionState,
  ExecActionMeta,
  ExecTaskOperation,
  ExecTaskStatus,
  ReadActionMeta,
} from '../../types/eri';
import { formatShortTimestamp, type LiveAction } from './liveAdapters';
import {
  buildWebReadMeta,
  buildWebSearchMeta,
  isWebReadToolCall,
  type ParsedToolOutput,
} from './webActionAdapter';

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function parseArgsJson(
  toolInput: unknown,
  argumentsDelta?: string
): Record<string, unknown> {
  if (isPlainRecord(toolInput)) return toolInput;
  if (argumentsDelta) {
    try {
      const parsed = JSON.parse(argumentsDelta);
      if (isPlainRecord(parsed)) return parsed;
    } catch {
      return { raw: argumentsDelta };
    }
  }
  return {};
}

function parseExecTaskStatus(value?: string): ExecTaskStatus | undefined {
  switch (value) {
    case 'running':
    case 'exited':
    case 'failed':
    case 'stopped':
    case 'timed_out':
      return value;
    default:
      return undefined;
  }
}

function parseExecTaskOperation(value: unknown): ExecTaskOperation | undefined {
  switch (value) {
    case 'list':
    case 'status':
    case 'output':
    case 'input':
    case 'stop':
      return value;
    default:
      return undefined;
  }
}

function extractTargetFromArgs(args: Record<string, unknown>): string | undefined {
  for (const key of ['path', 'file_path', 'target', 'command', 'cmd', 'query', 'pattern', 'url']) {
    const val = args[key];
    if (typeof val === 'string' && val.trim()) return val.trim();
  }
  const taskAction = parseExecTaskOperation(args.action);
  if (taskAction) {
    const taskId = typeof args.task_id === 'string' ? args.task_id.trim() : '';
    return taskId ? `task:${taskId}:${taskAction}` : `task:${taskAction}`;
  }
  return undefined;
}

function summarizeArgs(args: Record<string, unknown>, fallbackTarget?: string): string {
  if (fallbackTarget) return fallbackTarget;
  const entries = Object.entries(args);
  if (entries.length === 0) return '';
  const summary = entries
    .slice(0, 2)
    .map(([k, v]) => `${k}=${typeof v === 'string' ? v : JSON.stringify(v)}`)
    .join(', ');
  return summary.length > 140 ? `${summary.slice(0, 140)}…` : summary;
}

function formatActionTitle(toolName: string, target?: string): string {
  if (!target) return toolName;
  const compact = target.length > 64 ? `${target.slice(0, 64)}…` : target;
  return `${toolName} · ${compact}`;
}

function computeDurationMs(startedAt?: string | null, finishedAt?: string | null): number | undefined {
  if (!startedAt || !finishedAt) return undefined;
  const start = Date.parse(startedAt);
  const end = Date.parse(finishedAt);
  if (!Number.isFinite(start) || !Number.isFinite(end)) return undefined;
  return Math.max(0, end - start);
}

export function stripWorkspaceTargetPrefix(raw?: string): string {
  if (!raw) return '';
  if (raw.startsWith('workspace:')) {
    return raw.slice('workspace:'.length);
  }
  if (raw.startsWith('file:///')) {
    const rest = raw.slice('file://'.length);
    return /^\/[A-Za-z]:\//.test(rest) ? rest.slice(1) : rest;
  }
  if (raw.startsWith('file:')) {
    const rest = raw.slice('file:'.length);
    if (
      rest.startsWith('/') ||
      rest === '~' ||
      rest.startsWith('~/') ||
      /^[A-Za-z]:[\\/]/.test(rest)
    ) {
      return rest;
    }
  }
  return raw;
}

function countTextLines(text: string): number {
  if (!text) return 0;
  const normalized = text.endsWith('\n') ? text.slice(0, -1) : text;
  if (!normalized) return 0;
  return normalized.split('\n').length;
}

function inferLanguageFromPath(filePath: string): string {
  const dot = filePath.lastIndexOf('.');
  if (dot < 0 || dot === filePath.length - 1) return 'text';
  const ext = filePath.slice(dot + 1).toLowerCase();
  const map: Record<string, string> = {
    ts: 'typescript',
    tsx: 'tsx',
    js: 'javascript',
    jsx: 'jsx',
    go: 'go',
    py: 'python',
    rs: 'rust',
    md: 'markdown',
    json: 'json',
    yaml: 'yaml',
    yml: 'yaml',
    css: 'css',
    html: 'html',
    sh: 'bash',
    sql: 'sql',
  };
  return map[ext] ?? ext;
}

function parseToolOutputBlock(raw?: string): ParsedToolOutput {
  if (!raw) return { headers: {}, body: '', hasSeparator: false };
  const normalized = raw.replace(/\r\n/g, '\n');
  let headerSection = normalized;
  let body = '';
  let hasSeparator = false;

  const sepIdx = normalized.indexOf('\n---\n');
  if (sepIdx >= 0) {
    headerSection = normalized.slice(0, sepIdx);
    body = normalized.slice(sepIdx + 5);
    hasSeparator = true;
  } else if (normalized.endsWith('\n---')) {
    headerSection = normalized.slice(0, -4);
    body = '';
    hasSeparator = true;
  }

  const lines = headerSection.split('\n');
  if (lines.length === 0 || !/^[a-z_]+:\s*/.test(lines[0])) {
    return { headers: {}, body: raw, hasSeparator: false };
  }

  const headers: Record<string, string> = {};
  for (const line of lines) {
    const match = /^([a-z_]+):\s*(.*)$/.exec(line);
    if (!match) return { headers: {}, body: raw, hasSeparator: false };
    headers[match[1]] = match[2].trim();
  }
  return { headers, body, hasSeparator };
}

function parseOptionalInt(value?: string): number | undefined {
  if (!value) return undefined;
  const n = Number.parseInt(value, 10);
  return Number.isFinite(n) ? n : undefined;
}

function parseOptionalBool(value?: string): boolean | undefined {
  if (value === 'true') return true;
  if (value === 'false') return false;
  return undefined;
}

function stripBashTargetPrefix(raw?: string): { command: string; daemon: boolean } {
  if (!raw) return { command: '', daemon: false };
  if (raw.startsWith('bash:daemon:')) {
    return { command: raw.slice('bash:daemon:'.length), daemon: true };
  }
  if (raw.startsWith('bash:')) {
    return { command: raw.slice('bash:'.length), daemon: false };
  }
  return { command: raw, daemon: false };
}

function parseTaskTargetString(raw?: string): {
  taskAction?: ExecTaskOperation;
  taskId?: string;
} {
  if (!raw || !raw.startsWith('task:')) return {};
  const rest = raw.slice('task:'.length);
  if (rest === 'list') {
    return { taskAction: 'list' };
  }
  const lastColon = rest.lastIndexOf(':');
  if (lastColon <= 0) {
    const op = parseExecTaskOperation(rest);
    return op ? { taskAction: op } : {};
  }
  const taskId = rest.slice(0, lastColon).trim();
  const taskAction = parseExecTaskOperation(rest.slice(lastColon + 1).trim());
  return {
    taskId: taskId || undefined,
    taskAction,
  };
}

function parseExecOutputBlock(raw?: string): ParsedToolOutput {
  if (!raw) return { headers: {}, body: '', hasSeparator: false };
  const normalized = raw.replace(/\r\n/g, '\n');

  const sepIdx = normalized.indexOf('\n---\n');
  if (sepIdx >= 0 || normalized.endsWith('\n---')) {
    const headerSection = sepIdx >= 0 ? normalized.slice(0, sepIdx) : normalized.slice(0, -4);
    const body = sepIdx >= 0 ? normalized.slice(sepIdx + 5) : '';
    const lines = headerSection.split('\n');
    if (lines.length > 0 && /^(status|action|target|task_id):\s*/.test(lines[0])) {
      const headers: Record<string, string> = {};
      let valid = true;
      for (const line of lines) {
        const match = /^([a-z_]+):\s*(.*)$/.exec(line);
        if (!match) {
          valid = false;
          break;
        }
        headers[match[1]] = match[2].trim();
      }
      if (valid) {
        return { headers, body, hasSeparator: true };
      }
    }
  }

  const lines = normalized.split('\n');
  if (lines.length === 0 || !/^(status|action|target|task_id):\s*/.test(lines[0])) {
    return { headers: {}, body: raw, hasSeparator: false };
  }

  const headers: Record<string, string> = {};
  let bodyStart = lines.length;
  for (let i = 0; i < lines.length; i++) {
    const match = /^([a-z_]+):\s*(.*)$/.exec(lines[i]);
    if (!match) {
      bodyStart = i;
      break;
    }
    headers[match[1]] = match[2].trim();
  }
  const body = bodyStart < lines.length ? lines.slice(bodyStart).join('\n') : '';
  return { headers, body, hasSeparator: false };
}

function resolveExecBlobRef(
  meta: Record<string, string> | undefined,
  headers: Record<string, string>,
  blobPath?: string
): string | undefined {
  const blobActionId = meta?.blob_action_id || headers.blob_action_id;
  if (blobActionId) {
    return blobActionId.startsWith('blob://') ? blobActionId : `blob://${blobActionId}`;
  }
  if (headers.hint) {
    const match = /(blob:\/\/[^\s"']+)/.exec(headers.hint);
    if (match?.[1]) return match[1];
  }
  if (blobPath && blobPath.startsWith('blob://')) {
    return blobPath;
  }
  return undefined;
}

export function sanitizeExecErrorMessage(
  rawError: string | undefined,
  rawOutput?: string
): string | undefined {
  if (!rawError) return undefined;
  const parsedErr = parseExecOutputBlock(rawError);
  if (Object.keys(parsedErr.headers).length > 0) {
    return parsedErr.headers.error || undefined;
  }
  if (rawOutput && rawError === rawOutput) {
    const parsedOut = parseExecOutputBlock(rawOutput);
    if (Object.keys(parsedOut.headers).length > 0) {
      return parsedOut.headers.error || undefined;
    }
  }
  return rawError;
}

function buildExecMeta(
  toolName: 'bash' | 'task',
  argsJson: Record<string, unknown>,
  action: LiveAction | undefined,
  rawOutput: string,
  state: ActionState,
  isError: boolean
): ExecActionMeta {
  const meta = action?.result_metadata;
  const fallbackRawFromError =
    !rawOutput &&
    state !== 'UNKNOWN' &&
    action?.error_message &&
    Object.keys(parseExecOutputBlock(action.error_message).headers).length > 0
      ? action.error_message
      : '';
  const effectiveRaw = rawOutput || fallbackRawFromError;
  const parsed = parseExecOutputBlock(effectiveRaw);
  const headers = parsed.headers;
  const hasHeaders = Object.keys(headers).length > 0;

  const targetHint = meta?.target || headers.target || action?.resolved_target;
  const strippedBash = stripBashTargetPrefix(targetHint);
  const parsedTaskTarget = parseTaskTargetString(targetHint);

  const argCommand =
    typeof argsJson.command === 'string' && argsJson.command.trim()
      ? argsJson.command.trim()
      : typeof argsJson.cmd === 'string' && argsJson.cmd.trim()
        ? argsJson.cmd.trim()
        : undefined;

  const command =
    toolName === 'bash'
      ? argCommand || strippedBash.command || undefined
      : headers.command || undefined;

  const description =
    toolName === 'bash' && typeof argsJson.description === 'string' && argsJson.description.trim()
      ? argsJson.description.trim()
      : undefined;

  const taskAction =
    toolName === 'task'
      ? parseExecTaskOperation(meta?.action) ??
        parseExecTaskOperation(headers.action) ??
        parseExecTaskOperation(argsJson.action) ??
        parsedTaskTarget.taskAction
      : undefined;

  const argTaskId =
    typeof argsJson.task_id === 'string' && argsJson.task_id.trim()
      ? argsJson.task_id.trim()
      : undefined;
  const taskId =
    meta?.task_id || headers.task_id || argTaskId || parsedTaskTarget.taskId || undefined;

  const status = parseExecTaskStatus(meta?.status) ?? parseExecTaskStatus(headers.status);
  const exitCode = parseOptionalInt(meta?.exit_code ?? headers.exit_code);
  const daemon =
    parseOptionalBool(meta?.daemon) ??
    parseOptionalBool(headers.daemon) ??
    (argsJson.daemon === true ? true : undefined) ??
    (strippedBash.daemon ? true : undefined);
  const backgrounded =
    parseOptionalBool(meta?.backgrounded) ??
    parseOptionalBool(headers.backgrounded) ??
    (toolName === 'bash' && status === 'running' && state === 'ACCEPTED' ? true : undefined);

  const argCwd =
    typeof argsJson.cwd === 'string' && argsJson.cwd.trim() ? argsJson.cwd.trim() : undefined;
  const cwd = meta?.cwd || headers.cwd || argCwd || undefined;
  const durationMs = parseOptionalInt(meta?.duration_ms ?? headers.duration_ms);

  let nextOffset = parseOptionalInt(meta?.next_offset ?? headers.next_offset);
  let totalBytes = parseOptionalInt(
    meta?.total_bytes ?? meta?.output_bytes ?? headers.total_bytes ?? headers.output_bytes
  );
  let eof = parseOptionalBool(meta?.eof);
  let truncated = parseOptionalBool(meta?.truncated) ?? parseOptionalBool(headers.truncated);

  if (headers.bytes) {
    const bytesMatch = /^(\d+)-(\d+)\s*\/\s*(\d+)/.exec(headers.bytes);
    if (bytesMatch) {
      nextOffset ??= Number.parseInt(bytesMatch[2], 10);
      totalBytes ??= Number.parseInt(bytesMatch[3], 10);
    }
    if (/\beof\b/.test(headers.bytes)) {
      eof ??= true;
    }
    if (/\btruncated\b/.test(headers.bytes)) {
      truncated ??= true;
    }
  }

  const taskCount = parseOptionalInt(meta?.count ?? headers.count);
  const bytesWritten = parseOptionalInt(meta?.bytes_written ?? headers.bytes_written);
  const blobRef = resolveExecBlobRef(meta, headers, action?.blob_path);

  let output: string | undefined;
  if (parsed.hasSeparator) {
    output = parsed.body;
  } else if (hasHeaders) {
    output = parsed.body || undefined;
  } else if (effectiveRaw) {
    output = effectiveRaw;
  }

  const sanitizedActionError =
    state !== 'UNKNOWN' ? sanitizeExecErrorMessage(action?.error_message, effectiveRaw) : undefined;

  const errorMessage =
    meta?.error ||
    headers.error ||
    (isError && !hasHeaders && effectiveRaw ? effectiveRaw : undefined) ||
    sanitizedActionError;

  return {
    tool: toolName,
    command,
    description,
    taskAction,
    taskId,
    status,
    daemon,
    backgrounded,
    exitCode,
    cwd,
    durationMs,
    nextOffset,
    totalBytes,
    eof,
    truncated,
    taskCount,
    bytesWritten,
    blobRef,
    errorMessage,
    output,
  };
}

function parseDiffSummaryCounts(summary?: string): { addedLines: number; removedLines: number } | null {
  if (!summary) return null;
  const match = /\+(\d+)\s*\/?\s*-(\d+)/.exec(summary);
  if (!match) return null;
  return {
    addedLines: Number.parseInt(match[1], 10),
    removedLines: Number.parseInt(match[2], 10),
  };
}

interface ParsedUnifiedPatch {
  hunkCount: number;
  addedLines: number;
  removedLines: number;
  oldContent: string;
  newContent: string;
}

function parseUnifiedPatch(patch: string): ParsedUnifiedPatch {
  const lines = patch.replace(/\r\n/g, '\n').split('\n');
  const oldLines: string[] = [];
  const newLines: string[] = [];
  let hunkCount = 0;
  let addedLines = 0;
  let removedLines = 0;
  let inHunk = false;
  let lastOp: ' ' | '-' | '+' | '' = '';
  let oldNoNewline = false;
  let newNoNewline = false;

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    if (line.startsWith('@@ ')) {
      inHunk = true;
      hunkCount += 1;
      lastOp = '';
      continue;
    }
    if (!inHunk) continue;
    if (line.startsWith('\\ No newline at end of file')) {
      if (lastOp === '-' || lastOp === ' ') oldNoNewline = true;
      if (lastOp === '+' || lastOp === ' ') newNoNewline = true;
      continue;
    }
    if (line === '' && i === lines.length - 1) continue;
    const prefix = line[0];
    const text = line.slice(1);
    if (prefix === ' ') {
      oldLines.push(text);
      newLines.push(text);
      lastOp = ' ';
    } else if (prefix === '-') {
      removedLines += 1;
      oldLines.push(text);
      lastOp = '-';
    } else if (prefix === '+') {
      addedLines += 1;
      newLines.push(text);
      lastOp = '+';
    }
  }

  return {
    hunkCount,
    addedLines,
    removedLines,
    oldContent: oldLines.length > 0 ? oldLines.join('\n') + (oldNoNewline ? '' : '\n') : '',
    newContent: newLines.length > 0 ? newLines.join('\n') + (newNoNewline ? '' : '\n') : '',
  };
}

function buildCreateUnifiedPatch(filePath: string, content: string): string {
  const total = countTextLines(content);
  if (total === 0) {
    return `--- /dev/null\n+++ b/${filePath}\n`;
  }
  const trimmed = content.endsWith('\n') ? content.slice(0, -1) : content;
  const body = trimmed
    .split('\n')
    .map((line) => `+${line}`)
    .join('\n');
  return `--- /dev/null\n+++ b/${filePath}\n@@ -0,0 +1,${total} @@\n${body}\n`;
}

function buildSimpleEditPatch(filePath: string, oldText: string, newText: string): string {
  const oldLines = oldText ? (oldText.endsWith('\n') ? oldText.slice(0, -1) : oldText).split('\n') : [];
  const newLines = newText ? (newText.endsWith('\n') ? newText.slice(0, -1) : newText).split('\n') : [];
  const body = [
    ...oldLines.map((l) => `-${l}`),
    ...newLines.map((l) => `+${l}`),
  ].join('\n');
  return `--- a/${filePath}\n+++ b/${filePath}\n@@ -1,${oldLines.length} +1,${newLines.length} @@\n${body}\n`;
}

function buildReadMeta(
  targetPath: string,
  meta: Record<string, string> | undefined,
  parsed: ParsedToolOutput
): ReadActionMeta {
  let startLine = parseOptionalInt(meta?.start_line);
  let endLine = parseOptionalInt(meta?.end_line);
  let totalLines = parseOptionalInt(meta?.total_lines);
  let truncated = meta?.truncated === 'true';
  let nextOffset = parseOptionalInt(meta?.next_offset);
  let wrappedLongLines = meta?.wrapped_long_lines === 'true';
  let isBinary = meta?.is_binary === 'true';
  let totalBytes = parseOptionalInt(meta?.total_bytes);

  const linesHeader = parsed.headers.lines;
  if (linesHeader) {
    const rangeMatch = /^(\d+)-(\d+)\s*\/\s*(\d+)/.exec(linesHeader);
    if (rangeMatch) {
      startLine ??= Number.parseInt(rangeMatch[1], 10);
      endLine ??= Number.parseInt(rangeMatch[2], 10);
      totalLines ??= Number.parseInt(rangeMatch[3], 10);
    } else if (/^0\s*\/\s*0\b/.test(linesHeader)) {
      startLine ??= 0;
      endLine ??= 0;
      totalLines ??= 0;
    }
    if (linesHeader.includes('truncated')) truncated = true;
    const nextMatch = /offset=(\d+)/.exec(linesHeader);
    if (nextMatch) nextOffset ??= Number.parseInt(nextMatch[1], 10);
    if (linesHeader.includes('long lines wrapped')) wrappedLongLines = true;
  }

  const binaryHeader = parsed.headers.binary;
  if (binaryHeader && binaryHeader.startsWith('true')) {
    isBinary = true;
    const bytesMatch = /bytes=(\d+)/.exec(binaryHeader);
    if (bytesMatch) totalBytes ??= Number.parseInt(bytesMatch[1], 10);
  }

  let contentPreview: string | undefined;
  if (parsed.hasSeparator && parsed.body) {
    const previewLines = parsed.body.replace(/\r\n/g, '\n').split('\n').slice(0, 6).join('\n');
    contentPreview =
      previewLines.length > 360 ? `${previewLines.slice(0, 360)}…` : previewLines;
  }

  return {
    path: stripWorkspaceTargetPrefix(meta?.path || parsed.headers.target || targetPath),
    startLine,
    endLine,
    totalLines,
    truncated,
    nextOffset,
    wrappedLongLines,
    isBinary,
    totalBytes,
    version: meta?.version || parsed.headers.version || undefined,
    contentPreview,
  };
}

function buildFileActionDiff(
  toolName: string,
  itemId: string,
  filePath: string,
  argsJson: Record<string, unknown>,
  action: LiveAction | undefined,
  parsed: ParsedToolOutput,
  stepNo: number
): ActionDiff | undefined {
  if (!filePath) return undefined;
  const meta = action?.result_metadata;
  const diffRef = action?.edit_diff_ref || meta?.edit_diff_ref || parsed.headers.edit_diff_ref || '';
  const summaryCounts = parseDiffSummaryCounts(meta?.diff_summary || parsed.headers.diff_summary);
  const timestamp = formatShortTimestamp(action?.finished_at ?? action?.created_at);

  if (toolName === 'write') {
    if (typeof argsJson.content !== 'string') return undefined;
    const newContent = argsJson.content;
    const explicitCreated =
      meta?.created === 'true'
        ? true
        : meta?.created === 'false'
          ? false
          : parsed.headers.status === 'created'
            ? true
            : parsed.headers.status === 'updated'
              ? false
              : diffRef.startsWith('diff:create:')
                ? true
                : diffRef.startsWith('diff:edit:')
                  ? false
                  : true;
    const addedLines = summaryCounts?.addedLines ?? countTextLines(newContent);
    const removedLines = summaryCounts?.removedLines ?? 0;
    const totalLines = countTextLines(newContent);
    return {
      actionId: itemId,
      filePath,
      language: inferLanguageFromPath(filePath),
      operation: 'write',
      isNewFile: explicitCreated,
      addedLines,
      removedLines,
      oldContent: '',
      newContent,
      unifiedPatch: buildCreateUnifiedPatch(filePath, newContent),
      timestamp,
      stepNumber: action?.step_no ?? stepNo,
      summary: explicitCreated
        ? `创建 ${filePath}（${totalLines} 行）`
        : `覆写 ${filePath}（+${addedLines}/-${removedLines}）`,
    };
  }

  if (toolName === 'edit') {
    const patchBody =
      parsed.hasSeparator && (parsed.body.includes('@@ ') || parsed.body.startsWith('--- '))
        ? parsed.body
        : '';
    const parsedPatch = patchBody ? parseUnifiedPatch(patchBody) : null;
    const argOld = typeof argsJson.old_text === 'string' ? argsJson.old_text : undefined;
    const argNew = typeof argsJson.new_text === 'string' ? argsJson.new_text : undefined;

    let oldContent: string;
    let newContent: string;
    if (parsedPatch && parsedPatch.hunkCount === 1 && (parsedPatch.oldContent || parsedPatch.newContent)) {
      oldContent = parsedPatch.oldContent;
      newContent = parsedPatch.newContent;
    } else if (argOld !== undefined && argNew !== undefined) {
      oldContent = argOld;
      newContent = argNew;
    } else if (parsedPatch && parsedPatch.hunkCount > 0) {
      oldContent = parsedPatch.oldContent;
      newContent = parsedPatch.newContent;
    } else {
      return undefined;
    }

    const addedLines = summaryCounts?.addedLines ?? parsedPatch?.addedLines ?? countTextLines(newContent);
    const removedLines =
      summaryCounts?.removedLines ?? parsedPatch?.removedLines ?? countTextLines(oldContent);

    return {
      actionId: itemId,
      filePath,
      language: inferLanguageFromPath(filePath),
      operation: 'edit',
      isNewFile: false,
      addedLines,
      removedLines,
      oldContent,
      newContent,
      unifiedPatch: patchBody || buildSimpleEditPatch(filePath, oldContent, newContent),
      timestamp,
      stepNumber: action?.step_no ?? stepNo,
      summary: `修改 ${filePath}（+${addedLines}/-${removedLines}）`,
    };
  }

  return undefined;
}

export function buildActionItem(
  toolUse: (DTO.ContentBlock & { arguments_delta?: string; ended?: boolean }) | undefined,
  action: LiveAction | undefined,
  toolResult: DTO.ContentBlock | undefined,
  fallbackId: string,
  stepNo = 0
): ActionItem {
  const argsJson =
    action?.args_json && Object.keys(action.args_json).length > 0
      ? action.args_json
      : parseArgsJson(toolUse?.tool_input, toolUse?.arguments_delta);
  const toolName = action?.tool_name || toolUse?.tool_name || 'tool';
  const rawTarget =
    action?.result_metadata?.path ||
    action?.resolved_target ||
    extractTargetFromArgs(argsJson);
  const targetPath = rawTarget ? stripWorkspaceTargetPrefix(rawTarget) : undefined;
  const state: ActionState =
    action?.state ??
    (toolResult ? 'ACCEPTED' : toolUse?.ended ? 'pending' : 'running');
  const isError = Boolean(
    action?.result_is_error ||
      toolResult?.is_error ||
      (state === 'ACCEPTED' && Boolean(action?.error_message))
  );
  const rawOutput = action?.result_content || toolResult?.tool_output || '';
  const parsedOutput = parseToolOutputBlock(rawOutput);
  const itemId = action?.id || fallbackId;

  const isSearchTool = toolName === 'search';
  const isWebRead = isWebReadToolCall(toolName, argsJson, action, parsedOutput);
  const isReadTool = (toolName === 'read' || toolName === 'read_file') && !isWebRead;
  const readMeta =
    isReadTool && !isError && (state === 'ACCEPTED' || Boolean(rawOutput))
      ? buildReadMeta(targetPath ?? '', action?.result_metadata, parsedOutput)
      : undefined;

  const webMeta = isSearchTool
    ? buildWebSearchMeta(argsJson, action, parsedOutput, rawOutput, state, isError)
    : isWebRead
      ? buildWebReadMeta(argsJson, action, parsedOutput, rawOutput, state, isError)
      : undefined;

  const execMeta =
    toolName === 'bash' || toolName === 'task'
      ? buildExecMeta(toolName, argsJson, action, rawOutput, state, isError)
      : undefined;

  const diff =
    (toolName === 'write' || toolName === 'edit') && state === 'ACCEPTED' && !isError
      ? buildFileActionDiff(
          toolName,
          itemId,
          targetPath ?? '',
          argsJson,
          action,
          parsedOutput,
          stepNo
        )
      : undefined;

  const outputPreview =
    action?.result_summary ||
    action?.result_content ||
    toolResult?.tool_output ||
    (state !== 'UNKNOWN' ? action?.error_message : undefined) ||
    undefined;

  const defaultSideEffect =
    toolName === 'write' ||
    toolName === 'edit' ||
    toolName === 'bash' ||
    (toolName === 'task' && (execMeta?.taskAction === 'input' || execMeta?.taskAction === 'stop'));

  return {
    id: itemId,
    toolName,
    category: (action?.side_effect ?? defaultSideEffect) ? 'side_effect' : 'read_only',
    state,
    isError: isError || undefined,
    title: formatActionTitle(toolName, targetPath),
    targetPath,
    argsSummary: summarizeArgs(argsJson, targetPath),
    argsJson,
    outputPreview,
    durationMs: computeDurationMs(action?.started_at, action?.finished_at) ?? execMeta?.durationMs,
    policyReason:
      state === 'BLOCKED'
        ? action?.error_message || action?.result_summary || '已被策略拦截'
        : undefined,
    recoveryHint: state === 'UNKNOWN' ? (action?.error_message || undefined) : undefined,
    readMeta,
    execMeta,
    webMeta,
    diff,
    blobRef: action?.blob_path || execMeta?.blobRef || undefined,
  };
}
