import { describe, expect, it } from 'vitest';
import { directHref } from './Jump';

describe('directHref', () => {
  it('opens a version without waiting for the lookup', () => {
    expect(directHref('main@5')).toBe('/main/5');
    expect(directHref(' 1240 ')).toBe('/main/1240');
  });
  it('opens a draft and a path', () => {
    expect(directHref('d_01mb0wh97h1nh1rgx3mn8k8ajq')).toBe('/drafts/d_01MB0WH97H1NH1RGX3MN8K8AJQ');
    expect(directHref('draft/d_01MB0WH97H1NH1RGX3MN8K8AJQ@r2')).toBe('/drafts/d_01MB0WH97H1NH1RGX3MN8K8AJQ');
    expect(directHref('/demo')).toBe('/tree/demo/');
    expect(directHref('/demo/internal/merge/diff3.go')).toBe('/tree/demo/internal/merge/diff3.go');
  });
  it('leaves a git commit id and text to the lookup', () => {
    expect(directHref('git:985074cf3525')).toBeNull();
    expect(directHref('985074cf3525')).toBeNull();
    expect(directHref('hello')).toBeNull();
    expect(directHref('')).toBeNull();
  });
});
