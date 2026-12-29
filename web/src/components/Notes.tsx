import { useState } from 'react';
import { get, isApiError, request } from '../lib/api';
import { absoluteTime, relativeTime } from '../lib/format';
import { useIdempotencyKey, useLoad } from '../lib/hooks';
import { useSession } from '../lib/session';
import type { Repo, VersionNote, VersionNoteList } from '../lib/types';
import { notOnServer } from '../pages/Sessions';
import { actorBy } from './Threads';
import { ErrorBox, Who } from './ui';

// Notes on a version of main (batch 2, #197 / D51): a short remark about a
// part of main@N that agents read before they branch from it. Writing one
// needs write on its prefix; humd decides.

export function VersionNotes({ seq, repos }: { seq: number; repos: Repo[] }) {
  const { can, me } = useSession();
  const list = useLoad(
    (signal) =>
      repos.length
        ? Promise.all(repos.map((r) => get<VersionNoteList>('/notes', { path: r.prefix, from_seq: seq, to_seq: seq, limit: 50 }, signal))).then((ls) => {
            const seen = new Set<string>();
            const notes = ls.flatMap((l) => l.notes).filter((n) => !seen.has(n.note_id) && !!seen.add(n.note_id));
            return { notes, more: ls.some((l) => !!l.next_cursor) };
          })
        : undefined,
    // A new array each render; the prefixes are what matter.
    [seq, repos.map((r) => r.prefix).join(',')],
  );
  const [prefix, setPrefix] = useState(repos[0]?.prefix ?? '/');
  const [body, setBody] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const postIdem = useIdempotencyKey();
  const delIdem = useIdempotencyKey();
  const [asking, setAsking] = useState<string | null>(null);

  if (notOnServer(list.error)) return <p className="h-m h-s">This server does not have notes yet (great-asy/hum#272).</p>;

  async function write(method: 'POST' | 'DELETE', path: string, json?: unknown) {
    setBusy(true);
    setError(null);
    const idem = method === 'POST' ? postIdem : delIdem;
    try {
      await request(path, { method, json, idempotencyKey: idem.keyFor({ method, path, json }) });
      idem.done();
      setAsking(null);
      if (method === 'POST') setBody('');
      list.reload();
    } catch (e) {
      if (isApiError(e) && e.status >= 400 && e.status < 500 && !e.retryable) idem.done();
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  // The author: the same principal, from a person's key or from the very session that wrote it.
  const mine = (n: VersionNote) => n.author.principal === me?.principal && (!me?.agent_session || me.agent_session === n.author.session);
  return (
    <div className="h-notes">
      <ErrorBox error={list.error} title="Could not read the notes" onRetry={list.reload} />
      {list.data && list.data.notes.length === 0 && <p className="h-m h-s">No notes on main@{seq}.</p>}
      {list.data?.more && <p className="h-m h-s">Showing the first 50 notes per repo.</p>}
      {list.data?.notes.map((n) => (
        <div key={n.note_id} className="h-note-i">
          <p className="h-body h-s">{n.body}</p>
          <p className="h-m h-s h-row">
            <Who by={actorBy(n.author)} />
            <span title={absoluteTime(n.created_at)}>{relativeTime(n.created_at)}</span>
            <span className="mono">{n.prefix}</span>
            {(mine(n) || can('admin')) &&
              (asking === n.note_id ? (
                <>
                  <button type="button" className="h-b sm dng" disabled={busy} onClick={() => void write('DELETE', `/notes/${encodeURIComponent(n.note_id)}`)}>
                    Delete for good
                  </button>
                  <button type="button" className="h-b sm" onClick={() => setAsking(null)}>
                    Keep
                  </button>
                </>
              ) : (
                <button type="button" className="h-b sm" disabled={busy} onClick={() => setAsking(n.note_id)}>
                  Delete
                </button>
              ))}
          </p>
        </div>
      ))}
      {list.data && can('write') && (
        <form
          className="h-reply new"
          onSubmit={(e) => {
            e.preventDefault();
            if (body.trim()) void write('POST', '/notes', { version: `main@${seq}`, prefix, body });
          }}
        >
          <label className="h-s">
            Note for agents that start from main@{seq}
            <textarea rows={2} value={body} maxLength={4000} onChange={(e) => setBody(e.target.value)} disabled={busy} />
          </label>
          <div className="h-row">
            {repos.length > 1 && (
              <select aria-label="About" value={prefix} onChange={(e) => setPrefix(e.target.value)}>
                {repos.map((r) => (
                  <option key={r.name} value={r.prefix}>
                    {r.prefix}
                  </option>
                ))}
              </select>
            )}
            <button type="submit" className="h-b sm" disabled={busy || !body.trim()}>
              Add note
            </button>
          </div>
        </form>
      )}
      <ErrorBox error={error} title="Could not save the note" />
    </div>
  );
}
