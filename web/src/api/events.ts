import type {
  Action, ContentBlock, Cursor, InboxEvent, Message, Run, Session, StopReason, Usage,
} from './types';

export interface StreamEvent {
  type: 'text_delta' | 'thinking_delta' | 'thinking_signature' | 'redacted_thinking'
    | 'tool_use_start' | 'tool_use_delta' | 'tool_use_end' | 'usage' | 'done' | 'error';
  delta?: string;
  signature?: string;
  redacted_data?: string;
  tool_use_id?: string;
  tool_name?: string;
  tool_input?: unknown;
  thought_signature?: string;
  usage?: Usage;
  stop_reason?: StopReason;
  error?: string;
}

export interface ResyncPayload {
  reason: 'cursor_evicted' | 'server_restarted' | 'slow_consumer';
  requested_after_seq: number;
  latest_seq: number;
  oldest_buffered_seq: number;
  expected_instance_id?: string;
  current_instance_id: string;
}

type SessionData = { session_id: string } & (
  | { action: 'deleted' }
  | ({ action: 'forked'; source_run_id?: string; source_step_no?: number } &
    Pick<Session, 'parent_session_id' | 'forked_up_to_seq'> &
    Partial<Pick<Session, 'project_id' | 'title' | 'active_model' | 'thinking_level'>>)
  | ({ action: 'created' | 'updated' | 'paused' | 'resumed' } &
    Omit<Session, 'id' | 'metadata' | 'created_at'>)
);
type RunData = { run_id: string } &
  Pick<Run, 'session_id' | 'status' | 'current_step' | 'epoch' | 'usage_total'> &
  Partial<Pick<Run, 'stop_reason' | 'error_message'>>;
type MessageData = { message_id: string; usage?: Usage; metadata?: Message['metadata'] } &
  Omit<Message, 'id' | 'created_at' | 'metadata' | 'usage'>;
type ActionData = { action_id: string } &
  Pick<Action, 'action_index' | 'tool_use_id' | 'tool_name' | 'side_effect' | 'state'> &
  Partial<Pick<Action, 'resolved_target' | 'result_summary' | 'error_message' | 'edit_diff_ref'>>;
type Step = { session_id: string; run_id: string; step_no: number };
type Envelope = Cursor & { timestamp: string };
export type EriEvent = Envelope & (
  | { type: 'resync_required'; seq: 0; resync: ResyncPayload; session_id?: string }
  | ({ session_id: string } & (
    | { type: 'session.updated'; data: SessionData }
    | { type: 'inbox.updated'; run_id?: string; data:
        Pick<InboxEvent, 'event_id' | 'session_id' | 'status'> & { run_id?: string } }
    | { type: 'run.started' | 'run.finished'; run_id: string; data: RunData }
    | { type: 'message.appended'; run_id?: string; step_no?: number; data: MessageData }
    | (Step & (
      | { type: 'run.step.started'; data: Step & Pick<Message, 'provider' | 'wire_api' | 'model' | 'thinking_level'> }
      | { type: 'run.stream'; stream: StreamEvent }
      | { type: 'action.updated'; data: ActionData }
    ))
  ))
);

export interface Draft extends Step {
  content: (ContentBlock & { arguments_delta?: string; ended?: boolean })[];
  activeTool?: number;
  usage?: Usage;
  stop_reason?: StopReason;
  error?: string;
}

export function stepKey(step: Step): string {
  return JSON.stringify([step.session_id, step.run_id, step.step_no]);
}

export function appendStream(draft: Draft, stream: StreamEvent): Draft {
  const content = draft.content.slice();
  const next = { ...draft, content, usage: stream.usage ?? draft.usage };
  const last = content.at(-1);
  const { type, delta = '', thought_signature } = stream;
  switch (type) {
    case 'text_delta':
    case 'thinking_delta': {
      const kind = type === 'text_delta' ? 'text' : 'thinking';
      if (last?.type === kind && !last.signature && last.thought_signature === thought_signature) {
        content[content.length - 1] = { ...last, text: (last.text ?? '') + delta };
      } else {
        content.push({ type: kind, text: delta, thought_signature });
      }
      break;
    }
    case 'thinking_signature':
      if (last?.type === 'thinking' && !(stream.signature && last.signature) &&
          !(thought_signature && last.thought_signature)) {
        content[content.length - 1] = {
          ...last, signature: stream.signature ?? last.signature,
          thought_signature: thought_signature ?? last.thought_signature,
        };
      } else {
        content.push({ type: 'thinking', signature: stream.signature, thought_signature });
      }
      break;
    case 'redacted_thinking':
      content.push({ type: 'redacted_thinking', redacted_data: stream.redacted_data });
      break;
    case 'tool_use_start':
    case 'tool_use_delta':
    case 'tool_use_end': {
      // Providers may interleave tools by ID or omit the ID for the active tool.
      let index = stream.tool_use_id
        ? content.findIndex(b => b.type === 'tool_use' && b.tool_use_id === stream.tool_use_id)
        : type === 'tool_use_start' ? -1 : next.activeTool ?? -1;
      if (index < 0) index = content.length;
      const old = content[index];
      const ended = type === 'tool_use_end';
      content[index] = {
        type: 'tool_use', ended,
        tool_use_id: stream.tool_use_id ?? old?.tool_use_id,
        tool_name: stream.tool_name ?? old?.tool_name,
        thought_signature: thought_signature ?? old?.thought_signature,
        tool_input: stream.tool_input ?? old?.tool_input,
        arguments_delta: (old?.arguments_delta ?? '') + delta,
      };
      if (!ended) next.activeTool = index;
      else if (next.activeTool === index) {
        next.activeTool = undefined;
        for (let i = content.length - 1; i >= 0; i--) {
          if (content[i].type === 'tool_use' && !content[i].ended) {
            next.activeTool = i;
            break;
          }
        }
      }
      break;
    }
    case 'done':
    case 'error':
      next.stop_reason = type === 'error' ? 'error' : stream.stop_reason;
      next.error = stream.error;
      break;
    case 'usage':
      break; // Cumulative usage was replaced above, including on terminal frames.
  }
  return next;
}
