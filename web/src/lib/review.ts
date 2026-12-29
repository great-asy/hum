// Per-file review (v0.3, 14.3, D52): approvals bound to a file's content
// at a revision. Kept apart from types.ts so batch PRs do not collide.

import type { Principal } from './types';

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

/** Where this reviewer stands on a file: an open request for changes, an approval of the current content, or nothing. */
export function mineOn(f: FileReview, me: string | null): 'changes' | 'approved' | null {
  if (!me) return null;
  if (f.changes_requested.some((m) => m.reviewer.principal === me)) return 'changes';
  if (f.approved_by.some((m) => m.reviewer.principal === me)) return 'approved';
  return null;
}
