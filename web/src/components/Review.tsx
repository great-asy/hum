import { useState } from 'react';
import { get, isApiError, request } from '../lib/api';
import { useIdempotencyKey, useLoad, type Loadable } from '../lib/hooks';
import { fileLine, fileState, type FileReview, type ReviewDecision, type ReviewStatus } from '../lib/review';
import { useSession } from '../lib/session';
import type { Draft } from '../lib/types';
import { principalName } from '../lib/version';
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
  decide: (paths: string[], decision: ReviewDecision) => Promise<void>;
  busy: boolean;
  error: unknown;
}

export function useReview(draft: Draft | undefined): Review {
  const { me, can } = useSession();
  const status = useLoad(
    (signal) => (draft && draft.rev > 0 ? get<ReviewStatus>(`/drafts/${draft.draft_id}/review-status`, undefined, signal) : undefined),
    [draft?.draft_id, draft?.rev],
  );
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const idem = useIdempotencyKey();
  const own = !!me && !!draft && principalName(me.principal) === principalName(draft.owner);
  const closed = !!draft && !['open', 'in_review', 'mergeable', 'conflicted'].includes(draft.state);
  const why = !can('review') ? 'Your key has no review op.' : own ? 'You cannot review your own draft.' : closed ? 'The draft is closed.' : null;

  async function decide(paths: string[], decision: ReviewDecision) {
    if (!draft) return;
    const body = { rev: draft.rev, decision, paths };
    setBusy(true);
    setError(null);
    try {
      await request(`/drafts/${draft.draft_id}/approvals`, { method: 'POST', json: body, idempotencyKey: idem.keyFor(body) });
      idem.done();
      status.reload();
    } catch (e) {
      if (isApiError(e) && e.status >= 400 && e.status < 500 && !e.retryable) idem.done();
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  return {
    status,
    // A server without the routes answers 503 (placeholders) or, before the contract, 404 for a draft we just read.
    off: notOnServer(status.error) || (isApiError(status.error) && status.error.status === 404),
    byPath: new Map((status.data?.files ?? []).map((f) => [f.path, f])),
    canReview: why === null,
    why,
    decide,
    busy,
    error,
  };
}

/** Under a diff file's header: where its review stands, and the two buttons. */
export function ReviewBar({ path, review }: { path: string; review: Review }) {
  const f = review.byPath.get(path);
  if (review.off || !f) return null;
  const st = fileState(f);
  return (
    <div className="h-rbar">
      <Status tone={TONE[st]}>{fileLine(f)}</Status>
      {review.canReview && (
        <span className="r h-row">
          <button type="button" className="h-b sm" disabled={review.busy} onClick={() => void review.decide([path], 'request_changes')}>
            Ask for changes
          </button>
          <button type="button" className="h-b sm" disabled={review.busy || (st === 'approved' && f.changes_requested.length === 0)} onClick={() => void review.decide([path], 'approve')}>
            Approve this file
          </button>
        </span>
      )}
    </div>
  );
}

/** Side panel: how the files stand, and approving the rest in one go. */
export function ReviewPanel({ review }: { review: Review }) {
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
  const files = review.status.data?.files ?? [];
  const count = (s: string) => files.filter((f) => fileState(f) === s).length;
  const open = files.filter((f) => fileState(f) !== 'approved').map((f) => f.path);
  return (
    <section className="h-panel h-rpanel">
      <div className="ph">
        <h2 className="h-h3">Review</h2>
      </div>
      <div className="pad">
        <ErrorBox error={review.status.error} title="Could not read the review" onRetry={review.status.reload} />
        {review.status.data && (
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
                </div>
              </li>
            )}
          </ul>
        )}
        <p className="h-m h-s">Approvals are recorded per file and survive revisions that do not touch the file. They do not block the merge until review rules exist.</p>
        {review.canReview && open.length > 0 && (
          <button type="button" className="h-b sm" disabled={review.busy} onClick={() => void review.decide(open, 'approve')}>
            Approve the {open.length === 1 ? 'remaining file' : `${open.length} remaining files`}
          </button>
        )}
        {!review.canReview && review.why && <p className="h-m h-s">{review.why}</p>}
        <ErrorBox error={review.error} title="Could not record the decision" />
      </div>
    </section>
  );
}
