import { describe, expect, it } from 'vitest';
import type { Thread } from '../lib/types';
import { actorBy, threadLines, threadPlace } from './Threads';

const base: Thread = {
  thread_id: 't_1',
  anchor: { kind: 'line', path: '/demo/a.go', version: 'draft/d_X@r2', lines: { from: 3, to: 5 } },
  paths: ['/demo/a.go'],
  state: 'open',
  created_by: { principal: 'user:alice' },
  comment_count: 1,
  created_at: '2026-12-29T10:00:00Z',
  last_activity_at: '2026-12-29T10:00:00Z',
};

describe('threads', () => {
  it('places a line thread where its lines are now', () => {
    expect(threadLines(base)).toEqual({ from: 3, to: 5 });
    expect(threadLines({ ...base, position: { at: 'draft/d_X@r3', state: 'moved', lines: { from: 7, to: 9 } } })).toEqual({ from: 7, to: 9 });
    expect(threadLines({ ...base, position: { at: 'draft/d_X@r3', state: 'outdated', lines: null, reason: 'changed' } })).toBeNull();
    expect(threadLines({ ...base, anchor: { kind: 'draft', draft_id: 'd_X' } })).toBeNull();
  });
  it('draws an agent actor as an agent for its person', () => {
    expect(actorBy({ principal: 'user:ben', session: 's_1', runtime: 'codex', actor_kind: 'agent' })).toMatchObject({
      author: 'user:ben',
      agent_session: 's_1',
      agent_runtime: 'codex',
    });
  });
  it('names where a line thread is', () => {
    expect(threadPlace(base)).toBe('a.go:3-5');
    expect(threadPlace({ ...base, position: { at: 'r3', state: 'outdated', lines: null, reason: 'deleted' } })).toBe('a.go:3-5');
    expect(threadPlace({ ...base, anchor: { kind: 'draft', draft_id: 'd_X' } })).toBeNull();
  });
});
