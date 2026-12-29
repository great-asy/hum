// A small three-way line merge for the conflict resolver. The server says
// which files conflict; the browser rebuilds the whole file from base, main
// (target) and draft so a person decides one place at a time and the result
// is sent back as content (resolve take=content). Lines keep their line
// endings, so CRLF files and a missing final newline survive.

export type Piece = { kind: 'same'; text: string } | { kind: 'conflict'; base: string; target: string; draft: string };

/** Splits into lines that keep their `\n` (the last one may have none). */
export function splitLines(s: string): string[] {
  if (s === '') return [];
  const out: string[] = [];
  let start = 0;
  for (let i = 0; i < s.length; i++) {
    if (s.charCodeAt(i) === 10) {
      out.push(s.slice(start, i + 1));
      start = i + 1;
    }
  }
  if (start < s.length) out.push(s.slice(start));
  return out;
}

interface Change {
  /** Base lines [bs, be) became side lines [ss, se). */
  bs: number;
  be: number;
  ss: number;
  se: number;
}

/** Above this many cells the line diff is not attempted. */
export const MAX_CELLS = 16_000_000;

/** The changed regions between base and side, by longest common subsequence. */
export function diffLines(base: string[], side: string[]): Change[] | null {
  // Trim the common head and tail first: most edits are small.
  let head = 0;
  while (head < base.length && head < side.length && base[head] === side[head]) head++;
  let tail = 0;
  while (tail < base.length - head && tail < side.length - head && base[base.length - 1 - tail] === side[side.length - 1 - tail]) tail++;
  const b = base.slice(head, base.length - tail);
  const s = side.slice(head, side.length - tail);
  const n = b.length;
  const m = s.length;
  if (n === 0 && m === 0) return [];
  if ((n + 1) * (m + 1) > MAX_CELLS) return null;
  // lcs[i][j] = LCS length of b[i:] and s[j:].
  const w = m + 1;
  const lcs = new Uint32Array((n + 1) * w);
  for (let i = n - 1; i >= 0; i--) {
    for (let j = m - 1; j >= 0; j--) {
      lcs[i * w + j] = b[i] === s[j] ? lcs[(i + 1) * w + j + 1]! + 1 : Math.max(lcs[(i + 1) * w + j]!, lcs[i * w + j + 1]!);
    }
  }
  const out: Change[] = [];
  let i = 0;
  let j = 0;
  let open: Change | null = null;
  while (i < n || j < m) {
    if (i < n && j < m && b[i] === s[j]) {
      if (open) {
        out.push(open);
        open = null;
      }
      i++;
      j++;
      continue;
    }
    if (!open) open = { bs: i + head, be: i + head, ss: j + head, se: j + head };
    if (j < m && (i === n || lcs[i * w + j + 1]! >= lcs[(i + 1) * w + j]!)) {
      j++;
      open.se = j + head;
    } else {
      i++;
      open.be = i + head;
    }
  }
  if (open) out.push(open);
  return out;
}

/**
 * Merges target and draft against base. Regions changed on one side only
 * take that side; regions both sides changed to the same text take it;
 * anything else is a conflict. Returns null when a file is too large to
 * diff here.
 */
export function merge3(baseText: string, targetText: string, draftText: string): Piece[] | null {
  const base = splitLines(baseText);
  const target = splitLines(targetText);
  const draft = splitLines(draftText);
  const dt = diffLines(base, target);
  const dd = diffLines(base, draft);
  if (!dt || !dd) return null;

  const out: Piece[] = [];
  const push = (text: string) => {
    if (text === '') return;
    const last = out[out.length - 1];
    if (last && last.kind === 'same') last.text += text;
    else out.push({ kind: 'same', text });
  };
  // One side's text for base [gs, ge), given its changes inside that span.
  const sideText = (lines: string[], changes: Change[], gs: number, ge: number): string => {
    let text = '';
    let pos = gs;
    for (const c of changes) {
      text += base.slice(pos, c.bs).join('') + lines.slice(c.ss, c.se).join('');
      pos = c.be;
    }
    return text + base.slice(pos, ge).join('');
  };

  // Changes from both sides by base start. Changes that overlap or touch
  // (one ends where the next starts) form one group, as git does.
  const all = [...dt.map((c) => ({ c, t: true })), ...dd.map((c) => ({ c, t: false }))].sort((x, y) => x.c.bs - y.c.bs || x.c.be - y.c.be);
  let pos = 0;
  let k = 0;
  while (k < all.length) {
    const gs = all[k]!.c.bs;
    let ge = all[k]!.c.be;
    const gT: Change[] = [];
    const gD: Change[] = [];
    while (k < all.length && all[k]!.c.bs <= ge) {
      const { c, t } = all[k]!;
      (t ? gT : gD).push(c);
      ge = Math.max(ge, c.be);
      k++;
    }
    push(base.slice(pos, gs).join(''));
    if (gD.length === 0) push(sideText(target, gT, gs, ge));
    else if (gT.length === 0) push(sideText(draft, gD, gs, ge));
    else {
      const tt = sideText(target, gT, gs, ge);
      const dx = sideText(draft, gD, gs, ge);
      if (tt === dx) push(tt);
      else out.push({ kind: 'conflict', base: base.slice(gs, ge).join(''), target: tt, draft: dx });
    }
    pos = ge;
  }
  push(base.slice(pos).join(''));
  return out;
}

/** The file's line ending: CRLF when main's or the draft's text uses it. */
export function eolOf(...texts: string[]): '\n' | '\r\n' {
  return texts.some((t) => t.includes('\r\n')) ? '\r\n' : '\n';
}

/** Text typed into a textarea comes back with `\n`; give it the file's ending. */
export function withEol(text: string, eol: string): string {
  return eol === '\n' ? text.replace(/\r\n/g, '\n') : text.replace(/\r?\n/g, eol);
}

/**
 * The whole file from pieces and one chosen text per conflict, in order.
 * A chosen text that does not end its last line gets the file's line
 * ending when more of the file follows, so it is not glued to the next line.
 */
export function assemble(pieces: Piece[], chosen: (string | undefined)[], eol: string = '\n'): string | null {
  let out = '';
  let k = 0;
  for (let i = 0; i < pieces.length; i++) {
    const p = pieces[i]!;
    if (p.kind === 'same') {
      out += p.text;
      continue;
    }
    const raw = chosen[k++];
    if (raw === undefined) return null;
    let c = withEol(raw, eol);
    const more = pieces.slice(i + 1).some((q) => q.kind === 'conflict' || q.text !== '');
    if (c !== '' && !c.endsWith('\n') && more) c += eol;
    out += c;
  }
  return out;
}

/** Joins two sides for "use both": the second starts on its own line. */
export function both(first: string, second: string, eol: string = '\n'): string {
  if (first === '') return second;
  if (second === '') return first;
  if (first.endsWith('\n')) return first + second;
  return first + eol + second;
}
