import { describe, expect, it } from 'vitest';
import type { Key } from '../../lib/types';
import { keyTree, under } from './Keys';

function key(id: string, parent: string | null, revoked = false): Key {
  return {
    key_id: id,
    kind: 'person',
    principal: 'user:a',
    paths: ['/'],
    ops: ['read'],
    parent_key_id: parent,
    revoked_at: revoked ? '2026-12-29T10:00:00Z' : null,
    created_at: '2026-12-29T09:00:00Z',
  };
}

describe('key tree', () => {
  const keys = [key('root', null), key('b', 'a'), key('a', 'root'), key('c', 'b'), key('gone', 'a', true), key('orphan', 'missing')];

  it('lists each key before the keys it issued', () => {
    expect(keyTree(keys).map((r) => `${r.k.key_id}:${r.depth}`)).toEqual(['root:0', 'a:1', 'b:2', 'c:3', 'gone:2', 'orphan:0']);
  });

  it('names the live keys a revoke takes along', () => {
    expect(under(keys, 'a').map((k) => k.key_id).sort()).toEqual(['b', 'c']);
    expect(under(keys, 'c')).toEqual([]);
  });
});
