import { describe, expect, it } from 'vitest';
import { fileLine, fileState, mineOn, reviewAction, reviewWhy, type FileReview, type ReviewMark, type ReviewQueueItem } from './review';

const mark = (who: string, kind = 'person', runtime?: string): ReviewMark => ({
  approval_id: `ap_${who}`,
  reviewer: { principal: `user:${who}`, runtime },
  reviewer_kind: kind,
  rev: 2,
  created_at: '2026-12-30T01:00:00Z',
});
const file = (p: Partial<FileReview>): FileReview => ({ path: '/demo/a.go', blob: 'sha256:x', approved_by: [], stale: [], changes_requested: [], ...p });

describe('review', () => {
  it('lets a request for changes win over approvals', () => {
    expect(fileState(file({ approved_by: [mark('alice')], changes_requested: [mark('ben')] }))).toBe('changes');
    expect(fileLine(file({ changes_requested: [mark('ben')] }))).toBe('ben asked for changes');
  });
  it('says whose approval went stale and names agents for their person', () => {
    expect(fileLine(file({ stale: [mark('alice')] }))).toBe('changed since alice approved it');
    expect(fileLine(file({ approved_by: [mark('carol', 'agent', 'codex')] }))).toBe('approved by codex for carol');
    expect(fileLine(file({}))).toBe('not reviewed yet');
  });
  it('tells my decision from others', () => {
    const f = file({ approved_by: [mark('codex-bot', 'agent')], changes_requested: [] });
    const alice = { principal: 'user:alice', session: null };
    expect(mineOn(f, alice)).toBeNull();
    expect(mineOn(file({ approved_by: [mark('alice')] }), alice)).toBe('approved');
    expect(mineOn(file({ approved_by: [mark('alice')], changes_requested: [mark('alice')] }), alice)).toBe('changes');
    // alice's agent session is another reviewer than alice herself
    const agent = { ...mark('alice', 'agent', 'codex'), reviewer: { principal: 'user:alice', session: 's_1', runtime: 'codex' } };
    expect(mineOn(file({ approved_by: [agent] }), alice)).toBeNull();
    expect(mineOn(file({ approved_by: [agent] }), { principal: 'user:alice', session: 's_1' })).toBe('approved');
  });
  it('says what waits in the review queue', () => {
    const it0 = { draft: {} as ReviewQueueItem['draft'], files: 3, to_review: ['/a', '/b', '/c'], approved_by_me: 0, changes_requested_by_me: 0 };
    expect(reviewAction(it0)).toBe('Review 3 files');
    expect(reviewWhy(it0)).toBe('You have not looked at it yet.');
    expect(reviewWhy({ ...it0, to_review: ['/c'], approved_by_me: 2 })).toBe('You approved 2 of 3; 1 still waits for you.');
    expect(reviewAction({ ...it0, to_review: ['/c'] })).toBe('Review 1 file');
    // decided before, but every file changed since
    expect(reviewWhy({ ...it0, last_decision_at: '2026-12-30T01:00:00Z' })).toBe('3 files changed since you last decided.');
    expect(reviewWhy({ ...it0, to_review: [], approved_by_me: 3 })).toBe('You approved 3 of 3.');
    expect(reviewWhy({ ...it0, files: 0, to_review: [] })).toBe('Nothing written to review yet.');
    expect(reviewWhy({ ...it0, to_review: ['/a'], changes_requested_by_me: 2 })).toBe('You asked for changes on 2; 1 still waits for you.');
  });
});
