import { describe, expect, it } from 'vitest';
import { blameCells, blameStopped, blameWho, type BlameResponse } from './blame';

const b: BlameResponse = {
  path: '/demo/a.go',
  ref: 'main',
  seq: 12,
  blob: 'sha256:' + '0'.repeat(64),
  line_count: 5,
  ranges: [
    { start: 1, count: 2, seq: 3 },
    { start: 3, count: 1, seq: 12 },
    { start: 4, count: 2, seq: null },
  ],
  changesets: [
    { seq: 12, kind: 'normal', message: 'Fix', created_at: '2026-12-30T00:00:00Z', by: { author: 'user:alice', agent_session: 's_1', agent_runtime: 'codex' } },
    { seq: 3, kind: 'normal', message: 'Add', created_at: '2026-12-01T00:00:00Z', by: { author: 'user:ben' } },
  ],
  stopped_at: 2,
  stopped_because: 'pruned',
};

describe('blame', () => {
  it('labels the first line of each run', () => {
    const c = blameCells(b, 5);
    expect(c.map((x) => (x?.first ? x.seq ?? 'older' : '·'))).toEqual([3, '·', 12, 'older', '·']);
    expect(c[2]?.cs?.message).toBe('Fix');
  });
  it('names the person and the agent', () => {
    expect(blameWho(b.changesets[0]!.by)).toBe('alice, Codex');
    expect(blameWho(b.changesets[1]!.by)).toBe('ben');
  });
  it('explains where the walk stopped', () => {
    expect(blameStopped(b)).toContain('main@2');
    expect(blameStopped({ ...b, stopped_at: null })).toBeNull();
  });
});
