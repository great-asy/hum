import { useEffect, useState } from 'react';
import { ErrorBox, Loading, Status } from '../../components/ui';
import { get, request } from '../../lib/api';
import { absoluteTime, relativeTime } from '../../lib/format';
import { useLoad } from '../../lib/hooks';
import type { AuditEntry, AuditList, VerifyReport } from '../../lib/types';
import { principalName } from '../../lib/version';

// Audit: the top line says whether the log is unbroken (POST /audit:verify,
// a read-only POST); below, the newest entries. GET /audit pages forward by
// id, so the page reads forward and keeps the newest ones.

const PAGE = 500;
/** Requests per read; "Read further" continues where the last read stopped. */
const MAX_PAGES = 20;
const SHOW = 100;

interface Tail {
  entries: AuditEntry[];
  read: number;
  /** Id to continue after, or null when the end of the log was reached. */
  after: number | null;
}

async function readOn(from: Tail, principal: string, action: string, signal: AbortSignal): Promise<Tail> {
  let after = from.after ?? 0;
  let kept = from.entries;
  let read = from.read;
  for (let i = 0; i < MAX_PAGES; i++) {
    const r = await get<AuditList>('/audit', { after, limit: PAGE, principal: principal || undefined, action: action || undefined }, signal);
    read += r.entries.length;
    kept = [...kept, ...r.entries].slice(-SHOW);
    if (r.next_after === null || r.entries.length === 0) return { entries: kept, read, after: null };
    after = r.next_after;
  }
  return { entries: kept, read, after };
}

export function AuditPage() {
  const [principal, setPrincipal] = useState('');
  const [action, setAction] = useState('');
  const [filter, setFilter] = useState({ principal: '', action: '' });
  const [tail, setTail] = useState<Tail>({ entries: [], read: 0, after: 0 });
  const list = useLoad((signal) => readOn({ entries: [], read: 0, after: 0 }, filter.principal, filter.action, signal), [filter]);
  const shown = tail.read > 0 ? tail : list.data;
  const [more, setMore] = useState(false);
  const [moreError, setMoreError] = useState<unknown>(null);
  useEffect(() => setTail({ entries: [], read: 0, after: 0 }), [filter]);
  async function further() {
    if (!shown || shown.after === null) return;
    setMore(true);
    setMoreError(null);
    try {
      setTail(await readOn(shown, filter.principal, filter.action, new AbortController().signal));
    } catch (e) {
      setMoreError(e);
    } finally {
      setMore(false);
    }
  }
  const [report, setReport] = useState<VerifyReport | null>(null);
  const [verifying, setVerifying] = useState(false);
  const [verifyError, setVerifyError] = useState<unknown>(null);
  const [verifiedAt, setVerifiedAt] = useState<string | null>(null);

  async function verify() {
    setVerifying(true);
    setVerifyError(null);
    try {
      // Read-only POST: no Idempotency-Key.
      const r = await request<VerifyReport>('/audit:verify', { method: 'POST', json: {} });
      setReport(r.data);
      setVerifiedAt(new Date().toISOString());
    } catch (e) {
      setVerifyError(e);
    } finally {
      setVerifying(false);
    }
  }

  return (
    <div>
      <div className="h-hd">
        <h1>Audit</h1>
        <span className="r">
          {report ? (
            report.ok ? (
              <Status tone="g">Unbroken, {report.audit_checked.toLocaleString()} entries checked</Status>
            ) : (
              <Status tone="r">
                Broken at {report.first_failure?.chain} #{report.first_failure?.id}: {report.first_failure?.problem.replace(/_/g, ' ')}
              </Status>
            )
          ) : (
            <Status>Not verified in this tab yet</Status>
          )}
        </span>
      </div>
      <p className="h-m h-s">
        {verifiedAt ? `Verified ${relativeTime(verifiedAt)}` : 'Verify reads every entry and every line and checks their hash chains.'}
        {report?.lines?.length ? `, lines ${report.lines.map((l) => `${l.ref} ${l.ok ? 'ok' : 'broken'}`).join(', ')}` : ''}.{' '}
        <button type="button" className="h-b sm" disabled={verifying} onClick={() => void verify()}>
          {verifying ? 'Verifying…' : report ? 'Verify again' : 'Verify now'}
        </button>
      </p>
      <ErrorBox error={verifyError} title="Could not verify" />
      <form
        className="h-row h-filters"
        onSubmit={(e) => {
          e.preventDefault();
          setFilter({ principal: principal.trim(), action: action.trim() });
        }}
      >
        <label className="h-s">
          Who <input className="h-in mono" value={principal} onChange={(e) => setPrincipal(e.target.value)} placeholder="user:alice" />
        </label>
        <label className="h-s">
          Action <input className="h-in mono" value={action} onChange={(e) => setAction(e.target.value)} placeholder="draft.merge" />
        </label>
        <button type="submit" className="h-b sm">
          Show
        </button>
      </form>
      <ErrorBox error={list.error} title="Could not read the audit log" onRetry={list.reload} />
      {list.loading && !list.data && <Loading label="Reading the log…" />}
      <ErrorBox error={moreError} title="Could not read further" />
      {shown && (
        <>
          <p className="h-m h-s">
            {shown.after === null
              ? `Newest ${shown.entries.length} of ${shown.read.toLocaleString()} entries${filter.principal || filter.action ? ' that match' : ''}, newest first.`
              : `Read ${shown.read.toLocaleString()} entries from the start and the log goes on; these are the last ${shown.entries.length} read, not the newest.`}{' '}
            {shown.after !== null && (
              <button type="button" className="h-b sm" disabled={more} onClick={() => void further()}>
                {more ? 'Reading…' : 'Read further'}
              </button>
            )}
          </p>
          <div className="h-tablewrap">
            <table className="h-tbl">
              <thead>
                <tr>
                  <th scope="col">When</th>
                  <th scope="col">Who</th>
                  <th scope="col">What</th>
                  <th scope="col">On</th>
                  <th scope="col">Result</th>
                </tr>
              </thead>
              <tbody>
                {[...shown.entries].reverse().map((e) => (
                  <tr key={e.id}>
                    <td className="h-s h-m">
                      <time dateTime={e.at} title={absoluteTime(e.at)}>
                        {relativeTime(e.at)}
                      </time>
                    </td>
                    <td className="h-s">
                      {principalName(e.principal)}
                      {e.agent_session && <span className="h-m"> session {e.agent_session}</span>}
                      {e.on_behalf_of && <span className="h-m"> for {principalName(e.on_behalf_of)}</span>}
                    </td>
                    <td className="h-s mono">{e.action}</td>
                    <td className="h-s mono">{e.target}</td>
                    <td className="h-s">
                      {e.result === 'denied' ? <Status tone="r">refused{e.error_code ? `, ${e.error_code}` : ''}</Status> : <span className="h-m">{e.result}</span>}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      )}
    </div>
  );
}
