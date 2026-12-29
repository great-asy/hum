import { describe, expect, it } from 'vitest';
import { ApiError } from '../lib/api';
import { describe as say, laneOf, notOnServer } from './Sessions';

describe('sessions', () => {
  it('puts each action in its lane, refusals first', () => {
    expect(laneOf({ action: 'draft.changes', result: 'ok' })).toBe('write');
    expect(laneOf({ action: 'draft.merge', result: 'ok' })).toBe('merge');
    expect(laneOf({ action: 'draft.merge', result: 'denied' })).toBe('denied');
    expect(laneOf({ action: 'thread.create', result: 'ok' })).toBe('talk');
    expect(laneOf({ action: 'key.issue', result: 'ok' })).toBe('other');
  });
  it('tells a placeholder endpoint from a server that is down', () => {
    const off = new ApiError(503, { code: 'UNAVAILABLE', message: 'expression is not enabled on this server', next: [], details: {} });
    const busy = new ApiError(503, { code: 'UNAVAILABLE', message: 'not ready: shutting down', next: [], details: {} });
    expect(notOnServer(off)).toBe(true);
    expect(notOnServer(busy)).toBe(false);
    expect(notOnServer(new Error('x'))).toBe(false);
  });
  it('says what happened, and what was refused as a plain request', () => {
    expect(say({ action: 'draft.merge', result: 'ok' })).toBe('Merged');
    expect(say({ action: 'draft.merge', result: 'denied' })).toBe('Refused: merge');
    expect(say({ action: 'comment.add', result: 'ok' })).toBe('Commented');
    expect(say({ action: 'something.new', result: 'ok' })).toBe('something.new');
  });
});
