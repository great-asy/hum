import { describe, expect, it } from 'vitest';
import { assemble, both, diffLines, merge3, splitLines } from './merge3';

describe('splitLines', () => {
  it('keeps line endings and a missing final newline', () => {
    expect(splitLines('a\r\nb\nc')).toEqual(['a\r\n', 'b\n', 'c']);
    expect(splitLines('')).toEqual([]);
    expect(splitLines('a\n')).toEqual(['a\n']);
  });
});

describe('diffLines', () => {
  it('finds one changed region', () => {
    expect(diffLines(['a\n', 'b\n', 'c\n'], ['a\n', 'B\n', 'c\n'])).toEqual([{ bs: 1, be: 2, ss: 1, se: 2 }]);
  });
  it('finds an insertion and a deletion', () => {
    expect(diffLines(['a\n', 'b\n', 'c\n', 'd\n'], ['a\n', 'x\n', 'b\n', 'd\n'])).toEqual([
      { bs: 1, be: 1, ss: 1, se: 2 },
      { bs: 2, be: 3, ss: 3, se: 3 },
    ]);
  });
});

describe('merge3', () => {
  const base = 'one\ntwo\nthree\nfour\nfive\n';

  it('takes changes made on one side only', () => {
    const p = merge3(base, 'one\nTWO\nthree\nfour\nfive\n', 'one\ntwo\nthree\nfour\nFIVE\n')!;
    expect(p).toEqual([{ kind: 'same', text: 'one\nTWO\nthree\nfour\nFIVE\n' }]);
  });

  it('takes the same change made on both sides once', () => {
    const p = merge3(base, 'one\nTWO\nthree\nfour\nfive\n', 'one\nTWO\nthree\nfour\nfive\n')!;
    expect(assemble(p, [])).toBe('one\nTWO\nthree\nfour\nfive\n');
  });

  it('reports one conflict where both sides changed the same lines', () => {
    const p = merge3(base, 'one\nmain\nthree\nfour\nFIVE\n', 'one\ndraft\nthree\nfour\nfive\n')!;
    expect(p).toEqual([
      { kind: 'same', text: 'one\n' },
      { kind: 'conflict', base: 'two\n', target: 'main\n', draft: 'draft\n' },
      { kind: 'same', text: 'three\nfour\nFIVE\n' },
    ]);
    expect(assemble(p, [undefined])).toBeNull();
    expect(assemble(p, [both('main\n', 'draft\n')])).toBe('one\nmain\ndraft\nthree\nfour\nFIVE\n');
  });

  it('treats touching edits as one conflict', () => {
    const p = merge3(base, 'one\nTWO\nthree\nfour\nfive\n', 'one\ntwo\nTHREE\nfour\nfive\n')!;
    expect(p.filter((x) => x.kind === 'conflict')).toEqual([{ kind: 'conflict', base: 'two\nthree\n', target: 'TWO\nthree\n', draft: 'two\nTHREE\n' }]);
  });

  it('keeps a missing final newline', () => {
    const p = merge3('a\nb', 'A\nb', 'a\nb')!;
    expect(assemble(p, [])).toBe('A\nb');
  });

  it('handles files that both sides created', () => {
    const p = merge3('', 'x\n', 'y\n')!;
    expect(p).toEqual([{ kind: 'conflict', base: '', target: 'x\n', draft: 'y\n' }]);
  });
});

describe('both', () => {
  it('starts the second side on its own line', () => {
    expect(both('a', 'b\n')).toBe('a\nb\n');
    expect(both('a\n', 'b\n')).toBe('a\nb\n');
  });
});
