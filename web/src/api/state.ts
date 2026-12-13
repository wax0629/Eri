import { appendStream, stepKey, type Draft, type EriEvent } from './events';
import type { Action, Cursor, InboxEvent, Message, Run, Session } from './types';

export interface EventSnapshot {
  sessions?: Session[];
  messages?: Message[];
  runs?: Run[];
  actions?: Action[];
  /** Only events fetched by known IDs. The server has no queue listing endpoint. */
  inbox?: InboxEvent[];
}

// SSE carries summaries, so only guarantee fields common to both transports.
type Summary<T, K extends keyof T> = Pick<T, K> & Partial<T>;
type LiveRun = Summary<Run, 'id' | 'session_id' | 'current_step' | 'status'>;
type LiveAction = Summary<Action, 'id' | 'session_id' | 'run_id' | 'step_no' | 'state'>;
type LiveInbox = Summary<InboxEvent, 'event_id' | 'session_id' | 'status' | 'run_id'>;
type LiveMessage = Omit<Message, 'metadata'> & Partial<Pick<Message, 'metadata'>>;

export interface EventState {
  cursor: Cursor;
  sessions: ReadonlyMap<string, Summary<Session, 'id'>>;
  runs: ReadonlyMap<string, LiveRun>;
  actions: ReadonlyMap<string, LiveAction>;
  /** An empty map cannot establish that the server queue is empty. */
  inboxCoverage: 'unknown' | 'known_ids';
  inbox: ReadonlyMap<string, LiveInbox>;
  messages: ReadonlyMap<string, LiveMessage>;
  drafts: ReadonlyMap<string, Draft>;
  committedSteps: ReadonlySet<string>;
}

function assistantStep(message: LiveMessage) {
  return message.role === 'assistant' && message.run_id && message.step_no > 0
    ? stepKey({ ...message, run_id: message.run_id }) : undefined;
}

export function snapshotState(cursor: Cursor, snapshot: EventSnapshot): EventState {
  const messages = new Map<string, Message>();
  const committedSteps = new Set<string>();
  for (const message of snapshot.messages ?? []) {
    const key = assistantStep(message);
    if (messages.has(message.id) || (key && committedSteps.has(key))) continue;
    if (key) committedSteps.add(key);
    messages.set(message.id, message);
  }
  return {
    cursor, messages, committedSteps, drafts: new Map(),
    sessions: new Map(snapshot.sessions?.map(s => [s.id, s])),
    runs: new Map(snapshot.runs?.map(r => [r.id, r])),
    actions: new Map(snapshot.actions?.map(a => [a.id, a])),
    inboxCoverage: snapshot.inbox?.length ? 'known_ids' : 'unknown',
    inbox: new Map(snapshot.inbox?.map(e => [e.event_id, e])),
  };
}

function terminal(run?: LiveRun) {
  return run && run.status !== 'running' && run.status !== 'queued';
}

function withoutSession<T extends { session_id: string }>(map: ReadonlyMap<string, T>, id: string) {
  return new Map([...map].filter(([, value]) => value.session_id !== id));
}

// UNKNOWN may be resolved later, but replay must never take a terminal action backwards.
const actionRank = { pending: 0, running: 1, UNKNOWN: 2, ACCEPTED: 3, BLOCKED: 3 };

export function reduceEvent(state: EventState, event: EriEvent): EventState {
  if (event.type === 'resync_required') return { ...state, drafts: new Map() };
  const { instance_id, seq, session_id } = event;
  if (instance_id !== state.cursor.instance_id || seq <= state.cursor.seq) return state;
  const next = { ...state, cursor: { instance_id, seq } };

  switch (event.type) {
    case 'session.updated': {
      const { action, session_id: id, ...data } = event.data;
      const old = state.sessions.get(id);
      if (action === 'deleted') {
        const sessions = new Map(state.sessions);
        sessions.delete(id);
        const messages = withoutSession(state.messages, id);
        const inbox = withoutSession(state.inbox, id);
        return {
          ...next, sessions, messages,
          committedSteps: new Set([...messages.values()].map(assistantStep).filter(k => k !== undefined)),
          runs: withoutSession(state.runs, id),
          actions: withoutSession(state.actions, id),
          drafts: withoutSession(state.drafts, id),
          inbox, inboxCoverage: inbox.size ? 'known_ids' : 'unknown',
        };
      }
      if (old && (action === 'forked' || ('version' in data && data.version <= (old.version ?? 0)))) break;
      next.sessions = new Map(state.sessions).set(id, { ...old, ...data, id });
      break;
    }
    case 'inbox.updated': {
      const { event_id } = event.data;
      const old = state.inbox.get(event_id);
      if (old && old.status !== 'pending') break;
      next.inboxCoverage = 'known_ids';
      next.inbox = new Map(state.inbox).set(event_id, {
        ...old, ...event.data, run_id: event.data.run_id ?? event.run_id ?? '',
      });
      break;
    }
    case 'run.started':
    case 'run.finished': {
      const { run_id: id, ...data } = event.data;
      const old = state.runs.get(id);
      if (old && (terminal(old) || (old.epoch ?? 0) > data.epoch)) break;
      next.runs = new Map(state.runs).set(id, {
        ...old, ...data, id, current_step: Math.max(old?.current_step ?? 0, data.current_step),
      });
      if (event.type === 'run.finished') {
        next.drafts = new Map([...state.drafts].filter(([, draft]) => draft.run_id !== id));
      }
      break;
    }
    case 'run.step.started': {
      const { run_id, step_no } = event;
      const key = stepKey(event);
      const run = state.runs.get(run_id);
      if (terminal(run) || state.committedSteps.has(key) || state.drafts.has(key)) break;
      if (!run || run.current_step < step_no) {
        next.runs = new Map(state.runs).set(run_id, {
          ...run, id: run_id, session_id, status: 'running', current_step: step_no,
        });
      }
      next.drafts = new Map(state.drafts).set(key, { session_id, run_id, step_no, content: [] });
      break;
    }
    case 'run.stream': {
      // #89: only a step start proves we have the prefix. Native reconnect keeps
      // the draft, whereas any new HTTP snapshot resets this evidence.
      const key = stepKey(event);
      const draft = state.drafts.get(key);
      if (draft) next.drafts = new Map(state.drafts).set(key, appendStream(draft, event.stream));
      break;
    }
    case 'message.appended': {
      const { message_id: id, ...data } = event.data;
      const message = { ...data, id, created_at: event.timestamp, usage: data.usage ?? null };
      const key = assistantStep(message);
      if (state.messages.has(id) || (key && state.committedSteps.has(key))) break;
      next.messages = new Map(state.messages).set(id, message);
      if (key) {
        const drafts = new Map(state.drafts);
        drafts.delete(key);
        next.drafts = drafts;
        next.committedSteps = new Set(state.committedSteps).add(key);
      }
      break;
    }
    case 'action.updated': {
      const { action_id: id, ...data } = event.data;
      const old = state.actions.get(id);
      if (old && actionRank[data.state] <= actionRank[old.state]) break;
      next.actions = new Map(state.actions).set(id, {
        ...old, ...data, id, session_id, run_id: event.run_id, step_no: event.step_no,
      });
      break;
    }
  }
  return next;
}
