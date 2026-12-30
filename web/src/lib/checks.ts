// Check results on main and the green line, read from GET /pointers,
// GET /history (directory) and GET /attestations. There is no endpoint
// that answers many versions at once yet, so callers keep the number of
// versions small.

import { get, isApiError } from './api';
import type { Attestation, AttestationList, HistoryEntry, HistoryResponse, Pointer, PointerList, Repo } from './types';

export type CheckState = 'pass' | 'fail' | 'none';

export interface VersionCheck {
  seq: number;
  /** At or below the repo's green line. */
  verified: boolean;
  state: CheckState;
  /** Newest result per check name, newest first. */
  latest: Attestation[];
}

export interface FailingCheck {
  check: string;
  /** Oldest version of the newest unbroken run of failures. */
  since: number;
  /** Newest version where it failed. */
  seq: number;
  summary?: string | null;
  url?: string | null;
}

export interface RepoHealth {
  repo: Repo;
  green: Pointer | null;
  /** Newest first. */
  versions: VersionCheck[];
  failing: FailingCheck[];
}

/** A failed or errored check counts as failing. */
export function isFailing(a: Attestation): boolean {
  return a.status === 'fail' || a.status === 'error';
}

/** Keeps the newest result of each check (input newest first). */
export function latestPerCheck(atts: Attestation[]): Attestation[] {
  const seen = new Set<string>();
  const out: Attestation[] = [];
  for (const a of atts) {
    const k = `${a.repo}\u0000${a.check}`;
    if (seen.has(k)) continue;
    seen.add(k);
    out.push(a);
  }
  return out;
}

export function checkState(latest: Attestation[]): CheckState {
  if (latest.some(isFailing)) return 'fail';
  if (latest.some((a) => a.status === 'pass')) return 'pass';
  return 'none';
}

/** The green pointer of each repo, by repo name. A server without pointers gives none. */
export async function loadGreen(signal?: AbortSignal): Promise<Map<string, Pointer>> {
  const out = new Map<string, Pointer>();
  try {
    const list = await get<PointerList>('/pointers', undefined, signal);
    for (const p of list.pointers) if (p.kind === 'green') out.set(p.repo, p);
  } catch (e) {
    if (isApiError(e) && (e.status === 404 || e.status === 503 || e.status === 403)) return out;
    throw e;
  }
  return out;
}

/** Evidence on `main@seq`; a version the key cannot see gives none. */
export async function loadVersionChecks(seq: number, signal?: AbortSignal): Promise<Attestation[]> {
  try {
    const r = await get<AttestationList>('/attestations', { version: `main@${seq}` }, signal);
    return r.attestations;
  } catch (e) {
    if (isApiError(e) && (e.status === 404 || e.status === 403 || e.status === 503)) return [];
    throw e;
  }
}

/**
 * Walks newest to oldest and reports each check whose newest result is a
 * failure, with the first version of that run of failures.
 */
export function failingChecks(versions: VersionCheck[]): FailingCheck[] {
  const out = new Map<string, FailingCheck>();
  const settled = new Set<string>();
  for (const v of versions) {
    if (v.verified) break;
    const byCheck = new Map(v.latest.map((a) => [a.check, a]));
    for (const [check, a] of byCheck) {
      if (settled.has(check)) continue;
      const f = out.get(check);
      if (isFailing(a)) {
        if (f) f.since = v.seq;
        else out.set(check, { check, since: v.seq, seq: v.seq, summary: a.summary, url: a.url });
      } else {
        settled.add(check);
      }
    }
  }
  return [...out.values()];
}

/** Checks for the versions of `entries` above the green line (at most `max`). */
export async function checksFor(entries: HistoryEntry[], green: number, max: number, signal?: AbortSignal, repo?: string): Promise<Map<number, VersionCheck>> {
  const out = new Map<number, VersionCheck>();
  const seqs = entries.filter((e) => e.kind === 'change' && typeof e.seq === 'number').map((e) => e.seq!);
  const unverified = seqs.filter((s) => s > green).slice(0, max);
  const results = await Promise.all(unverified.map((s) => loadVersionChecks(s, signal)));
  unverified.forEach((s, i) => {
    const latest = latestPerCheck(repo ? results[i]!.filter((a) => a.repo === repo) : results[i]!);
    out.set(s, { seq: s, verified: false, state: checkState(latest), latest });
  });
  for (const s of seqs) if (s <= green) out.set(s, { seq: s, verified: true, state: 'pass', latest: [] });
  return out;
}

/** The last `n` versions of a repo on main and how their checks stand. */
export async function loadRepoHealth(repo: Repo, green: Pointer | null, n: number, signal?: AbortSignal): Promise<RepoHealth> {
  const hist = await get<HistoryResponse>('/history', { path: repo.prefix, limit: n }, signal);
  const g = green?.seq ?? 0;
  const checks = await checksFor(hist.entries, g, n, signal, repo.name);
  const versions = hist.entries
    .filter((e) => e.kind === 'change' && typeof e.seq === 'number')
    .map((e) => checks.get(e.seq!)!)
    .filter(Boolean);
  return { repo, green, versions, failing: failingChecks(versions) };
}

/** One-line state of a repo's main for the side panel. */
export function healthLine(h: RepoHealth): { text: string; cls: 'g' | 'r' | 'o' } {
  const broken = h.failing.length ? Math.min(...h.failing.map((f) => f.since)) : 0;
  if (broken) return { text: `broken since @${broken}`, cls: 'r' };
  const unchecked = h.versions.filter((v) => !v.verified).length;
  if (h.green && unchecked === 0) return { text: `verified @${h.green.seq}`, cls: 'g' };
  if (h.green) return { text: `${unchecked} not checked yet`, cls: 'o' };
  return { text: h.versions.length ? 'no green line yet' : 'no changes yet', cls: 'o' };
}

/**
 * The repo's newest listed version that the green line covers. The pointer
 * may name a version of another repo (main is shared), so match by "at or
 * below", not by equality.
 */
export function greenRow(seqs: number[], green: number | null | undefined): number | null {
  if (!green) return null;
  const under = seqs.filter((s) => s <= green);
  return under.length ? Math.max(...under) : null;
}
