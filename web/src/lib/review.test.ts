import { describe, expect, it } from 'vitest';
import { fileLine, fileState, type FileReview, type ReviewMark } from './review';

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
});
