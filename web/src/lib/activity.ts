// GET /activity (v0.3, D51): the event log newest first, with the repo and
// a display title. Kept apart from types.ts so batch 2 pages can land in
// any order.

import type { Principal, Provenance } from './types';

export interface ActivityActor {
  principal: Principal;
  on_behalf?: string | null;
  session?: string | null;
  runtime?: string | null;
  model?: string | null;
  actor_kind?: string;
}

export interface ActivityItem {
  id: number;
  type: string;
  at: string;
  actor: ActivityActor;
  data: Record<string, unknown>;
  repo: string | null;
  title: string | null;
}

export interface ActivityList {
  items: ActivityItem[];
  next_cursor: string | null;
}

/** The provenance shape Who draws. */
export function activityBy(a: ActivityActor): Provenance {
  return {
    author: a.principal,
    on_behalf_of: a.on_behalf ?? null,
    agent_session: a.session ?? null,
    agent_runtime: a.runtime ?? null,
    agent_model: a.model ?? null,
    actor_kind: a.actor_kind,
  };
}

const VERB: Record<string, string> = {
  'changeset.merged': 'merged',
  'draft.created': 'opened a draft',
  'draft.revised': 'wrote',
  'draft.conflict': 'hit a conflict in',
  'draft.state_changed': 'changed the state of',
  'thread.created': 'started a discussion',
  'comment.added': 'commented',
  'thread.state_changed': 'updated a discussion',
  'note.created': 'left a note',
  'attestation.added': 'reported a check',
  'ref.green_advanced': 'moved verified main',
  'session.paused': 'paused a session',
  'session.resumed': 'resumed a session',
  'job.completed': 'finished a job',
  'retention.pruned': 'reclaimed old versions',
};

/** "merged", "opened a draft"; the raw type for anything newer. */
export function verbOf(type: string): string {
  return VERB[type] ?? type;
}

/** Where an item leads: a version, a draft, or nowhere. */
export function hrefOf(it: ActivityItem): string | null {
  const d = it.data;
  if (typeof d.seq === 'number' && it.type === 'changeset.merged') return `/main/${d.seq}`;
  if (typeof d.draft_id === 'string') return `/drafts/${d.draft_id}`;
  if (typeof d.version === 'string' && /^main@\d+$/.test(d.version)) return `/main/${d.version.slice(5)}`;
  return null;
}
