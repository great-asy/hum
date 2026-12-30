import { describe, expect, it } from 'vitest';
import design from './design.css?raw';
import styles from './styles.css?raw';

// A merge that splits a block leaves the rest of the sheet inside an
// @media rule and silently unstyles later pages; catch it here.
function balanced(css: string): boolean {
  let depth = 0;
  for (const ch of css.replace(/\/\*[\s\S]*?\*\//g, '')) {
    if (ch === '{') depth++;
    if (ch === '}') depth--;
    if (depth < 0) return false;
  }
  return depth === 0;
}

describe('stylesheets', () => {
  it('close every block they open', () => {
    expect(balanced(design)).toBe(true);
    expect(balanced(styles)).toBe(true);
    expect(design).not.toMatch(/^(<<<<<<<|=======|>>>>>>>)/m);
  });
});
