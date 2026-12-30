import { describe, expect, it } from 'vitest';
import { ApiError } from '../lib/api';
import { missingRoute } from './Revert';

describe('revert', () => {
  it('tells a server without the route from a real refusal', () => {
    const placeholder = new ApiError(503, { code: 'UNAVAILABLE', message: 'revert is not enabled on this server', next: [], details: {} });
    const noRoute = new ApiError(404, { code: 'NOT_FOUND', message: 'no such endpoint: POST /api/v1/revert', next: [], details: {} });
    const noVersion = new ApiError(404, { code: 'NOT_FOUND', message: 'main@99 not found', next: [], details: {} });
    expect(missingRoute(placeholder)).toBe(true);
    expect(missingRoute(noRoute)).toBe(true);
    expect(missingRoute(noVersion)).toBe(false);
  });
});
