import { Link } from 'react-router';
import { activityBy, targetOf, verbOf, type ActivityList } from '../lib/activity';
import { get } from '../lib/api';
import { plural, relativeTime } from '../lib/format';
import { useLoad } from '../lib/hooks';
import type { AgentSessionList } from '../lib/types';
import { notOnServer } from '../pages/Sessions';
import { initials, runtimeName, Who } from './ui';

// Home, batch 2: agents working now (GET /sessions?state=active) and what
// happened lately (GET /activity). Both are placeholders (503) on servers
// without the v0.3 endpoints; the panels then say so in one line.

/** What "Recently" shows: work by people and agents, not check reports or housekeeping. */
export const RECENT_TYPES = [
  'changeset.merged',
  'draft.created',
  'draft.revised',
  'draft.conflict',
  'draft.state_changed',
  'thread.created',
  'comment.added',
  'thread.state_changed',
  'note.created',
  'ref.green_advanced',
  'import.completed',
  'export.completed',
];

/** A session counts as working when it was used within this window. */
const WORKING_MS = 2 * 3600_000;

export function AgentsNow() {
  const list = useLoad((signal) => get<AgentSessionList>('/sessions', { state: 'active', limit: 20 }, signal), []);
  if (notOnServer(list.error)) return <p className="h-m h-s">This server does not list agent sessions yet.</p>;
  if (list.error) return <p className="h-m h-s">Could not read the sessions.</p>;
  if (!list.data) return null;
  const now = Date.now();
  const busy = list.data.sessions.filter((s) => s.last_used_at && now - Date.parse(s.last_used_at) < WORKING_MS);
  if (busy.length === 0) return <p className="h-m h-s">None of the agent sessions you can see was used in the last 2 hours.</p>;
  return (
    <ul className="h-live">
      {busy.slice(0, 6).map((s) => (
        <li key={`${s.principal} ${s.session_id}`}>
          <span className="h-av ag" aria-hidden="true">
            {initials(s.runtime || s.model || 'agent')}
          </span>
          <div>
            <Link to={`/sessions/${encodeURIComponent(s.session_id)}?principal=${encodeURIComponent(s.principal)}`}>
              {s.runtime ? runtimeName(s.runtime) : 'Agent'} for {(s.on_behalf_of || s.principal).replace(/^[a-z]+:/, '')}
            </Link>
            <p className="h-m h-s">
              used {relativeTime(s.last_used_at)}; in this session {plural(s.counts.revisions, 'revision')}
              {s.counts.merges ? `, ${plural(s.counts.merges, 'merge')}` : ''}
            </p>
          </div>
        </li>
      ))}
    </ul>
  );
}

export function RecentActivity({ prefix }: { prefix?: string }) {
  // Check reports come one per check per version and would push everything else off the list;
  // they show on Main and on the change page instead.
  const list = useLoad((signal) => get<ActivityList>('/activity', { prefix, types: RECENT_TYPES, limit: 12 }, signal), [prefix]);
  if (notOnServer(list.error)) return <p className="h-m h-s">This server does not have an activity feed yet.</p>;
  if (list.error) return <p className="h-m h-s">Could not read the activity.</p>;
  if (!list.data) return null;
  if (list.data.items.length === 0) return <p className="h-m h-s">Nothing yet.</p>;
  return (
    <ul className="h-act">
      {list.data.items.map((it) => {
        const target = targetOf(it);
        const text = it.title || target?.name;
        return (
          <li key={it.id}>
            <Who by={activityBy(it.actor)} suffix={` ${verbOf(it.type)}`} />
            {text && <p className="h-s">{target ? <Link to={target.href}>{text}</Link> : text}</p>}
            <p className="h-m h-s">
              {it.repo ? `/${it.repo}/, ` : ''}
              {relativeTime(it.at)}
            </p>
          </li>
        );
      })}
    </ul>
  );
}
