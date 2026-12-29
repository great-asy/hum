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

const OUTDATED: Record<string, string> = {
  changed: 'lines changed since',
  deleted: 'file gone since',
  pruned: 'old content reclaimed',
  not_text: 'no longer text',
};

/** `a.go:5-7` for a line thread, where its lines are now (or were, when outdated). */
export function threadPlace(t: Thread): string | null {
  if (t.anchor.kind !== 'line') return null;
  const l = threadLines(t) ?? t.anchor.lines;
  const name = t.anchor.path.split('/').pop();
  return `${name}:${l.from === l.to ? l.from : `${l.from}-${l.to}`}`;
}

/**
 * One thread: closed it shows the first and last comment from the list;
 * opened it reads all comments and offers reply and resolve or reopen.
 */
export function ThreadView({ t, onChanged, showPlace }: { t: Thread; onChanged: () => void; showPlace?: boolean }) {
  const [open, setOpen] = useState(false);
  const [tick, setTick] = useState(0);
  const detail = useLoad((signal) => (open ? get<ThreadDetail>(`/threads/${t.thread_id}`, { limit: 100 }, signal) : undefined), [t.thread_id, open, tick]);
  const [reply, setReply] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  // One key per kind of action, so a retried reply never takes a resolve's key or the other way round.
  const replyIdem = useIdempotencyKey();
  const stateIdem = useIdempotencyKey();

  async function send(path: string, body: unknown, idem: ReturnType<typeof useIdempotencyKey>) {
    setBusy(true);
    setError(null);
    try {
      await request(path, { method: 'POST', json: body, idempotencyKey: idem.keyFor({ path, body }) });
      idem.done();
      if (idem === replyIdem) setReply('');
      setTick((n) => n + 1);
      onChanged();
    } catch (e) {
      if (isApiError(e) && e.status >= 400 && e.status < 500 && !e.retryable) idem.done();
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  const outdated = t.position?.state === 'outdated';
  const place = showPlace || outdated || t.position?.state === 'moved' ? threadPlace(t) : null;
  return (
    <article className={`h-thread${t.state === 'resolved' ? ' done' : ''}`}>
      <button type="button" className="h-thead" aria-expanded={open} onClick={() => setOpen((o) => !o)}>
        <Who by={actorBy(t.created_by)} />
        <span className="h-s tx">{t.first_comment && !t.first_comment.deleted ? t.first_comment.body.split('\n')[0] : '(comment deleted)'}</span>
        <span className="r h-row">
          {place && <span className="mono h-s">{place}</span>}
          {outdated && <Status tone="y">{OUTDATED[t.position?.reason ?? ''] ?? 'lines changed since'}</Status>}
          {t.state === 'resolved' ? <Status>resolved</Status> : <Status tone="p">open</Status>}
          <span className="h-m h-s">
            {t.comment_count} · {relativeTime(t.last_activity_at)}
          </span>
        </span>
      </button>
      {!open && t.comment_count > 1 && t.last_comment && !t.last_comment.deleted && (
        <p className="h-m h-s h-last">
          Last: {t.last_comment.body.split('\n')[0]}
        </p>
      )}
      {open && (
        <div className="h-tbody">
          {detail.loading && !detail.data && <Loading label="Reading the discussion…" />}
          <ErrorBox error={detail.error} title="Could not read the discussion" onRetry={detail.reload} />
          <ul className="h-comments">{detail.data?.comments.map((c) => <CommentItem key={c.comment_id} c={c} />)}</ul>
          {detail.data?.next_cursor && <p className="h-m h-s">Showing the first 100 comments; newer ones are not loaded here.</p>}
          <form
            className="h-reply"
            onSubmit={(e) => {
              e.preventDefault();
              if (reply.trim()) void send(`/threads/${t.thread_id}/comments`, { body: reply }, replyIdem);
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
                <button type="button" className="h-b sm" disabled={busy} onClick={() => void send(`/threads/${t.thread_id}/resolve`, {}, stateIdem)}>
                  Mark resolved
                </button>
              ) : (
                <button type="button" className="h-b sm" disabled={busy} onClick={() => void send(`/threads/${t.thread_id}/reopen`, {}, stateIdem)}>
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
export function NewThread({
  anchor,
  label,
  onCreated,
  onCancel,
  text,
  onText,
}: {
  anchor: ThreadAnchor;
  label: string;
  onCreated: () => void;
  onCancel?: () => void;
  /** Kept by the caller when the box can be closed and opened again. */
  text?: string;
  onText?: (s: string) => void;
}) {
  const [own, setOwn] = useState('');
  const body = text ?? own;
  const setBody = onText ?? setOwn;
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
