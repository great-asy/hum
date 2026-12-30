// "Things that need you" for the home page and the count in the nav. Batch 1
// covers what the current API can answer: your conflicted drafts, failing
// checks on your drafts, and failing checks on main in the repos in scope.
// Reviews waiting on you need a list-by-reviewer endpoint that does not
// exist yet.

import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from 'react';
import { get, isApiError } from './api';
import { notOnServer } from '../pages/Sessions';
import { isFailing, latestPerCheck, loadGreen, loadRepoHealth, type RepoHealth } from './checks';
import { useSession } from './session';
import { reviewAction, reviewWhy, type ReviewQueue } from './review';
import type { AttestationList, Draft, DraftList } from './types';

export interface Todo {
  key: string;
  kind: 'Fix' | 'Resolve' | 'Review';
  title: string;
  why: string;
  href: string;
  action: string;
  /** Agent-written drafts show an agent avatar. */
  draft?: Draft;
}

export interface TodoState {
  loading: boolean;
  error: unknown;
  todos: Todo[];
  /** Your live drafts that are not waiting on you. */
  waiting: Draft[];
  health: RepoHealth[];
  /** The server answered the review queue (D53), so reviews are part of the list. */
  queueKnown?: boolean;
  /** The queue could not be read this time (not a missing feature). */
  queueError?: unknown;
  /** More reviews than the first page. */
  queueMore?: boolean;
  reload: () => void;
}

const TodoContext = createContext<TodoState | null>(null);

const HEALTH_VERSIONS = 8;
const MAX_DRAFT_CHECKS = 20;

/** A read the key may not make, or a feature this server lacks, counts as nothing to show; other errors surface. */
function quiet<T>(fallback: T): (e: unknown) => T {
  return (e: unknown) => {
    if (isApiError(e) && [403, 404, 503].includes(e.status)) return fallback;
    throw e;
  };
}

export function TodoProvider({ children }: { children: ReactNode }) {
  const { repo, repos, me, can } = useSession();
  const [tick, setTick] = useState(0);
  const [state, setState] = useState<Omit<TodoState, 'reload'>>({ loading: true, error: undefined, todos: [], waiting: [], health: [] });
  const inScope = useMemo(() => (repo ? [repo] : repos), [repo, repos]);

  useEffect(() => {
    if (!me) return;
    const ctl = new AbortController();
    const { signal } = ctl;
    setState((s) => ({ ...s, loading: true, error: undefined }));
    (async () => {
      const [drafts, green, queue] = await Promise.all([
        get<DraftList>('/drafts', { prefix: repo?.prefix, limit: 50 }, signal),
        loadGreen(signal),
        // Drafts waiting for this reviewer (D53); a key without review or a server without the route has none.
        // A queue that fails does not take Home down; only a server without the route counts as "none".
        can('review')
          ? get<ReviewQueue>('/review-queue', { prefix: repo?.prefix, limit: 50 }, signal).catch((e: unknown) =>
              notOnServer(e) || (isApiError(e) && e.status === 404) ? null : ({ failed: e } as const),
            )
          : Promise.resolve(null),
      ]);
      const health = (
        await Promise.all(inScope.map((r) => loadRepoHealth(r, green.get(r.name) ?? null, HEALTH_VERSIONS, signal).catch(quiet(null))))
      ).filter((h): h is RepoHealth => h !== null);

      const todos: Todo[] = [];
      for (const h of health) {
        for (const f of h.failing) {
          todos.push({
            key: `main:${h.repo.name}:${f.check}`,
            kind: 'Fix',
            title: `${f.check} fails on ${h.repo.prefix} since main@${f.since}`,
            why: h.green
              ? `Everything in ${h.repo.prefix} after main@${h.green.seq} is unverified until this passes.`
              : `No version of ${h.repo.prefix} has passed its checks yet.`,
            href: `/main/${f.seq}`,
            action: 'Open change',
          });
        }
      }

      const live = drafts.drafts;
      const conflicted = live.filter((d) => d.state === 'conflicted');
      for (const d of conflicted) {
        todos.push({
          key: `conflict:${d.draft_id}`,
          kind: 'Resolve',
          title: d.title || d.draft_id,
          why: `Your draft and main changed the same lines since main@${d.base.seq}.`,
          href: `/drafts/${d.draft_id}/conflicts`,
          action: d.conflicts === 1 ? 'Resolve 1 file' : `Resolve ${d.conflicts} files`,
          draft: d,
        });
      }

      const others = live.filter((d) => d.state !== 'conflicted');
      const checked = others.filter((d) => d.rev > 0).slice(0, MAX_DRAFT_CHECKS);
      const evidence = await Promise.all(
        checked.map((d) =>
          get<AttestationList>(`/drafts/${d.draft_id}/attestations`, undefined, signal)
            .then((r) => latestPerCheck(r.attestations.filter((a) => a.current)))
            .catch(quiet([])),
        ),
      );
      const failingDrafts = new Set<string>();
      checked.forEach((d, i) => {
        const bad = evidence[i]!.filter(isFailing);
        if (!bad.length) return;
        failingDrafts.add(d.draft_id);
        const names = bad.map((a) => a.check).join(', ');
        const summary = bad[0]!.summary;
        todos.push({
          key: `check:${d.draft_id}`,
          kind: 'Fix',
          title: d.title || d.draft_id,
          why: `${names} failed on r${d.rev}${summary ? `: ${summary}` : '.'}`,
          href: `/drafts/${d.draft_id}`,
          action: 'Open draft',
          draft: d,
        });
      });

      const q = queue && 'items' in queue ? queue : null;
      for (const it of q?.items ?? []) {
        todos.push({
          key: `review:${it.draft.draft_id}`,
          kind: 'Review',
          title: it.draft.title || it.draft.draft_id,
          why: reviewWhy(it),
          href: `/drafts/${it.draft.draft_id}`,
          action: reviewAction(it),
          draft: it.draft,
        });
      }

      const waiting = others.filter((d) => !failingDrafts.has(d.draft_id));
      if (!signal.aborted) setState({ loading: false, error: undefined, todos, waiting, health, queueKnown: q !== null, queueError: queue && 'failed' in queue ? queue.failed : undefined, queueMore: !!q?.next_cursor });
    })().catch((error: unknown) => {
      if (!signal.aborted) setState({ loading: false, error, todos: [], waiting: [], health: [] });
    });
    return () => ctl.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [me, repo, inScope, tick]);

  const reload = useCallback(() => setTick((t) => t + 1), []);
  const value = useMemo<TodoState>(() => ({ ...state, reload }), [state, reload]);
  return <TodoContext.Provider value={value}>{children}</TodoContext.Provider>;
}

export function useTodo(): TodoState {
  const t = useContext(TodoContext);
  if (!t) throw new Error('useTodo outside TodoProvider');
  return t;
}
