import { describe, expect, it } from 'vitest';
import { targetOf, verbOf, type ActivityItem } from './activity';

const hrefOf = (it: ActivityItem) => targetOf(it)?.href ?? null;

function item(type: string, data: Record<string, unknown>): ActivityItem {
  return { id: 1, type, at: '2026-12-29T10:00:00Z', actor: { principal: 'user:a' }, data, repo: 'demo', title: 't' };
}

describe('activity', () => {
  it('links each item to what it is about', () => {
    expect(hrefOf(item('changeset.merged', { seq: 12 }))).toBe('/main/12');
    expect(hrefOf(item('draft.created', { draft_id: 'd_X' }))).toBe('/drafts/d_X');
    expect(hrefOf(item('note.created', { version: 'main@7' }))).toBe('/main/7');
    expect(hrefOf(item('retention.pruned', {}))).toBeNull();
    expect(hrefOf(item('draft.conflict', { conflict: { draft_id: 'd_C' }, next: [] }))).toBe('/drafts/d_C');
    expect(hrefOf(item('comment.added', { anchor: { kind: 'draft', draft_id: 'd_T' } }))).toBe('/drafts/d_T');
    expect(hrefOf(item('thread.created', { anchor: { kind: 'version', version: 'main@9', prefix: '/demo/' } }))).toBe('/main/9');
    expect(hrefOf(item('thread.created', { anchor: { kind: 'path', path: '/demo/' } }))).toBeNull();
    expect(targetOf(item('changeset.merged', { seq: 3 }))?.name).toBe('main@3');
  });
  it('names known events and passes newer ones through', () => {
    expect(verbOf('changeset.merged')).toBe('merged');
    expect(verbOf('import.completed')).toBe('finished an import');
    expect(verbOf('something.later')).toBe('something.later');
  });
});
