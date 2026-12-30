import { useEffect, useState } from 'react';
import { get, isApiError, request } from '../lib/api';
import { useIdempotencyKey, useLoad, type Loadable } from '../lib/hooks';
import { fileLine, fileState, mineOn, type FileReview, type ReviewDecision, type Reviewer, type ReviewStatus } from '../lib/review';
import { useSession } from '../lib/session';
import { useTodo } from '../lib/todo';
import type { Draft } from '../lib/types';
import { notOnServer } from '../pages/Sessions';
import { ErrorBox, Status } from './ui';

// Per-file approval on the draft page (batch 3, 14.3, D52). Approvals are
// recorded and shown; until review rules land (14.1) they do not gate the
// merge, and the page says so.

const TONE = { changes: 'r', approved: 'g', stale: 'y', none: undefined } as const;

export interface Review {
  status: Loadable<ReviewStatus>;
  off: boolean;
  byPath: Map<string, FileReview>;
  /** Whether this key may review this draft (review op, not the owner). */
  canReview: boolean;
  why: string | null;
  decide: (paths: string[], decision: ReviewDecision, comment?: string) => Promise<void>;
  /** The signed-in principal, to tell my decisions from others'. */
  me: Reviewer | null;
  /** The status is for another revision than the one on screen. */
  moved: boolean;
  busy: boolean;
  error: unknown;
}

export function useReview(draft: Draft | undefined): Review {
  const { me, can } = useSession();
  // The nav badge counts reviews too (D53): read it again after each decision.
  const todo = useTodo();
  const status = useLoad(
    (signal) => (draft && draft.rev > 0 ? get<ReviewStatus>(`/drafts/${draft.draft_id}/review-status`, undefined, signal) : undefined),
    [draft?.draft_id, draft?.rev],
  );
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const idem = useIdempotencyKey();
  // A message about one draft or revision does not belong on the next.
  useEffect(() => setError(null), [draft?.draft_id, draft?.rev]);
  // Any key of the owner's principal, session keys included (D52).
  const own = !!me && !!draft && me.principal === draft.owner;
  const closed = !!draft && !['open', 'in_review', 'mergeable', 'conflicted'].includes(draft.state);
  const why = !can('review') ? 'Your key has no review op.' : own ? 'You cannot review your own draft.' : closed ? 'The draft is closed.' : null;

  async function decide(paths: string[], decision: ReviewDecision, comment?: string) {
    if (!draft) return;
    const body = { rev: draft.rev, decision, paths, comment: comment || undefined };
    setBusy(true);
    setError(null);
    try {
      await request(`/drafts/${draft.draft_id}/approvals`, { method: 'POST', json: body, idempotencyKey: idem.keyFor({ draft: draft.draft_id, ...body }) });
      idem.done();
      // Keep the buttons off until the new status is in, so a second click does not record twice.
      await get<ReviewStatus>(`/drafts/${draft.draft_id}/review-status`).catch(() => undefined);
      status.reload();
      todo.reload();
    } catch (e) {
      if (isApiError(e) && e.status >= 400 && e.status < 500 && !e.retryable) idem.done();
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  // useLoad keeps the last answer while the next loads: use it only for this draft and revision.
  const fresh = status.data && draft && status.data.draft_id === draft.draft_id ? status.data : undefined;
  return {
    status: { ...status, data: fresh },
    me: me ? { principal: me.principal, session: me.agent_session ?? null } : null,
    moved: !!fresh && !!draft && fresh.rev !== draft.rev,
    // A server without the routes answers 503 (placeholders) or, before the contract, 404 for a draft we just read.
    off: notOnServer(status.error) || (isApiError(status.error) && status.error.status === 404),
    byPath: new Map((fresh && draft && fresh.rev === draft.rev ? fresh.files : []).map((f) => [f.path, f])),
    canReview: why === null,
    why,
    decide,
    busy,
    error,
  };
}

/** Under a diff file's header: where its review stands, and the two buttons. */
export function ReviewBar({ path, review }: { path: string; review: Review }) {
  const [asking, setAsking] = useState(false);
  const [why, setWhy] = useState('');
  const f = review.byPath.get(path);
  if (review.off || !f) return null;
  const st = fileState(f);
  const mine = mineOn(f, review.me);
  const reasons = f.changes_requested.filter((m) => m.comment);
  return (
    <div className="h-rbar">
      <Status tone={TONE[st]}>{fileLine(f)}</Status>
      {review.canReview && !asking && (
        <span className="r h-row">
          <button type="button" className="h-b sm" disabled={review.busy || mine === 'changes'} onClick={() => setAsking(true)}>
            Ask for changes
          </button>
          <button type="button" className="h-b sm" disabled={review.busy || mine === 'approved'} onClick={() => void review.decide([path], 'approve')}>
            {mine === 'approved' ? 'You approved this' : 'Approve this file'}
          </button>
        </span>
      )}
      {reasons.map((m) => (
        <p key={m.approval_id} className="h-s h-reason">
          {m.reviewer.principal.replace(/^[a-z]+:/, '')}: {m.comment}
        </p>
      ))}
      {asking && (
        <form
          className="h-ask"
          onSubmit={(e) => {
            e.preventDefault();
            void review.decide([path], 'request_changes', why.trim()).then(() => {
              setAsking(false);
              setWhy('');
            });
          }}
        >
          <label className="h-s">
            What should change?
            <textarea rows={2} value={why} maxLength={4000} onChange={(e) => setWhy(e.target.value)} />
          </label>
          <span className="h-row">
            <button type="submit" className="h-b sm" disabled={review.busy}>
              Ask for changes
            </button>
            <button type="button" className="h-b sm" onClick={() => setAsking(false)}>
              Cancel
            </button>
          </span>
        </form>
      )}
    </div>
  );
}

/** Side panel: how the files stand, and approving the rest in one go. */
export function ReviewPanel({ review, onStale }: { review: Review; onStale?: () => void }) {
  if (review.off) {
    return (
      <section className="h-panel h-rpanel">
        <div className="ph">
          <h2 className="h-h3">Review</h2>
        </div>
        <p className="h-m h-s pad">This server does not have per-file approvals yet (great-asy/hum#286).</p>
      </section>
    );
  }
  const files = review.moved ? [] : (review.status.data?.files ?? []);
  const count = (s: string) => files.filter((f) => fileState(f) === s).length;
  // Files I have not approved yet and nobody asked changes on; those need a look first.
  const open = files.filter((f) => mineOn(f, review.me) !== 'approved' && f.changes_requested.length === 0).map((f) => f.path);
  const asked = files.filter((f) => fileState(f) === 'changes');
  return (
    <section className="h-panel h-rpanel">
      <div className="ph">
        <h2 className="h-h3">Review</h2>
      </div>
      <div className="pad">
        <ErrorBox error={review.status.error} title="Could not read the review" onRetry={review.status.reload} />
        {(review.moved || (isApiError(review.error) && review.error.code === 'REV_MISMATCH')) && (
          <p className="h-s h-warn">
            The draft has a newer revision than the one on screen.{' '}
            {onStale && (
              <button type="button" className="h-b sm" onClick={onStale}>
                Reload the draft
              </button>
            )}
          </p>
        )}
        {review.status.data && !review.moved && (
          <ul className="h-chk">
            <li className={count('approved') === files.length && files.length ? 'y' : 'n'}>
              <span />
              <div>
                <b>
                  {count('approved')} of {files.length} files approved
                </b>
                {count('stale') > 0 && <p className="h-m h-s">{count('stale')} changed since they were approved.</p>}
              </div>
            </li>
            {count('changes') > 0 && (
              <li className="bad">
                <span />
                <div>
                  <b className="h-red">Changes asked on {count('changes') === 1 ? '1 file' : `${count('changes')} files`}</b>
                  {asked.map((f) => (
                    <p key={f.path} className="h-m h-s mono">
                      {f.path.split('/').pop()}
                    </p>
                  ))}
                </div>
              </li>
            )}
          </ul>
        )}
        <p className="h-m h-s">Approvals are recorded per file and survive revisions that do not touch the file. They do not block the merge until review rules exist.</p>
        {review.canReview && open.length > 0 && (
          <button type="button" className="h-b sm" disabled={review.busy} onClick={() => void review.decide(open, 'approve')}>
            Approve the {open.length === 1 ? 'file' : `${open.length} files`} you have not approved
          </button>
        )}
        {!review.canReview && review.why && <p className="h-m h-s">{review.why}</p>}
        <ErrorBox error={review.error} title="Could not record the decision" />
      </div>
    </section>
  );
}
