import { useEffect, useMemo, useRef, useState } from 'react';
import { Link } from 'react-router';
import { Empty, ErrorBox, Loading, Status, Who } from '../components/ui';
import { get } from '../lib/api';
import { checksFor, greenRow, isFailing, loadGreen, type VersionCheck } from '../lib/checks';
import { firstLine, isAgent, plural, relativeTime } from '../lib/format';
import { useSession } from '../lib/session';
import type { Draft, DraftList, HistoryEntry, HistoryResponse, Pointer, Repo } from '../lib/types';

// Main: the line as one rail, newest on top. A version at or below the
// repo's green pointer is drawn green; your open drafts hang off the
// version they start from. One directory-history request per page.

const PAGE = 30;
const MAX_CHECKED = 15;

type WhoFilter = 'all' | 'people' | 'agents';

interface Line {
  entries: HistoryEntry[];
  cursor: string | null;
}

/** A repo's green seq; with all repos, a version counts only when every repo it touches is green there. */
function verifiedAt(e: HistoryEntry, scope: Repo | null, repos: Repo[], green: Map<string, Pointer>): boolean {
  const seq = e.seq ?? 0;
  if (scope) return seq <= (green.get(scope.name)?.seq ?? 0);
  // Files are capped per entry: a truncated list may hide another repo.
  if (e.files_truncated) return false;
  const touched = repos.filter((r) => e.files?.some((f) => f.path.startsWith(r.prefix)));
  return touched.length > 0 && touched.every((r) => seq <= (green.get(r.name)?.seq ?? 0));
}

export function MainPage() {
  const { repo, repos, reposLoaded } = useSession();
  const scope = repo?.prefix ?? '/';
  const [line, setLine] = useState<Line | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [more, setMore] = useState(false);
  const [green, setGreen] = useState<Map<string, Pointer>>(new Map());
  const [checks, setChecks] = useState<Map<number, VersionCheck>>(new Map());
  const [drafts, setDrafts] = useState<Draft[]>([]);
  const [who, setWho] = useState<WhoFilter>('all');
  const [showDrafts, setShowDrafts] = useState(true);
  const [tick, setTick] = useState(0);
  const [draftsError, setDraftsError] = useState<unknown>(null);
  // Bumped on every scope change so a late "Show older" reply is dropped.
  const gen = useRef(0);
  const greenSeq = (g: Map<string, Pointer>) => (repo ? (g.get(repo.name)?.seq ?? 0) : Math.min(...(repos.length ? repos.map((r) => g.get(r.name)?.seq ?? 0) : [0])));

  useEffect(() => {
    const ctl = new AbortController();
    const { signal } = ctl;
    gen.current++;
    setLine(null);
    setError(null);
    setDraftsError(null);
    setChecks(new Map());
    (async () => {
      const [h, g, d] = await Promise.all([
        get<HistoryResponse>('/history', { path: scope, files: true, files_limit: 20, limit: PAGE }, signal),
        loadGreen(signal),
        get<DraftList>('/drafts', { prefix: repo?.prefix, limit: 50 }, signal).catch((e: unknown) => {
          setDraftsError(e);
          return { drafts: [], next_cursor: null } as DraftList;
        }),
      ]);
      if (signal.aborted) return;
      setLine({ entries: h.entries, cursor: h.next_cursor });
      setGreen(g);
      setDrafts(d.drafts);
      const c = await checksFor(h.entries, greenSeq(g), MAX_CHECKED, signal, repo?.name);
      if (!signal.aborted) setChecks(c);
    })().catch((e: unknown) => {
      if (!signal.aborted) setError(e);
    });
    return () => ctl.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scope, repo, repos, tick]);

  async function loadOlder() {
    if (!line?.cursor) return;
    const mine = gen.current;
    setMore(true);
    setError(null);
    try {
      const h = await get<HistoryResponse>('/history', { path: scope, files: true, files_limit: 20, limit: PAGE, cursor: line.cursor });
      if (gen.current !== mine) return;
      setLine((l) => (l ? { entries: [...l.entries, ...h.entries], cursor: h.next_cursor } : l));
      const c = await checksFor(h.entries, greenSeq(green), MAX_CHECKED, undefined, repo?.name);
      if (gen.current === mine) setChecks((old) => new Map([...old, ...c]));
    } catch (e) {
      if (gen.current === mine) setError(e);
    } finally {
      if (gen.current === mine) setMore(false);
    }
  }

  // The row that carries "verified up to here": the newest loaded version the repo's green line covers.
  const greenSeqRow = repo
    ? greenRow(
        (line?.entries ?? []).filter((e) => e.kind === 'change' && typeof e.seq === 'number').map((e) => e.seq!),
        green.get(repo.name)?.seq,
      )
    : null;
  const rows = useMemo(() => {
    const changes = (line?.entries ?? []).filter((e) => e.kind === 'change' && typeof e.seq === 'number');
    const keep = (by: HistoryEntry['by'] | Draft['by']) => who === 'all' || (who === 'agents') === isAgent(by);
    const shown = changes.filter((e) => keep(e.by));
    const live = showDrafts ? drafts.filter((d) => keep(d.by)) : [];
    type Row = { kind: 'change'; e: HistoryEntry; ver: boolean } | { kind: 'draft'; d: Draft; ver: boolean; pre: boolean };
    const out: Row[] = [];
    const placed = new Set<string>();
    let first = true;
    for (const e of shown) {
      const seq = e.seq!;
      const ver = verifiedAt(e, repo, repos, green);
      // Drafts based on this version (or on one between it and the row above) hang just above it.
      for (const d of live) {
        if (placed.has(d.draft_id) || d.base.seq < seq) continue;
        placed.add(d.draft_id);
        out.push({ kind: 'draft', d, ver: ver && e.seq !== greenSeqRow, pre: first });
      }
      out.push({ kind: 'change', e, ver });
      first = false;
    }
    const older = live.filter((d) => !placed.has(d.draft_id));
    return { out, older };
  }, [line, drafts, who, showDrafts, green, repo, repos, greenSeqRow]);

  if (reposLoaded && repos.length === 0) return <Empty title="No repos you can read">Your key covers no repo root.</Empty>;

  const list = rows.out;
  const older = rows.older;
  const changeRows = list.filter((r) => r.kind === 'change');
  const unverified = changeRows.filter((r) => !r.ver).length;
  const top = changeRows[0];
  const tipEntry = top && top.kind === 'change' ? top.e : null;
  const anyGreen = repo ? green.has(repo.name) : green.size > 0;

  return (
    <div>
      <div className="h-hd">
        <h1>
          main in {scope === '/' ? 'all repos' : <span className="mono">{scope}</span>}
        </h1>
        {line && (
          <span className="h-m">
            {[
              anyGreen ? `${plural(unverified, 'change')} ${unverified === 1 ? 'is' : 'are'} not verified` : '',
              draftsError ? '' : `${plural(drafts.length, 'draft')} of yours ${drafts.length === 1 ? 'is' : 'are'} open`,
            ]
              .filter(Boolean)
              .join(', ')}
          </span>
        )}
        <span className="r h-row">
          <span className="h-seg" role="group" aria-label="Who wrote it">
            {(['all', 'people', 'agents'] as const).map((w) => (
              <button key={w} type="button" aria-pressed={who === w} onClick={() => setWho(w)}>
                {w === 'all' ? 'Everyone' : w === 'people' ? 'People' : 'Agents'}
              </button>
            ))}
          </span>
          <label className="h-sel">
            <input type="checkbox" checked={showDrafts} onChange={(e) => setShowDrafts(e.target.checked)} /> Drafts shown
          </label>
        </span>
      </div>
      <ErrorBox error={error} title="Could not read main" onRetry={() => setTick((t) => t + 1)} />
      <ErrorBox error={draftsError} title="Could not list your drafts; the line is shown without them" />
      {!line && !error && <Loading label="Reading main…" />}
      {line && list.length === 0 && <Empty title="No changes on main here yet">{who !== 'all' ? 'Nothing matches this filter.' : null}</Empty>}
      {list.length > 0 && (
        <div className="h-line" role="list" aria-label="main, newest first">
          {list.map((r, i) => {
            const last = i === list.length - 1;
            if (r.kind === 'draft') return <DraftRow key={r.d.draft_id} d={r.d} ver={r.ver} pre={r.pre} />;
            const e = r.e;
            const seq = e.seq!;
            const c = checks.get(seq);
            const failed = c?.latest.filter(isFailing) ?? [];
            const tip = tipEntry === e;
            const greenHere = seq === greenSeqRow;
            const cls = ['h-ln', greenHere ? 'half' : r.ver ? 'ver' : '', failed.length ? 'bad' : '', tip ? 'tip' : '', last && !line?.cursor ? 'end' : '']
              .filter(Boolean)
              .join(' ');
            return (
              <div key={seq} className={cls} role="listitem">
                <span className="q">
                  <Link to={`/main/${seq}`}>{seq}</Link>
                </span>
                <span className="rail">
                  <i className="dot" />
                </span>
                <div className="c">
                  <Link className="tt" to={`/main/${seq}`}>
                    {firstLine(e.message)}
                  </Link>
                  <span className="h-m h-s">
                    <Who by={e.by} suffix={`, ${plural(e.file_count ?? e.files?.length ?? 0, 'file')}`} />
                  </span>
                </div>
                <div className="e">
                  {failed.length > 0 ? (
                    <Status tone="r">{failed.length === 1 ? `${failed[0]!.check} failed` : `${failed.length} checks failed`}</Status>
                  ) : greenHere ? (
                    <span className="h-flag">verified up to here</span>
                  ) : null}
                </div>
                <div className="e h-m h-s">{relativeTime(e.created_at)}</div>
              </div>
            );
          })}
        </div>
      )}
      {older.length > 0 && (
        <p className="h-m h-s h-pad">
          Also open, from older versions:{' '}
          {older.map((d, i) => (
            <span key={d.draft_id}>
              {i > 0 && ', '}
              <Link to={`/drafts/${d.draft_id}`}>{d.title || d.draft_id}</Link> (from main@{d.base.seq})
            </span>
          ))}
        </p>
      )}
      {line?.cursor && (
        <p className="h-pad">
          <button type="button" className="h-b sm" disabled={more} onClick={() => void loadOlder()}>
            {more ? 'Reading…' : 'Show older'}
          </button>
        </p>
      )}
      {line && (
        <p className="h-m h-s h-pad">
          {repo ? 'Version numbers skip because other repos share this line. ' : ''}
          Drafts shown are yours; hum cannot list everyone&rsquo;s drafts yet.
          {!anyGreen && ' This server reports no green line, so no version is drawn as verified.'}
        </p>
      )}
    </div>
  );
}

function DraftRow({ d, ver, pre }: { d: Draft; ver: boolean; pre: boolean }) {
  const agent = isAgent(d.by);
  const cls = ['h-ln', 'dr', agent ? '' : 'hu', ver ? 'ver' : '', pre ? 'pre' : ''].filter(Boolean).join(' ');
  const href = d.state === 'conflicted' ? `/drafts/${d.draft_id}/conflicts` : `/drafts/${d.draft_id}`;
  return (
    <div className={cls} role="listitem">
      <span className="q" />
      <span className="rail">
        <i className="dot" />
      </span>
      <div className="c">
        <Link className="tt" to={href}>
          {d.title || d.draft_id}
        </Link>
        <span className="h-m h-s">
          <Who by={d.by} principal={d.owner} suffix={`, r${d.rev}`} />
        </span>
      </div>
      <div className="e">
        <DraftStatus d={d} />
      </div>
      <div className="e h-m h-s">{relativeTime(d.last_active_at ?? d.updated_at)}</div>
    </div>
  );
}

export function DraftStatus({ d }: { d: Draft }) {
  switch (d.state) {
    case 'conflicted':
      return <Status tone="r">{d.conflicts === 1 ? '1 conflict' : `${d.conflicts} conflicts`}</Status>;
    case 'in_review':
      return <Status tone="p">In review</Status>;
    case 'mergeable':
      return <Status tone="g">Can merge</Status>;
    case 'open':
      return <Status tone="b">{d.rev === 0 ? 'Nothing written yet' : 'Being written'}</Status>;
    default:
      return <Status>{d.state.replace(/_/g, ' ')}</Status>;
  }
}
