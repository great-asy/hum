import { useState } from 'react';
import { useNavigate } from 'react-router';
import { isApiError, request } from '../lib/api';
import { useIdempotencyKey } from '../lib/hooks';
import { useSession } from '../lib/session';
import type { Draft } from '../lib/types';
import { notOnServer } from '../pages/Sessions';
import { ErrorBox } from './ui';

// "Revert as a draft" (batch 3, D54): POST /revert opens a draft that takes
// back main@N on top of the head. History is not rewritten; the draft is
// reviewed and merged like any other, so the button says "as a draft".

/** A server without the route: the 503 placeholder, or "no such endpoint" before the contract. */
export function missingRoute(e: unknown): boolean {
  return notOnServer(e) || (isApiError(e) && e.status === 404 && /^no such endpoint/.test(e.message));
}

export function RevertButton({ seq }: { seq: number }) {
  const { can } = useSession();
  const navigate = useNavigate();
  const idem = useIdempotencyKey();
  const [asking, setAsking] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [off, setOff] = useState(false);
  if (!can('write')) return null;

  async function revert() {
    const body = { version: `main@${seq}` };
    setBusy(true);
    setError(null);
    try {
      const res = await request<Draft>('/revert', { method: 'POST', json: body, idempotencyKey: idem.keyFor(body) });
      idem.done();
      navigate(`/drafts/${res.data.draft_id}${res.data.state === 'conflicted' ? '/conflicts' : ''}`);
    } catch (e) {
      if (isApiError(e) && e.status >= 400 && e.status < 500 && !e.retryable) idem.done();
      if (missingRoute(e)) setOff(true);
      else setError(e);
    } finally {
      setBusy(false);
    }
  }

  if (off) return <span className="h-m h-s">This server cannot revert yet; run the command below.</span>;
  return (
    <>
      {asking ? (
        <span className="h-row">
          <span className="h-s">Open a draft that takes back main@{seq}?</span>
          <button type="button" className="h-b sm dng" disabled={busy} onClick={() => void revert()}>
            {busy ? 'Opening…' : 'Open the revert draft'}
          </button>
          <button type="button" className="h-b sm" onClick={() => setAsking(false)}>
            Cancel
          </button>
        </span>
      ) : (
        <button type="button" className="h-b dng" onClick={() => setAsking(true)}>
          Revert as a draft
        </button>
      )}
      <ErrorBox error={error} title="Could not open the revert draft" />
    </>
  );
}
