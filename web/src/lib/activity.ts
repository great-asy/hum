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
  'draft.revised': 'wrote a revision',
  'draft.conflict': 'hit a conflict',
  'draft.state_changed': 'changed the state of a draft',
  'thread.created': 'started a discussion',
  'comment.added': 'commented',
  'thread.state_changed': 'updated a discussion',
  'note.created': 'left a note',
  'attestation.added': 'reported a check',
  'ref.green_advanced': 'moved verified main',
  'session.paused': 'paused a session',
  'session.resumed': 'resumed a session',
  'import.completed': 'finished an import',
  'export.completed': 'finished an export',
  'retention.pruned': 'reclaimed old versions',
  'policy.changed': 'changed the rules',
  'reclassify.done': 'reclassified paths',
  'blob.purged': 'purged content',
};

/** "merged", "opened a draft"; the raw type for anything newer. */
export function verbOf(type: string): string {
  return VERB[type] ?? type;
}

function obj(v: unknown): Record<string, unknown> {
  return v && typeof v === 'object' ? (v as Record<string, unknown>) : {};
}

/** Where an item leads, and a short name for it: a version or a draft. */
export function targetOf(it: ActivityItem): { href: string; name: string } | null {
  const d = it.data;
  if (it.type === 'changeset.merged' && typeof d.seq === 'number') return { href: `/main/${d.seq}`, name: `main@${d.seq}` };
  // Drafts sit at the top (draft events), in `conflict` (draft.conflict) or in a thread's `anchor`.
  const anchor = obj(d.anchor);
  const draft = [d.draft_id, obj(d.conflict).draft_id, anchor.draft_id].find((x) => typeof x === 'string') as string | undefined;
  if (draft) return { href: `/drafts/${draft}`, name: draft };
  const version = [d.version, anchor.version].find((x) => typeof x === 'string' && /^main@\d+$/.test(x)) as string | undefined;
  if (version) return { href: `/main/${version.slice(5)}`, name: version };
  return null;
}
