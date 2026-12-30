import { useState } from 'react';
import { Link, useSearchParams } from 'react-router';
import { Command, ErrorBox, Loading, runtimeName, Status, Who } from '../components/ui';
import { get, isApiError } from '../lib/api';
import { absoluteTime, isAgent, relativeTime } from '../lib/format';
import { useLoad } from '../lib/hooks';
import { useSession } from '../lib/session';
import { reviewAction, reviewWhy, type ReviewQueue } from '../lib/review';
import type { Draft, DraftList, HistoryResponse, Repo } from '../lib/types';
import { notOnServer } from './Sessions';
import { lineAt, principalName } from '../lib/version';

// Drafts grouped by who moves next, instead of tabs per state. GET /drafts
// lists one owner's drafts (yours by default), so "for me" as a reviewer is
// a later batch; another owner's drafts can be listed by name.

const SOON_MS = 3 * 86400_000;
/** How many drafts get a "behind main" count (one history request each). */
const BEHIND_MAX = 30;
const BEHIND_LIMIT = 100;

type Group = 'you' | 'others' | 'writing';

export interface Step {
  group: Group;
  text: string;
  tone?: 'r' | 'p' | 'g' | 'b' | 'y';
  href?: string;
}

/** What happens next for a live draft, from its state and what the signed-in key may do. */
export function nextStep(d: Draft, canMerge: boolean, mine: boolean): Step {
  const files = d.conflicts === 1 ? '1 file' : `${d.conflicts} files`;
  if (d.state === 'conflicted') return { group: mine ? 'you' : 'others', text: `Resolve ${files}`, tone: 'r', href: `/drafts/${d.draft_id}/conflicts` };
  if (d.state === 'mergeable') {
    return canMerge && mine
      ? { group: 'you', text: 'Ready to merge', tone: 'g', href: `/drafts/${d.draft_id}` }
      : { group: 'others', text: 'Waits for someone who can merge', tone: 'p' };
  }
  if (d.state === 'in_review') return { group: 'others', text: 'Waits for a review', tone: 'p' };
  if (d.rev === 0) return { group: 'writing', text: 'Nothing written yet' };
  if (isAgent(d.by)) {
    const tool = d.by?.agent_runtime ? runtimeName(d.by.agent_runtime) : 'The agent';
    return { group: 'writing', text: `${tool} has written r${d.rev}`, tone: 'b' };
  }
  if (mine && canMerge) return { group: 'you', text: `Merge r${d.rev} or keep writing`, tone: 'b', href: `/drafts/${d.draft_id}` };
  return { group: 'writing', text: mine ? `r${d.rev} written; someone who can merge takes it from here` : `Being written, r${d.rev}` };
}

const GROUPS: { id: Group; title: string }[] = [
  { id: 'you', title: 'Waiting for you' },
  { id: 'others', title: 'Waiting for someone else' },
  { id: 'writing', title: 'Still being written' },
];

function repoOf(d: Draft, repos: Repo[]): Repo | undefined {
  return repos.find((r) => d.paths.some((p) => p.startsWith(r.prefix)));
}

export function DraftsPage() {
  const { repo, repos, me, can } = useSession();
  const [params, setParams] = useSearchParams();
  const owner = params.get('owner') ?? '';
  const closed = params.get('closed') === '1';
  const forMe = params.get('for') === 'me' && can('review');
  const [ownerInput, setOwnerInput] = useState(owner);
  const mine = !owner || owner === me?.principal;

  const list = useLoad(
    (signal) =>
      // "For me" reads the review queue instead.
      forMe ? undefined : get<DraftList>('/drafts', { owner: owner || undefined, prefix: repo?.prefix, state: closed ? ['merged', 'abandoned', 'expired'] : undefined, limit: 100 }, signal),
    [owner, repo?.prefix, closed, forMe],
  );
  const behind = useLoad(
    (signal) => {
      const ds = list.data?.drafts ?? [];
      if (closed || ds.length === 0) return undefined;
      return Promise.all(
        ds.slice(0, BEHIND_MAX).map(async (d) => {
          const r = repoOf(d, repos);
          if (!r || d.base.ref !== 'main') return [d.draft_id, null] as const;
          const h = await get<HistoryResponse>('/history', { path: r.prefix, after: lineAt('main', d.base.seq), limit: BEHIND_LIMIT }, signal).catch(() => null);
          return [d.draft_id, h ? { n: h.entries.length, more: !!h.next_cursor, repo: r.prefix } : null] as const;
        }),
      ).then((x) => new Map(x));
    },
    [list.data, closed, repos],
  );

  function update(next: Record<string, string | null>) {
    const p = new URLSearchParams(params);
    for (const [k, v] of Object.entries(next)) {
      if (v === null || v === '') p.delete(k);
      else p.set(k, v);
    }
    setParams(p, { replace: true });
  }

  const drafts = list.data?.drafts ?? [];
  const canMerge = can('merge');
  const steps = new Map(drafts.map((d) => [d.draft_id, nextStep(d, canMerge, mine)]));

  return (
    <div>
      <div className="h-hd">
        <h1>Drafts</h1>
        <span className="h-m h-s">
          {forMe ? 'waiting for your review' : owner ? `of ${principalName(owner)}` : 'yours'}
          {repo ? ` in ${repo.prefix}` : ''}
        </span>
        <span className="r h-row">
          <span className="h-seg" role="group" aria-label="Whose drafts">
            {can('review') && (
              <button type="button" aria-pressed={forMe} onClick={() => update({ for: 'me', owner: null })}>
                For me
              </button>
            )}
            <button type="button" aria-pressed={!owner && !forMe} onClick={() => update({ owner: null, for: null })}>
              Mine
            </button>
            <button type="button" aria-pressed={!!owner && !forMe} onClick={() => update({ owner: ownerInput.trim() || null, for: null })}>
              Someone&rsquo;s
            </button>
          </span>
          <form
            className="h-row"
            onSubmit={(e) => {
              e.preventDefault();
              update({ owner: ownerInput.trim() || null, for: null });
            }}
          >
            <label className="sr-only" htmlFor="owner">
              Owner
            </label>
            <input id="owner" className="h-in mono" placeholder="user:alice" value={ownerInput} onChange={(e) => setOwnerInput(e.target.value)} />
          </form>
          {!forMe && (
            <label className="h-sel">
              <input type="checkbox" checked={closed} onChange={(e) => update({ closed: e.target.checked ? '1' : null })} /> Closed drafts
            </label>
          )}
        </span>
      </div>
      {forMe ? (
        <ReviewQueueList prefix={repo?.prefix} />
      ) : (
        <>
      <ErrorBox error={list.error} title="Could not list drafts" onRetry={list.reload} />
      {list.loading && !list.data && <Loading label="Reading drafts…" />}
      {list.data && drafts.length === 0 && (
        <div className="h-empty">
          <p>{closed ? 'No closed drafts here.' : 'No open drafts here.'}</p>
          {!closed && <Command text={`hum draft new "title" --paths ${repo?.prefix ?? repos[0]?.prefix ?? '/repo/'}`} />}
        </div>
      )}
      {drafts.length > 0 && !closed && (
        <div className="h-tablewrap">
          <table className="h-tbl">
            <thead>
              <tr>
                <th scope="col">Draft</th>
                <th scope="col">Next step</th>
                <th scope="col">Behind main</th>
                <th scope="col">Updated</th>
              </tr>
            </thead>
            {GROUPS.map((g) => {
              const rows = drafts.filter((d) => steps.get(d.draft_id)?.group === g.id);
              if (rows.length === 0) return null;
              return (
                <tbody key={g.id}>
                  <tr className="grp">
                    <th colSpan={4} scope="rowgroup">
                      {g.title}
                    </th>
                  </tr>
                  {rows.map((d) => {
                    const s = steps.get(d.draft_id)!;
                    const b = behind.data?.get(d.draft_id);
                    const soon = Date.parse(d.expires_at) - Date.now() < SOON_MS;
                    return (
                      <tr key={d.draft_id}>
                        <td>
                          <Link className="tt" to={`/drafts/${d.draft_id}`}>
                            {d.title || d.draft_id}
                          </Link>
                          <div className="h-m h-s">
                            <Who by={d.by} principal={d.owner} suffix={`, ${d.paths.join(' ')}`} />
                          </div>
                        </td>
                        <td>
                          {s.href ? (
                            <Link to={s.href}>
                              <Status tone={s.tone}>{s.text}</Status>
                            </Link>
                          ) : (
                            <Status tone={s.tone}>{s.text}</Status>
                          )}
                          {soon && (
                            <div>
                              <Status tone="y">
                                <span title={absoluteTime(d.expires_at)}>Expires {relativeTime(d.expires_at)}</span>
                              </Status>
                            </div>
                          )}
                        </td>
                        <td className="h-m h-s">{b ? (b.n === 0 ? 'up to date' : `${b.n}${b.more ? '+' : ''} in ${b.repo}`) : ''}</td>
                        <td className="h-m h-s">{relativeTime(d.last_active_at ?? d.updated_at)}</td>
                      </tr>
                    );
                  })}
                </tbody>
              );
            })}
          </table>
        </div>
      )}
      {drafts.length > 0 && closed && (
        <div className="h-tablewrap">
          <table className="h-tbl">
            <thead>
              <tr>
                <th scope="col">Draft</th>
                <th scope="col">How it ended</th>
                <th scope="col">Closed</th>
              </tr>
            </thead>
            <tbody>
              {drafts.map((d) => (
                <tr key={d.draft_id}>
                  <td>
                    <Link className="tt" to={`/drafts/${d.draft_id}`}>
                      {d.title || d.draft_id}
                    </Link>
                    <div className="h-m h-s">
                      <Who by={d.by} principal={d.owner} suffix={`, ${d.paths.join(' ')}`} />
                    </div>
                  </td>
                  <td className="h-s">
                    {d.state === 'merged' && d.merged_seq ? (
                      <>
                        Merged as <Link to={`/main/${d.merged_seq}`}>main@{d.merged_seq}</Link>
                      </>
                    ) : (
                      d.state.replace(/_/g, ' ')
                    )}
                    {d.state !== 'merged' && d.restore_until && Date.parse(d.restore_until) > Date.now() && (
                      <div className="h-m">can be restored until {absoluteTime(d.restore_until)}</div>
                    )}
                  </td>
                  <td className="h-m h-s">{relativeTime(d.closed_at ?? d.updated_at)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {list.data?.next_cursor && <p className="h-m h-s h-pad">Showing the first 100.</p>}
        </>
      )}
      {!forMe && <p className="h-m h-s h-pad">
        &ldquo;Behind main&rdquo; counts only versions of main in the draft&rsquo;s own repo since its base. Drafts expire after 14 days without activity; the
        warning shows in the last 3 days.
      </p>}
    </div>
  );
}

/** "For me": drafts of others waiting for this reviewer's decision (GET /review-queue, D53). */
function ReviewQueueList({ prefix }: { prefix?: string }) {
  const [all, setAll] = useState(false);
  const q = useLoad((signal) => get<ReviewQueue>('/review-queue', { prefix, state: all ? 'all' : undefined, limit: 100 }, signal), [prefix, all]);
  if (notOnServer(q.error) || (isApiError(q.error) && q.error.status === 404)) {
    return <p className="h-empty h-m">This server does not list drafts by reviewer yet (great-asy/hum#286).</p>;
  }
  return (
    <div>
      <ErrorBox error={q.error} title="Could not list drafts for review" onRetry={q.reload} />
      {q.loading && !q.data && <Loading label="Reading your review queue…" />}
      <label className="h-sel h-pad">
        <input type="checkbox" checked={all} onChange={(e) => setAll(e.target.checked)} /> Also drafts I have decided on
      </label>
      {q.data && q.data.items.length === 0 && <p className="h-empty">Nothing waits for your review.</p>}
      {q.data && q.data.items.length > 0 && (
        <div className="h-tablewrap">
          <table className="h-tbl">
            <thead>
              <tr>
                <th scope="col">Draft</th>
                <th scope="col">Waiting for you</th>
                <th scope="col">Updated</th>
              </tr>
            </thead>
            <tbody>
              {q.data.items.map((it) => (
                <tr key={it.draft.draft_id}>
                  <td>
                    <Link className="tt" to={`/drafts/${it.draft.draft_id}`}>
                      {it.draft.title || it.draft.draft_id}
                    </Link>
                    <div className="h-m h-s">
                      <Who by={it.draft.by} principal={it.draft.owner} suffix={`, ${it.draft.paths.join(' ')}`} />
                    </div>
                  </td>
                  <td>
                    {it.files === 0 ? (
                      <Status>no files to review</Status>
                    ) : it.to_review.length > 0 ? (
                      <Link to={`/drafts/${it.draft.draft_id}`}>
                        <Status tone="p">{reviewAction(it)}</Status>
                      </Link>
                    ) : (
                      <Status>decided</Status>
                    )}
                    <div className="h-m h-s">{reviewWhy(it)}</div>
                  </td>
                  <td className="h-m h-s">{relativeTime(it.draft.last_active_at ?? it.draft.updated_at)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {q.data?.next_cursor && <p className="h-m h-s h-pad">Showing the first 100.</p>}
    </div>
  );
}
