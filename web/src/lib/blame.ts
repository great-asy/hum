import { runtimeName } from '../components/ui';
import type { Provenance } from './types';
import { principalName } from './version';

// GET /blame (batch 3, D55): runs of lines with the version that last changed them.

export interface BlameRange {
  start: number;
  count: number;
  seq: number | null;
}

export interface BlameChangeset {
  seq: number;
  kind: string;
  message: string;
  created_at: string;
  by: Provenance;
  draft_id?: string | null;
}

export interface BlameResponse {
  path: string;
  ref: string;
  seq: number;
  blob: string;
  line_count: number;
  ranges: BlameRange[];
  changesets: BlameChangeset[];
  stopped_at: number | null;
  stopped_because: 'pruned' | 'depth' | null;
}

/** What the left column shows on one line: only the first line of a run carries the label. */
export interface BlameCell {
  first: boolean;
  seq: number | null;
  cs: BlameChangeset | null;
}

/** One cell per line, 1..n; lines the response does not cover get no cell. */
export function blameCells(b: BlameResponse, lines: number): (BlameCell | undefined)[] {
  const bySeq = new Map(b.changesets.map((c) => [c.seq, c]));
  const out: (BlameCell | undefined)[] = new Array(lines).fill(undefined);
  for (const r of b.ranges) {
    for (let i = 0; i < r.count; i++) {
      const at = r.start - 1 + i;
      if (at < 0 || at >= lines) continue;
      out[at] = { first: i === 0, seq: r.seq, cs: r.seq == null ? null : (bySeq.get(r.seq) ?? null) };
    }
  }
  return out;
}

/** "alice", or "alice, Codex" when an agent session wrote it. */
export function blameWho(by: Provenance): string {
  const who = principalName(by.author);
  return by.agent_session ? `${who}, ${by.agent_runtime ? runtimeName(by.agent_runtime) : 'agent'}` : who;
}

/** The footnote when some lines could not be traced. */
export function blameStopped(b: BlameResponse): string | null {
  if (b.stopped_at == null) return null;
  const why = b.stopped_because === 'pruned' ? 'earlier versions of this file were reclaimed by retention' : 'the server compares a limited number of versions';
  return `Lines marked “older” were last changed before main@${b.stopped_at}; ${why}.`;
}
