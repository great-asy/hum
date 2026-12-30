import { useEffect } from 'react';
import { Link } from 'react-router';
import { AgentsNow, RecentActivity } from '../components/Live';
import { Command, Empty, ErrorBox, Loading, Status, Who } from '../components/ui';
import { greenRow, healthLine, type RepoHealth } from '../lib/checks';
import { relativeTime } from '../lib/format';
import { useSession } from '../lib/session';
import { useTodo } from '../lib/todo';
import type { Draft } from '../lib/types';

// Home: what needs you first (failing checks on main and on your drafts,
// your conflicted drafts), then your drafts that wait on someone else.
// Reviews waiting on you need a list-by-reviewer endpoint (batch 3), and
// "agents working now" needs sessions (#197): neither is shown.

export function HomePage() {
  const { repo, repos, reposLoaded, can } = useSession();
  const todo = useTodo();
  const n = todo.todos.length;
  const { reload } = todo;
  // The provider lives in the shell; read again each time Home is opened.
  useEffect(() => reload(), [reload]);
  const checked = todo.health.some((h) => h.green || h.versions.some((v) => v.latest.length > 0));

  if (reposLoaded && repos.length === 0) {
    return <Empty title="No repos you can read">Your key covers no repo root. Ask an admin for a key on a repo, for example /demo/.</Empty>;
  }

  return (
    <div className="h-g2">
      <div>
        <div className="h-hd">
          <h1>{todo.error && n === 0 ? 'Could not read what needs you' : todo.loading && n === 0 ? 'Reading what needs you' : n === 0 ? 'Nothing needs you' : n === 1 ? '1 thing needs you' : `${n} things need you`}</h1>
          {repo && <span className="h-m h-s">in {repo.prefix}</span>}
        </div>
        <ErrorBox error={todo.error} title="Could not read your drafts" onRetry={todo.reload} />
        {todo.loading && n === 0 ? (
          <Loading label="Reading main and your drafts…" />
        ) : todo.error && n === 0 ? null : n === 0 ? (
          <div className="h-empty">
            <p>
              Your drafts have no conflicts{checked ? ', no failing checks, and no check fails on main in the repos you can see' : ''}.
              {!checked && ' This server reports no checks, so failing checks cannot show up here.'}
            </p>
            {can('review') && !todo.queueKnown && !todo.queueError && (
              <p className="h-m h-s">Reviews waiting on you show up here on servers that list drafts by reviewer.</p>
            )}
          </div>
        ) : (
          <ul className="h-todo">
            {todo.todos.map((t) => (
              <li key={t.key}>
                <span className="k">
                  <Status tone={t.kind === 'Review' ? 'p' : 'r'}>{t.kind}</Status>
                </span>
                <div>
                  <Link className="tt" to={t.href}>
                    {t.title}
                  </Link>
                  <p className="h-m h-s">
                    {t.draft?.by && (
                      <>
                        <Who by={t.draft.by} />{' '}
                      </>
                    )}
                    {t.why}
                  </p>
                </div>
                <Link className={`h-b${t.kind === 'Resolve' || t.kind === 'Review' ? ' pri' : ''}`} to={t.href}>
                  {t.action}
                </Link>
              </li>
            ))}
          </ul>
        )}

        {todo.queueError ? <p className="h-m h-s h-red">Could not read the drafts waiting for your review; the list above may be missing some.</p> : null}
        {todo.queueMore && <p className="h-m h-s">Showing the first 50 reviews; the rest are under Drafts, For me.</p>}
        <div className="h-hd">
          <h2 className="h-h3">Yours, waiting on others</h2>
          <Link className="r h-s" to="/drafts">
            All drafts
          </Link>
        </div>
        {todo.waiting.length === 0 ? (
          !todo.loading && (
            <div className="h-empty">
              <p className="h-m">No other open drafts of yours. Start one from your terminal:</p>
              <Command text={`hum draft new "title" --paths ${repo?.prefix ?? repos[0]?.prefix ?? '/repo/'}`} />
            </div>
          )
        ) : (
          <ul className="h-todo flat">
            {todo.waiting.map((d) => (
              <li key={d.draft_id}>
                <span className="h-m h-s">{relativeTime(d.last_active_at ?? d.updated_at)}</span>
                <div>
                  <Link className="tt" to={`/drafts/${d.draft_id}`}>
                    {d.title || d.draft_id}
                  </Link>
                  <p className="h-m h-s">{waitingWhy(d)}</p>
                </div>
                <span className="h-m h-s">{d.rev === 0 ? 'not submitted' : `r${d.rev}`}</span>
              </li>
            ))}
          </ul>
        )}
      </div>
      <aside className="h-side">
        <div>
          <h3>Verified main</h3>
          {todo.health.length === 0 && !todo.loading && <p className="h-m h-s">No repo to show.</p>}
          {todo.health.map((h) => (
            <HealthRow key={h.repo.name} h={h} />
          ))}
          {todo.health.some((h) => h.versions.length > 0) && (
            <p className="h-legend" aria-hidden="true">
              <span>
                <i className="p" /> passed
              </span>
              <span>
                <i className="x" /> failed
              </span>
              <span>
                <i className="u" /> not checked
              </span>
              <span className="h-m">oldest left</span>
            </p>
          )}
          {todo.health.length > 0 && !todo.health.some((h) => h.green) && (
            <p className="h-m h-s h-note">This server does not report checks yet, so no version is marked as verified.</p>
          )}
        </div>
        <div>
          <h3>Active agents</h3>
          <AgentsNow />
        </div>
        <div>
          <h3>Recently</h3>
          <RecentActivity prefix={repo?.prefix} />
        </div>
      </aside>
    </div>
  );
}

function waitingWhy(d: Draft): string {
  if (d.rev === 0) return 'Opened, nothing written yet.';
  switch (d.state) {
    case 'in_review':
      return 'Waiting for a review.';
    case 'mergeable':
      return 'Ready to merge.';
    case 'open':
      return `r${d.rev} written, not merged yet.`;
    default:
      return d.state.replace(/_/g, ' ');
  }
}

/** p = passed (or at or below the green line), x = failed, u = not checked. */
function tickState(v: RepoHealth['versions'][number]): 'p' | 'x' | 'u' {
  if (v.state === 'fail') return 'x';
  if (v.verified || v.state === 'pass') return 'p';
  return 'u';
}

/** One repo: a line of text and a strip of its last versions, oldest left. */
function HealthRow({ h }: { h: RepoHealth }) {
  const { setRepo } = useSession();
  const line = healthLine(h);
  const vs = [...h.versions].reverse();
  const green = greenRow(vs.map((v) => v.seq), h.green?.seq) ?? 0;
  const label = `${h.repo.prefix}: last ${vs.length} versions, ${vs.filter((v) => v.state === 'pass' || v.verified).length} passed, ${vs.filter((v) => v.state === 'fail').length} failed`;
  return (
    <div className="h-gr">
      <div className="h-row">
        <Link className="mono" to="/main" onClick={() => setRepo(h.repo.name)}>
          {h.repo.prefix}
        </Link>
        <span className={`h-s ${line.cls === 'r' ? 'h-red' : 'h-m'}`}>{line.text}</span>
      </div>
      {vs.length > 0 && (
        <div className="h-ticks" role="img" aria-label={label}>
          {vs.map((v) => {
            const st = tickState(v);
            return (
              <i
                key={v.seq}
                title={`main@${v.seq}: ${st === 'x' ? 'failed' : st === 'p' ? 'passed' : 'not checked'}${v.seq === green ? ', newest verified' : ''}`}
                className={[st, v.seq === green ? 'h' : ''].filter(Boolean).join(' ')}
              />
            );
          })}
        </div>
      )}
    </div>
  );
}
