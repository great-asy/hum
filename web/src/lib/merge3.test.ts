import { describe, expect, it } from 'vitest';
import { assemble, both, diffLines, eolOf, merge3, splitLines } from './merge3';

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

describe('merge3, more cases', () => {
  it('bridges several changes of one side through the other side', () => {
    const p = merge3('1\n2\n3\n4\n5\n', '1\nA\n3\nB\n5\n', '1\nX\nY\nZ\n5\n')!;
    expect(p).toEqual([
      { kind: 'same', text: '1\n' },
      { kind: 'conflict', base: '2\n3\n4\n', target: 'A\n3\nB\n', draft: 'X\nY\nZ\n' },
      { kind: 'same', text: '5\n' },
    ]);
  });

  it('takes the same insertion once and conflicts on different ones at one point', () => {
    expect(assemble(merge3('a\nb\n', 'a\nx\nb\n', 'a\nx\nb\n')!, [])).toBe('a\nx\nb\n');
    expect(merge3('a\nb\n', 'a\nx\nb\n', 'a\ny\nb\n')!.filter((q) => q.kind === 'conflict')).toEqual([{ kind: 'conflict', base: '', target: 'x\n', draft: 'y\n' }]);
  });

  it('conflicts on a deletion against a modification', () => {
    const p = merge3('a\nb\nc\n', 'a\nc\n', 'a\nB\nc\n')!;
    expect(p.filter((q) => q.kind === 'conflict')).toEqual([{ kind: 'conflict', base: 'b\n', target: '', draft: 'B\n' }]);
  });

  it('keeps CRLF through a typed result', () => {
    const p = merge3('a\r\nb\r\nc\r\n', 'a\r\nB\r\nc\r\n', 'a\r\nX\r\nc\r\n')!;
    expect(assemble(p, ['typed\nlines'], eolOf('a\r\n'))).toBe('a\r\ntyped\r\nlines\r\nc\r\n');
  });

  it('does not glue a typed line to the next one', () => {
    const p = merge3('one\ntwo\nthree\n', 'one\nmain\nthree\n', 'one\ndraft\nthree\n')!;
    expect(assemble(p, ['main and draft'])).toBe('one\nmain and draft\nthree\n');
  });

  it('handles a conflict at the end without a final newline', () => {
    const p = merge3('a\nb', 'a\nB', 'a\nC')!;
    expect(p).toEqual([
      { kind: 'same', text: 'a\n' },
      { kind: 'conflict', base: 'b', target: 'B', draft: 'C' },
    ]);
    expect(assemble(p, ['D'])).toBe('a\nD');
  });

  it('handles one side emptying the file', () => {
    expect(assemble(merge3('a\nb\n', '', 'a\nb\n')!, [])).toBe('');
  });

  it('gives up above the size limit', () => {
    const big = Array.from({ length: 5000 }, (_, i) => `${i}\n`);
    const b2 = [...big];
    b2.splice(2500, 0, ...Array.from({ length: 10 }, () => 'z\n'));
    expect(diffLines(big, b2.map((l, i) => (i === 0 || i === b2.length - 1 ? 'q\n' : l)))).toBeNull();
  });
});

describe('both, edges', () => {
  it('leaves out an empty side', () => {
    expect(both('', 'b\n')).toBe('b\n');
    expect(both('a\n', '')).toBe('a\n');
    expect(both('a', 'b', '\r\n')).toBe('a\r\nb');
  });
});
