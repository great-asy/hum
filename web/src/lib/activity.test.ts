import { describe, expect, it } from 'vitest';
import { hrefOf, verbOf, type ActivityItem } from './activity';

function item(type: string, data: Record<string, unknown>): ActivityItem {
  return { id: 1, type, at: '2026-12-29T10:00:00Z', actor: { principal: 'user:a' }, data, repo: 'demo', title: 't' };
}

describe('activity', () => {
  it('links each item to what it is about', () => {
    expect(hrefOf(item('changeset.merged', { seq: 12 }))).toBe('/main/12');
    expect(hrefOf(item('draft.created', { draft_id: 'd_X' }))).toBe('/drafts/d_X');
    expect(hrefOf(item('note.created', { version: 'main@7' }))).toBe('/main/7');
    expect(hrefOf(item('retention.pruned', {}))).toBeNull();
  });
  it('names known events and passes newer ones through', () => {
    expect(verbOf('changeset.merged')).toBe('merged');
    expect(verbOf('something.later')).toBe('something.later');
  });
});
