import { useState } from 'react';
import { Link, useParams, useSearchParams } from 'react-router';
import { Empty, ErrorBox, initials, Loading, runtimeName, Status } from '../components/ui';
import { get, isApiError } from '../lib/api';
import { absoluteTime, plural, relativeTime } from '../lib/format';
import { useLoad } from '../lib/hooks';
import type { AgentSession, AgentSessionList, SessionTimeline, SessionTimelineEntry } from '../lib/types';
import { principalName } from '../lib/version';

// Sessions (batch 2, #197 / D51): what one agent session did, from getting
// its key to merging, on one timeline. Refused actions get their own lane:
// they are what is most worth a look. Until a server implements the
// endpoints they answer 503, and the page says so.

/** A 503 from an endpoint the server has as a placeholder only. */
export function notOnServer(e: unknown): boolean {
  return isApiError(e) && e.status === 503 && /not enabled on this server/i.test(e.message);
}

export function NotOnServer({ what }: { what: string }) {
  return (
    <div className="h-empty">
      <p>
        <b>This server does not have {what} yet.</b>
      </p>
      <p className="h-m h-s">The page is ready; it fills in once humd implements the endpoints (great-asy/hum#272).</p>
    </div>
  );
}

function agentName(s: AgentSession): string {
  return s.runtime ? runtimeName(s.runtime) : s.model || 'Agent';
}

function forWhom(s: AgentSession): string {
  return principalName(s.on_behalf_of || s.principal);
}

/** One line per session in the list. */
function summary(s: AgentSession): string {
  const c = s.counts;
  const done = c.drafts === 0 && c.revisions === 0 ? 'nothing written yet' : `${plural(c.revisions, 'revision')}${c.merges ? `, ${plural(c.merges, 'merge')}` : ''}`;
  // "active" only says a key still works, not that the agent is busy.
  return s.state === 'active' ? `key valid, ${done}` : `ended, ${done}`;
}

/** Ids shared by several principals before v0.3 need the principal to be read. */
function sessionHref(s: AgentSession): string {
  return `/sessions/${encodeURIComponent(s.session_id)}?principal=${encodeURIComponent(s.principal)}`;
}

export function SessionsPage() {
  const { id } = useParams();
  const [params] = useSearchParams();
  const who = params.get('principal') ?? '';
  const [state, setState] = useState<'active' | ''>('');
  const list = useLoad((signal) => get<AgentSessionList>('/sessions', { state: state || undefined, limit: 100 }, signal), [state]);
  const off = notOnServer(list.error);

  return (
    <div className="h-ses">
      <div>
        <div className="h-hd">
          <h1>Sessions</h1>
          <span className="r h-seg" role="group" aria-label="Which sessions">
            <button type="button" aria-pressed={state === ''} onClick={() => setState('')}>
              All
            </button>
            <button type="button" aria-pressed={state === 'active'} onClick={() => setState('active')}>
              Active
            </button>
          </span>
        </div>
        {off ? null : <ErrorBox error={list.error} title="Could not list sessions" onRetry={list.reload} />}
        {list.loading && !list.data && <Loading label="Reading sessions…" />}
        {list.data && list.data.sessions.length === 0 && <p className="h-m h-s">No agent sessions you can see.</p>}
        {list.data?.next_cursor && <p className="h-m h-s">Showing the 100 used most recently.</p>}
        <ul className="h-sl">
          {(list.data?.sessions ?? []).map((s) => (
            <li key={`${s.principal} ${s.session_id}`} className={s.session_id === id && (!who || who === s.principal) ? 'on' : undefined}>
              <Link to={sessionHref(s)}>
                <span className="h-av ag" aria-hidden="true">
                  {initials(s.runtime || s.model || 'agent')}
                </span>
                <span>
                  <b className="mono">{s.session_id}</b>
                  <span className="h-m h-s">
                    {' '}
                    {agentName(s)} for {forWhom(s)}
                  </span>
                  <span className="h-m h-s d">
                    {summary(s)}
                    {s.counts.denied ? (
                      <>
                        , <span className="h-red">{plural(s.counts.denied, 'refusal')}</span>
                      </>
                    ) : null}
                    {s.last_used_at ? `, ${relativeTime(s.last_used_at)}` : ''}
                  </span>
                </span>
              </Link>
            </li>
          ))}
        </ul>
      </div>
      <div>{off ? <NotOnServer what="agent sessions" /> : id ? <SessionDetail key={`${who} ${id}`} id={id} principal={who} /> : list.data && <Empty title="Pick a session">Its keys, drafts and timeline show here.</Empty>}</div>
    </div>
  );
}

type Lane = 'write' | 'merge' | 'talk' | 'denied' | 'other';

/** Which lane an audit action belongs to. */
export function laneOf(e: Pick<SessionTimelineEntry, 'action' | 'result'>): Lane {
  if (e.result === 'denied') return 'denied';
  if (e.action === 'draft.merge') return 'merge';
  if (e.action.startsWith('thread.') || e.action.startsWith('comment.') || e.action.startsWith('note.')) return 'talk';
  if (e.action.startsWith('draft.')) return 'write';
  return 'other';
}

const LANES: { id: Lane; label: string }[] = [
  { id: 'write', label: 'Writes' },
  { id: 'merge', label: 'Merges' },
  { id: 'talk', label: 'Comments' },
  { id: 'denied', label: 'Refused' },
];

/** What an audit action did, and what was tried when it was refused. */
const WHAT: Record<string, [done: string, tried: string]> = {
  'draft.create': ['Opened a draft', 'open a draft'],
  'draft.changes': ['Wrote to the draft', 'write to the draft'],
  'draft.rebase': ['Synced the draft with main', 'sync the draft with main'],
  'draft.resolve': ['Resolved conflicts', 'resolve conflicts'],
  'draft.merge': ['Merged', 'merge'],
  'draft.abandon': ['Abandoned the draft', 'abandon the draft'],
  'draft.restore': ['Restored the draft', 'restore the draft'],
  'draft.scope': ['Changed the draft scope', 'change the draft scope'],
  'draft.follow': ['Followed another draft', 'follow another draft'],
  'draft.unstack': ['Unstacked the draft', 'unstack the draft'],
  'draft.expire': ['The draft expired', 'expire the draft'],
  'thread.create': ['Started a discussion', 'start a discussion'],
  'thread.resolve': ['Resolved a discussion', 'resolve a discussion'],
  'thread.reopen': ['Reopened a discussion', 'reopen a discussion'],
  'comment.add': ['Commented', 'comment'],
  'comment.edit': ['Edited a comment', 'edit a comment'],
  'comment.delete': ['Deleted a comment', 'delete a comment'],
  'note.create': ['Added a note', 'add a note'],
  'note.delete': ['Deleted a note', 'delete a note'],
  'key.issue': ['Issued a key', 'issue a key'],
  'key.revoke': ['Revoked a key', 'revoke a key'],
};

/** "Merged", or for a refusal "Refused: merge". */
export function describe(e: Pick<SessionTimelineEntry, 'action' | 'result'>): string {
  const w = WHAT[e.action];
  if (e.result === 'denied') return `Refused: ${w ? w[1] : e.action}`;
  return w ? w[0] : e.action;
}

function TargetLink({ target }: { target: string }) {
  const draft = /^draft\/(d_[0-9A-Z]{26})/.exec(target);
  if (draft) return <Link to={`/drafts/${draft[1]}`}>{target}</Link>;
  const main = /^main@(\d+)$/.exec(target);
  if (main) return <Link to={`/main/${main[1]}`}>{target}</Link>;
  return <span>{target}</span>;
}

function SessionDetail({ id, principal }: { id: string; principal: string }) {
  const s = useLoad((signal) => get<AgentSession>(`/sessions/${encodeURIComponent(id)}`, { principal: principal || undefined }, signal), [id, principal]);
  const tl = useLoad((signal) => get<SessionTimeline>(`/sessions/${encodeURIComponent(id)}/timeline`, { limit: 200 }, signal), [id]);
  if (notOnServer(s.error)) return <NotOnServer what="agent sessions" />;
  if (s.error) {
    return isApiError(s.error) && s.error.status === 404 ? (
      <Empty title="No session you can see by that id">It may belong to someone else, or the id may be wrong.</Empty>
    ) : (
      <ErrorBox error={s.error} title="Could not read the session" onRetry={s.reload} />
    );
  }
  if (!s.data) return <Loading label="Reading the session…" />;
  const x = s.data;
  const entries = tl.data?.entries ?? [];
  const live = x.keys.filter((k) => !k.revoked_at && (!k.expires_at || Date.parse(k.expires_at) > Date.now()));
  const key = live[0] ?? x.keys[0];
  const drawn = entries.filter((e) => laneOf(e) !== 'other');
  const times = drawn.map((e) => Date.parse(e.at)).filter((t) => !Number.isNaN(t));
  const t0 = times.length ? Math.min(...times) : 0;
  const t1 = times.length ? Math.max(...times) : 0;
  const span = Math.max(t1 - t0, 60_000);
  const pos = (at: string) => `${(((Date.parse(at) - t0) / span) * 96 + 2).toFixed(2)}%`;
  // Spans or lists that cross a day show the date too.
  const days = new Set(entries.map((e) => new Date(e.at).toDateString())).size > 1;
  // A session of a few minutes needs seconds, or the axis reads 02:03, 02:04, 02:04.
  const short = span < 10 * 60_000;
  const fmt = (t: number) =>
    days
      ? new Date(t).toLocaleString([], { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })
      : new Date(t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: short ? '2-digit' : undefined });

  return (
    <div>
      <div className="h-hd">
        <h2>
          {agentName(x)} for {forWhom(x)}
        </h2>
        <span className="h-v">{x.session_id}</span>
        <span className="r">{x.state === 'active' ? <Status tone="b">active</Status> : <Status>ended</Status>}</span>
      </div>
      <p className="h-m h-s">
        {key && live.length > 0 ? (
          <>
            Its key can {key.ops.join(', ')} under <span className="mono">{key.paths.join(' ')}</span>
            {key.ops.includes('merge') ? '' : ', cannot merge'}
            {x.expires_at ? `, and ends ${relativeTime(x.expires_at)}` : ''}.
          </>
        ) : key ? (
          <>
            Its key could {key.ops.join(', ')} under <span className="mono">{key.paths.join(' ')}</span>; no key of the session works any more.
          </>
        ) : (
          'You cannot see its keys.'
        )}{' '}
        {x.ticket ? `Ticket ${x.ticket}. ` : ''}First seen {relativeTime(x.first_seen_at)}.
      </p>
      <p className="h-s">
        {plural(x.counts.drafts, 'draft')}, {plural(x.counts.revisions, 'revision')}, {plural(x.counts.merges, 'merge')}, {plural(x.counts.conflicts, 'conflict')},{' '}
        {plural(x.counts.comments, 'comment')}
        {x.counts.denied ? (
          <>
            , <span className="h-red">{plural(x.counts.denied, 'refused action')}</span>
          </>
        ) : null}
        .
      </p>
      {(x.drafts?.length || x.merges?.length) ? (
        <p className="h-s h-m h-chips">
          {x.drafts?.map((d) => (
            <Link key={d} className="h-v" to={`/drafts/${d}`}>
              {d}
            </Link>
          ))}{' '}
          {x.merges?.map((m) => (
            <Link key={m} className="h-v" to={`/main/${m.replace(/^main@/, '')}`}>
              {m}
            </Link>
          ))}
        </p>
      ) : null}

      <ErrorBox error={tl.error} title="Could not read the timeline" onRetry={tl.reload} />
      {tl.loading && !tl.data && <Loading label="Reading the timeline…" />}
      {entries.length > 0 && (
        <>
          {drawn.length > 0 && <div className="h-lanes" role="img" aria-label={`${drawn.length} actions between ${fmt(t0)} and ${fmt(t1)}`}>
            {LANES.map((l) => (
              <div key={l.id} className="h-lane">
                <span>{l.label}</span>
                <div className={`tr ${l.id}`}>
                  {drawn
                    .filter((e) => laneOf(e) === l.id)
                    .map((e) => (
                      <i key={e.audit_id} style={{ left: pos(e.at) }} title={`${absoluteTime(e.at)}: ${describe(e)}`} />
                    ))}
                </div>
              </div>
            ))}
            <div className="h-axis">
              <span>{fmt(t0)}</span>
              <span>{fmt(t0 + span / 2)}</span>
              <span>{fmt(t0 + span)}</span>
            </div>
          </div>}
          <ul className="h-tl">
            {entries.map((e) => (
              <li key={e.audit_id} className={e.result === 'denied' ? 'bad' : undefined}>
                <time dateTime={e.at} title={absoluteTime(e.at)}>
                  {fmt(Date.parse(e.at))}
                </time>
                <div>
                  {e.result === 'denied' ? <Status tone="r">{describe(e)}</Status> : describe(e)} <TargetLink target={e.target} />
                  {e.error_code && <span className="h-m h-s"> {e.error_code}</span>}
                </div>
              </li>
            ))}
          </ul>
          {tl.data?.next_cursor && <p className="h-m h-s h-pad">Showing the newest actions; older ones are not loaded.</p>}
        </>
      )}
      {tl.data && entries.length === 0 && <p className="h-m h-s">{tl.data.next_cursor ? 'None of its newest actions are ones you can see.' : 'No actions you can see yet.'}</p>}
    </div>
  );
}
