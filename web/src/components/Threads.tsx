import { useState } from 'react';
import { get, isApiError, request } from '../lib/api';
import { relativeTime, absoluteTime } from '../lib/format';
import { useIdempotencyKey, useLoad } from '../lib/hooks';
import type { Comment, EventActor, Provenance, Thread, ThreadAnchor, ThreadDetail } from '../lib/types';
import { ErrorBox, Loading, Status, Who } from './ui';

// Discussion threads (batch 2, #197 / D51). A thread hangs on a draft, on
// lines of a file at a version, on a version of main, or on a path. Any
// key that may read the anchor may comment; resolving is for the starter,
// the draft owner and keys that can write the paths (humd decides).

/** The provenance shape Who draws, from an event actor. */
export function actorBy(a: EventActor): Provenance {
  return {
    author: a.principal,
    on_behalf_of: a.on_behalf ?? null,
    agent_session: a.session ?? null,
    agent_runtime: a.runtime ?? null,
    agent_model: a.model ?? null,
    actor_kind: a.actor_kind,
  };
}

/** Where a line thread sits now: its position at the version asked for, else its anchor. */
export function threadLines(t: Thread): { from: number; to: number } | null {
  if (t.anchor.kind !== 'line') return null;
  if (t.position) return t.position.lines;
  return t.anchor.lines;
}

function CommentItem({ c }: { c: Comment }) {
  return (
    <li className={c.deleted ? 'gone' : undefined}>
      <div className="h-row">
        <Who by={actorBy(c.author)} />
        <span className="h-m h-s" title={absoluteTime(c.created_at)}>
          {relativeTime(c.created_at)}
          {c.posted_on ? `, on ${c.posted_on.replace(/^draft\/d_[0-9A-Z]+@/, '')}` : ''}
          {c.edited_at ? ', edited' : ''}
        </span>
      </div>
      {c.deleted ? <p className="h-m h-s">Comment deleted.</p> : <p className="h-body">{c.body}</p>}
    </li>
  );
}

/** One thread, opened: its comments, a reply box, resolve or reopen. */
export function ThreadView({ t, onChanged }: { t: Thread; onChanged: () => void }) {
  const [open, setOpen] = useState(t.state === 'open');
  const detail = useLoad((signal) => (open ? get<ThreadDetail>(`/threads/${t.thread_id}`, { limit: 100 }, signal) : undefined), [t.thread_id, open, t.last_activity_at]);
  const [reply, setReply] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const idem = useIdempotencyKey();

  async function send(path: string, body?: unknown) {
    setBusy(true);
    setError(null);
    try {
      await request(path, { method: 'POST', json: body ?? {}, idempotencyKey: idem.keyFor({ path, body }) });
      idem.done();
      if (body) setReply('');
      detail.reload();
      onChanged();
    } catch (e) {
      if (isApiError(e) && e.status >= 400 && e.status < 500 && !e.retryable) idem.done();
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  const outdated = t.position?.state === 'outdated';
  return (
    <article className={`h-thread${t.state === 'resolved' ? ' done' : ''}`}>
      <button type="button" className="h-thead" aria-expanded={open} onClick={() => setOpen((o) => !o)}>
        <Who by={actorBy(t.created_by)} />
        <span className="h-s tx">{t.first_comment && !t.first_comment.deleted ? t.first_comment.body.split('\n')[0] : '(comment deleted)'}</span>
        <span className="r h-row">
          {outdated && <Status tone="y">lines changed since</Status>}
          {t.state === 'resolved' ? <Status>resolved</Status> : <Status tone="p">open</Status>}
          <span className="h-m h-s">
            {t.comment_count} · {relativeTime(t.last_activity_at)}
          </span>
        </span>
      </button>
      {open && (
        <div className="h-tbody">
          {detail.loading && !detail.data && <Loading label="Reading the discussion…" />}
          <ErrorBox error={detail.error} title="Could not read the discussion" onRetry={detail.reload} />
          <ul className="h-comments">{detail.data?.comments.map((c) => <CommentItem key={c.comment_id} c={c} />)}</ul>
          {detail.data?.next_cursor && <p className="h-m h-s">Showing the first 100 comments.</p>}
          <form
            className="h-reply"
            onSubmit={(e) => {
              e.preventDefault();
              if (reply.trim()) void send(`/threads/${t.thread_id}/comments`, { body: reply });
            }}
          >
            <label className="sr-only" htmlFor={`reply-${t.thread_id}`}>
              Reply
            </label>
            <textarea id={`reply-${t.thread_id}`} rows={2} value={reply} placeholder="Reply" onChange={(e) => setReply(e.target.value)} disabled={busy} />
            <div className="h-row">
              <button type="submit" className="h-b sm pri" disabled={busy || !reply.trim()}>
                Reply
              </button>
              {t.state === 'open' ? (
                <button type="button" className="h-b sm" disabled={busy} onClick={() => void send(`/threads/${t.thread_id}/resolve`)}>
                  Mark resolved
                </button>
              ) : (
                <button type="button" className="h-b sm" disabled={busy} onClick={() => void send(`/threads/${t.thread_id}/reopen`)}>
                  Reopen
                </button>
              )}
            </div>
          </form>
          <ErrorBox error={error} title="Could not send" />
        </div>
      )}
    </article>
  );
}

/** A box that starts a thread on `anchor`. */
export function NewThread({ anchor, label, onCreated, onCancel }: { anchor: ThreadAnchor; label: string; onCreated: () => void; onCancel?: () => void }) {
  const [body, setBody] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const idem = useIdempotencyKey();
  return (
    <form
      className="h-reply new"
      onSubmit={async (e) => {
        e.preventDefault();
        if (!body.trim()) return;
        const req = { anchor, body };
        setBusy(true);
        setError(null);
        try {
          await request('/threads', { method: 'POST', json: req, idempotencyKey: idem.keyFor(req) });
          idem.done();
          setBody('');
          onCreated();
        } catch (err) {
          if (isApiError(err) && err.status >= 400 && err.status < 500 && !err.retryable) idem.done();
          setError(err);
        } finally {
          setBusy(false);
        }
      }}
    >
      <label className="h-s">
        {label}
        <textarea rows={3} value={body} onChange={(e) => setBody(e.target.value)} disabled={busy} autoFocus={!!onCancel} />
      </label>
      <div className="h-row">
        <button type="submit" className="h-b sm pri" disabled={busy || !body.trim()}>
          Comment
        </button>
        {onCancel && (
          <button type="button" className="h-b sm" onClick={onCancel}>
            Cancel
          </button>
        )}
      </div>
      <ErrorBox error={error} title="Could not start the discussion" />
    </form>
  );
}
