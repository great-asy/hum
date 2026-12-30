// Per-file review (v0.3, 14.3, D52): approvals bound to a file's content
// at a revision. Kept apart from types.ts so batch PRs do not collide.

import type { Draft, Principal } from './types';

export type ReviewDecision = 'approve' | 'request_changes' | (string & {});

export interface ReviewActor {
  principal: Principal;
  on_behalf?: string | null;
  session?: string | null;
  runtime?: string | null;
  model?: string | null;
  actor_kind?: string;
}

export interface ReviewMark {
  approval_id: string;
  reviewer: ReviewActor;
  reviewer_kind: 'person' | 'agent' | (string & {});
  rev: number;
  comment?: string | null;
  created_at: string;
}

export interface FileReview {
  path: string;
  blob: string | null;
  approved_by: ReviewMark[];
  stale: ReviewMark[];
  changes_requested: ReviewMark[];
}

export interface ReviewStatus {
  draft_id: string;
  rev: number;
  files: FileReview[];
  rules: null;
}

export type FileState = 'changes' | 'approved' | 'stale' | 'none';

/** What a file needs now: open requests for changes win over approvals. */
export function fileState(f: FileReview): FileState {
  if (f.changes_requested.length) return 'changes';
  if (f.approved_by.length) return 'approved';
  if (f.stale.length) return 'stale';
  return 'none';
}

/** Short name of a reviewer: the person, or "<agent> for <person>". */
export function reviewerName(m: ReviewMark): string {
  const who = (m.reviewer.on_behalf || m.reviewer.principal).replace(/^[a-z]+:/, '');
  return m.reviewer_kind === 'agent' ? `${m.reviewer.runtime ?? 'agent'} for ${who}` : who;
}

/** One line for the file: who approved it, or who asked for what. */
export function fileLine(f: FileReview): string {
  const names = (ms: ReviewMark[]) => ms.map(reviewerName).join(', ');
  switch (fileState(f)) {
    case 'changes':
      return `${names(f.changes_requested)} asked for changes`;
    case 'approved':
      return `approved by ${names(f.approved_by)}`;
    case 'stale':
      return `changed since ${names(f.stale)} approved it`;
    default:
      return 'not reviewed yet';
  }
}

/** Me as a reviewer: a principal and a session (D52); a person's own keys have no session. */
export interface Reviewer {
  principal: string;
  session: string | null;
}

const same = (m: ReviewMark, me: Reviewer) => m.reviewer.principal === me.principal && (m.reviewer.session ?? null) === me.session;

/** Where this reviewer stands on a file: an open request for changes, an approval of the current content, or nothing. */
export function mineOn(f: FileReview, me: Reviewer | null): 'changes' | 'approved' | null {
  if (!me) return null;
  if (f.changes_requested.some((m) => same(m, me))) return 'changes';
  if (f.approved_by.some((m) => same(m, me))) return 'approved';
  return null;
}


export interface ReviewQueueItem {
  draft: Draft;
  files: number;
  to_review: string[];
  approved_by_me: number;
  changes_requested_by_me: number;
  last_decision_at?: string | null;
}

export interface ReviewQueue {
  items: ReviewQueueItem[];
  next_cursor: string | null;
}

/** The button text for a queue item: how many files wait for me. */
export function reviewAction(it: ReviewQueueItem): string {
  const n = it.to_review.length;
  return n === 1 ? 'Review 1 file' : `Review ${n} files`;
}

/** Why the item is in my queue, in one line. Counts cover decisions on the current content only (D53). */
export function reviewWhy(it: ReviewQueueItem): string {
  const n = it.to_review.length;
  if (it.files === 0) return 'Nothing written to review yet.';
  const parts: string[] = [];
  if (it.approved_by_me) parts.push(`you approved ${it.approved_by_me} of ${it.files}`);
  if (it.changes_requested_by_me) parts.push(`you asked for changes on ${it.changes_requested_by_me}`);
  if (!parts.length) {
    if (it.last_decision_at) return n === 1 ? '1 file changed since you last decided.' : `${n} files changed since you last decided.`;
    return 'You have not looked at it yet.';
  }
  const head = parts.join(', ').replace(/^./, (c) => c.toUpperCase());
  return n === 0 ? `${head}.` : `${head}; ${n} still ${n === 1 ? 'waits' : 'wait'} for you.`;
}
