import { useEffect, useState } from 'react';
import { Link, Navigate, useNavigate, useParams, useSearchParams } from 'react-router';
import { missingRoute } from '../components/Revert';
import { Empty, ErrorBox, Loading, Status, Who } from '../components/ui';
import { get, isApiError } from '../lib/api';
import { loadGreen } from '../lib/checks';
import { type BlameCell, type BlameResponse, blameCells, blameStopped, blameWho } from '../lib/blame';
import { absoluteTime, firstLine, formatBytes, relativeTime } from '../lib/format';
import { useLoad } from '../lib/hooks';
import { useSession } from '../lib/session';
import { shortHash } from '../lib/sha256';
import type { ActiveChangesResponse, FileResponse, HistoryEntry, HistoryResponse, RefList, TreeChange, TreeEntry, TreeResponse, VersionPrunedDetails } from '../lib/types';
import { lineAt, lineOf, parentDir, parseVersion, principalName, treeHref } from '../lib/version';

/** Resolved, pinned name of what a read returned: `main@12`, `draft/d_…@r3`. */
function pinned(ref: string, seq: number, draftRev?: number | null): string {
  if (ref.startsWith('draft/')) return draftRev ? `${ref}@r${draftRev}` : ref;
  return lineAt(ref, seq);
}

export function TreePage() {
  const { repo: repoParam, '*': rest = '' } = useParams();
  const [search] = useSearchParams();
  const { repo: current, repos, setRepo } = useSession();

  // Keep a chosen repo in step with the URL; "All repos" stays as it is.
  useEffect(() => {
    if (repoParam && current && current.name !== repoParam && repos.some((r) => r.name === repoParam)) setRepo(repoParam);
  }, [repoParam, current, repos, setRepo]);

  if (!repoParam) {
    const to = current ?? repos[0];
    if (to) return <Navigate to={`/tree/${encodeURIComponent(to.name)}/`} replace />;
    return <Empty title="No repos you can read" />;
  }

  const path = `/${repoParam}/${rest}`;
  const version = search.get('v') || 'main';
  const isDir = path.endsWith('/');
  const parsed = parseVersion(version);
  const badVersion = !parsed;

  return (
    <div className="tree-page">
      <TreeHeader path={path} version={version} />
      {badVersion && (
        <div className="alert alert-error">
          <strong>Unknown version</strong> <span className="mono">{version}</span>. Use <span className="mono">main</span>,{' '}
          <span className="mono">main@N</span>, <span className="mono">legacy/&lt;repo&gt;@N</span> or <span className="mono">draft/d_…@rN</span>.
        </div>
      )}
      <div className="three-col">
        <nav aria-label="Files" className="card tree-nav">
          <p className="eyebrow">Repos</p>
          <ul className="file-list mono">
            {repos.map((r) => (
              <li key={r.name}>
                <Link to={treeHref(r.prefix, version)} className={r.name === repoParam ? 'file-row file-row-on' : 'file-row'}>
                  {r.prefix}
                </Link>
              </li>
            ))}
          </ul>
          {!isDir && <DirListing key={`${parentDir(path)} ${version}`} dir={parentDir(path)} version={version} selected={path} compact />}
        </nav>
        <section className="col-center">
          {isDir ? <DirListing key={`${path} ${version}`} dir={path} version={version} /> : <FileView path={path} version={version} />}
        </section>
      </div>
    </div>
  );
}

function TreeHeader({ path, version }: { path: string; version: string }) {
  const navigate = useNavigate();
  const refs = useLoad((signal) => get<RefList>('/refs', undefined, signal), []);
  const green = useLoad((signal) => loadGreen(signal), []);
  const repoName = path.split('/')[1] ?? '';
  const verified = green.data?.get(repoName);
  const parts = path.split('/').filter(Boolean);
  const isPinned = !!parseVersion(version) && (parseVersion(version)!.kind !== 'line' || version.includes('@'));
  const line = parseVersion(version)?.kind === 'line' ? (parseVersion(version) as { line: string }).line : '';

  return (
    <div className="tree-head">
      <h1 className="crumbs mono">
        <Link to={treeHref('/' + parts[0] + '/', version)}>/{parts[0]}/</Link>
        {parts.slice(1).map((seg, i) => {
          const isLast = i === parts.length - 2;
          const sub = '/' + parts.slice(0, i + 2).join('/') + (isLast && !path.endsWith('/') ? '' : '/');
          return isLast ? (
            <span key={sub} className="crumb-last">
              {seg}
              {path.endsWith('/') ? '/' : ''}
            </span>
          ) : (
            <Link key={sub} to={treeHref(sub, version)} className="crumb">
              {seg}/
            </Link>
          );
        })}
      </h1>
      <span className="version-chip version-chip-dark mono">{version}</span>
      {isPinned ? <span className="text-green small weight-500">pinned · never changes</span> : <span className="muted small">moving head</span>}
      <span className="spacer" />
      {verified && version !== `main@${verified.seq}` && (
        <Link className="h-sel" to={treeHref(path, `main@${verified.seq}`)} title="The newest version where every required check passed">
          Use verified {verified.seq}
        </Link>
      )}
      {refs.data && refs.data.refs.length > 0 && (
        <label className="row gap-s small">
          <span className="muted">Line</span>
          <select
            value={line}
            onChange={(e) => navigate(treeHref(path, e.target.value))}
            aria-label="Line"
          >
            {!line && <option value="">{version}</option>}
            {refs.data.refs.map((r) => (
              <option key={r.name} value={r.name}>
                {r.name} (@{r.head_seq})
              </option>
            ))}
          </select>
        </label>
      )}
    </div>
  );
}

function DirListing({ dir, version, selected, compact }: { dir: string; version: string; selected?: string; compact?: boolean }) {
  const [cursor, setCursor] = useState<string | null>(null);
  const [pages, setPages] = useState<TreeEntry[]>([]);
  // Last change per file works on line versions only; a draft answers 400.
  const onLine = parseVersion(version)?.kind === 'line';
  const tree = useLoad(
    (signal) => get<TreeResponse>('/tree', { path: dir, ref: version, cursor, limit: 200, last_change: !compact && onLine ? true : undefined }, signal),
    [dir, version, cursor, compact, onLine],
  );
  const [changes, setChanges] = useState<Map<number, TreeChange>>(new Map());
  useEffect(() => {
    const c = tree.data?.changes;
    if (c) setChanges((m) => new Map([...m, ...c.map((x) => [x.seq, x] as const)]));
  }, [tree.data]);
  const active = useLoad(
    (signal) =>
      compact
        ? undefined
        : get<ActiveChangesResponse>('/active-changes', { paths: [dir] }, signal).catch(() => ({ items: [] }) as ActiveChangesResponse),
    [dir, compact],
  );
  const drafting = new Map<string, Set<string>>();
  for (const a of active.data?.items ?? []) {
    if (a.how !== 'modified' || !a.path.startsWith(dir)) continue;
    const top = a.path.slice(dir.length).split('/')[0]!;
    const key = a.path.slice(dir.length).includes('/') ? `${top}/` : top;
    if (!drafting.has(key)) drafting.set(key, new Set());
    drafting.get(key)!.add(a.draft_id);
  }
  const hasLast = !!tree.data?.changes;

  const entries = [...pages, ...(tree.loading && pages.length ? [] : (tree.data?.entries ?? []))];
  const resolved = tree.data ? pinned(tree.data.ref, tree.data.seq, tree.data.draft_rev) : null;
  const hrefOf = (e: TreeEntry) => treeHref(dir + e.name + (e.type === 'dir' ? '/' : ''), version);

  if (compact) {
    return (
      <>
        <p className="eyebrow eyebrow-path mono">{dir}</p>
        {tree.error ? <p className="small text-red">{isApiError(tree.error) ? tree.error.code : 'error'}</p> : null}
        <ul className="file-list mono">
          {dir !== '/' && dir.split('/').length > 3 && (
            <li>
              <Link className="file-row" to={treeHref(parentDir(dir), version)}>
                ../
              </Link>
            </li>
          )}
          {entries.map((e) => (
            <li key={e.name}>
              <Link className={`file-row${selected === dir + e.name ? ' file-row-on' : ''}`} to={hrefOf(e)}>
                {e.name}
                {e.type === 'dir' ? '/' : ''}
                {e.pruned && <span className="tag">pruned</span>}
              </Link>
            </li>
          ))}
        </ul>
      </>
    );
  }

  return (
    <div className="card flush">
      <div className="card-bar">
        <span className="small muted">
          {dir} at <span className="mono">{resolved ?? version}</span>
        </span>
        <span className="spacer" />
        {tree.data && (
          <span className="small muted">
            {entries.length} entr{entries.length === 1 ? 'y' : 'ies'} you can read
          </span>
        )}
      </div>
      {tree.error ? (
        <div className="pad">
          <ReadError error={tree.error} path={dir} />
        </div>
      ) : tree.loading && !tree.data ? (
        <div className="pad">
          <Loading />
        </div>
      ) : entries.length === 0 ? (
        <div className="pad">
          <Empty title="Empty directory">Nothing here at this version, or nothing your key may read.</Empty>
        </div>
      ) : (
        <table className="table">
          <thead>
            <tr>
              <th scope="col">Name</th>
              {hasLast ? (
                <>
                  <th scope="col">Last change</th>
                  <th scope="col">Who</th>
                  <th scope="col">When</th>
                </>
              ) : (
                <>
                  <th scope="col">Size</th>
                  <th scope="col">Content</th>
                </>
              )}
            </tr>
          </thead>
          <tbody>
            {dir.split('/').length > 3 && (
              <tr>
                <td colSpan={hasLast ? 4 : 3}>
                  <Link className="mono" to={treeHref(parentDir(dir), version)}>
                    ../
                  </Link>
                </td>
              </tr>
            )}
            {entries.map((e) => (
              <tr key={e.name}>
                <td>
                  <Link className="mono entry-link" to={hrefOf(e)}>
                    <span className={`entry-icon entry-${e.type}`} aria-hidden="true" />
                    {e.name}
                    {e.type === 'dir' ? '/' : ''}
                  </Link>
                  {e.type === 'symlink' && <span className="tag">symlink</span>}
                  {e.mode === 'exec' && <span className="tag">exec</span>}
                  {typeof e.level === 'number' && e.level > 1 && <span className="tag">level {e.level}</span>}
                </td>
                {hasLast ? (
                  <LastChangeCells e={e} changes={changes} version={version} drafts={drafting.get(e.type === 'dir' ? `${e.name}/` : e.name)?.size ?? 0} />
                ) : (
                  <>
                    <td className="small muted">{e.type === 'file' ? formatBytes(e.size) : ''}</td>
                    <td className="small mono muted">{e.pruned ? <span className="tag">pruned · content reclaimed</span> : shortHash(e.blob)}</td>
                  </>
                )}
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {tree.data?.next_cursor && (
        <div className="pad">
          <button
            type="button"
            className="btn btn-small"
            disabled={tree.loading}
            onClick={() => {
              setPages(entries);
              setCursor(tree.data!.next_cursor);
            }}
          >
            More
          </button>
        </div>
      )}
    </div>
  );
}

function LastChangeCells({ e, changes, version, drafts }: { e: TreeEntry; changes: Map<number, TreeChange>; version: string; drafts: number }) {
  const c = e.last_change ? changes.get(e.last_change.seq) : undefined;
  const busy = drafts > 0 && (
    <Status tone="b">
      {drafts === 1 ? '1 recently active draft changes this' : `${drafts} recently active drafts change this`}
    </Status>
  );
  if (!e.last_change) {
    return (
      <>
        <td className="small muted">
          {e.pruned ? 'content reclaimed' : ''} {busy}
        </td>
        <td />
        <td />
      </>
    );
  }
  return (
    <>
      <td className="small">
        {lineOf(version) === 'main' ? (
          <Link to={`/main/${e.last_change.seq}`}>{c ? firstLine(c.message) : `main@${e.last_change.seq}`}</Link>
        ) : (
          <span>{c ? firstLine(c.message) : `@${e.last_change.seq}`}</span>
        )}{' '}
        {busy}
      </td>
      <td className="small">{c && <Who by={c.by} />}</td>
      <td className="small muted">
        <time dateTime={e.last_change.created_at} title={absoluteTime(e.last_change.created_at)}>
          {relativeTime(e.last_change.created_at)}
        </time>
      </td>
    </>
  );
}

/** Errors on reads that are states, not failures: pruned, masked, missing. */
function ReadError({ error, path }: { error: unknown; path: string }) {
  if (isApiError(error)) {
    if (error.code === 'VERSION_PRUNED') {
      const d = error.details as unknown as VersionPrunedDetails;
      return (
        <div className="state-box">
          <strong>This version was reclaimed by retention.</strong>
          <p className="muted">
            {d.pruned ? `${d.pruned.changes} version(s) from ${d.pruned.from} up to ${d.pruned.to} were pruned` : 'Its content is no longer stored'}
            {d.rule ? ` under the rule ${d.rule.pattern} (keep ${d.rule.keep_versions ?? 'all'} versions).` : '.'}
          </p>
          {d.oldest_kept && (
            <Link className="btn btn-small" to={treeHref(path, d.oldest_kept)}>
              Read the oldest kept version ({d.oldest_kept})
            </Link>
          )}
          <p className="muted small mono">request_id {error.requestId}</p>
        </div>
      );
    }
    if (error.code === 'PATH_FORBIDDEN' && ('need_level' in error.details || 'path_level' in error.details)) {
      return (
        <div className="state-box">
          <strong>Masked: this path is above your key&apos;s level.</strong>
          <p className="muted">
            Path level {String(error.details.path_level ?? '?')}, your key needs level {String(error.details.need_level ?? '?')}. Ask for a key with a higher{' '}
            <span className="mono">max_level</span>.
          </p>
          <p className="muted small mono">request_id {error.requestId}</p>
        </div>
      );
    }
    if (error.code === 'NOT_FOUND') {
      return (
        <div className="state-box">
          <strong>Not found at this version.</strong>
          <p className="muted">
            <span className="mono">{path}</span> does not exist here, or your key may not read it.
          </p>
          <p className="muted small mono">request_id {error.requestId}</p>
        </div>
      );
    }
  }
  return <ErrorBox error={error} title="Could not read" />;
}

function FileView({ path, version }: { path: string; version: string }) {
  const navigate = useNavigate();
  const [params, setParams] = useSearchParams();
  const whoWrote = params.get('blame') === '1';
  const setWhoWrote = (on: boolean) =>
    setParams(
      (p) => {
        const n = new URLSearchParams(p);
        if (on) n.set('blame', '1');
        else n.delete('blame');
        return n;
      },
      { replace: true },
    );
  const file = useLoad((signal) => get<FileResponse>('/files', { path, ref: version }, signal), [path, version]);

  // humd answers a missing file with 404 or with 200 `exists: false`.
  const missing = (isApiError(file.error) && file.error.code === 'NOT_FOUND') || file.data?.exists === false;
  // A path typed without its trailing slash may be a directory.
  useEffect(() => {
    if (missing) {
      const ctl = new AbortController();
      get<TreeResponse>('/tree', { path: path + '/', ref: version, limit: 1 }, ctl.signal)
        .then(() => navigate(treeHref(path + '/', version), { replace: true }))
        .catch(() => {});
      return () => ctl.abort();
    }
  }, [missing, path, version, navigate]);

  if (file.data?.exists === false) {
    return (
      <div className="state-box">
        <strong>Not found at this version.</strong>
        <p className="muted">
          <span className="mono">{path}</span> does not exist at <span className="mono">{pinned(file.data.ref, file.data.seq, file.data.draft_rev)}</span>, or your key may
          not read it.
        </p>
      </div>
    );
  }
  if (file.error) return <ReadError error={file.error} path={path} />;
  if (file.loading && !file.data) return <Loading />;
  const f = file.data;
  if (!f) return null;
  const resolved = pinned(f.ref, f.seq, f.draft_rev);
  const otherDrafts = (f.active_changes ?? []).filter((a) => a.how === 'modified');
  // The strip follows a line; a draft or git version has no place on it.
  const strip = lineOf(version) ? <VersionStrip key={`${path} ${lineOf(version)}`} path={path} version={version} drafts={otherDrafts.length} /> : null;
  // Line origins follow main; a draft, git version or non-text file has none.
  const canBlame = f.ref === 'main' && !f.draft_rev && typeof f.content === 'string' && f.mode !== 'symlink' && !f.pruned;

  return (
    <div className="card flush">
      {strip}
      <div className="card-bar wrap">
        <span className="small">
          At <span className="mono">{resolved}</span>
        </span>
        <span className="small mono muted" title={f.blob}>
          {shortHash(f.blob)} · {formatBytes(f.size)}
          {f.total_lines ? ` · ${f.total_lines} lines` : ''}
          {f.mode && f.mode !== 'file' ? ` · ${f.mode}` : ''}
        </span>
        <span className="spacer" />
        {canBlame && (
          <span className="h-seg" role="group" aria-label="Line origins">
            <button type="button" aria-pressed={whoWrote} onClick={() => setWhoWrote(true)}>
              Who wrote it
            </button>
            <button type="button" aria-pressed={!whoWrote} onClick={() => setWhoWrote(false)}>
              Plain
            </button>
          </span>
        )}
        {otherDrafts.length > 0 && (
          <span className="small text-agent weight-500">
            {otherDrafts.length} open draft{otherDrafts.length === 1 ? '' : 's'} {otherDrafts.length === 1 ? 'touches' : 'touch'} this file
          </span>
        )}
      </div>
      {otherDrafts.length > 0 && (
        <ul className="hint-strip small">
          {otherDrafts.map((a) => (
            <li key={a.draft_id}>
              <Link to={`/drafts/${a.draft_id}`} className="mono">
                {a.draft_id}
              </Link>{' '}
              {a.title ? `“${a.title}” ` : ''}by {principalName(a.owner)}
              {a.agent_session ? ` (agent session ${a.agent_session})` : ''} · r{a.rev} · {a.state}
            </li>
          ))}
        </ul>
      )}
      {canBlame && whoWrote ? <BlameBody f={f} /> : <FileBody f={f} />}
    </div>
  );
}

function BlameBody({ f }: { f: FileResponse }) {
  const blame = useLoad((signal) => get<BlameResponse>('/blame', { path: f.path, ref: `main@${f.seq}` }, signal), [f.path, f.seq]);
  if (blame.loading && !blame.data) return <Loading label="Reading who wrote each line…" />;
  if (blame.error) {
    return (
      <>
        {missingRoute(blame.error) ? (
          <p className="pad small muted">
            This server cannot show who wrote each line yet. In the terminal: <span className="mono">hum blame {f.path}</span>
          </p>
        ) : (
          <ErrorBox error={blame.error} title="Could not read who wrote each line" />
        )}
        <FileBody f={f} />
      </>
    );
  }
  const b = blame.data;
  if (!b) return <FileBody f={f} />;
  const stopped = blameStopped(b);
  return (
    <>
      <FileBody f={f} cells={(n) => blameCells(b, n)} />
      {stopped && <p className="pad small muted">{stopped}</p>}
    </>
  );
}

function BlameCellView({ c }: { c: BlameCell | undefined }) {
  if (!c || !c.first) return <td className="bl" />;
  if (!c.cs) {
    return (
      <td className="bl bl-first muted" title="Changed before the oldest version compared">
        older
      </td>
    );
  }
  const title = `${firstLine(c.cs.message)} · ${absoluteTime(c.cs.created_at)}${c.cs.by.ticket ? ` · ${c.cs.by.ticket}` : ''}`;
  return (
    <td className="bl bl-first" title={title}>
      <Link to={`/main/${c.cs.seq}`} className="mono">
        {c.cs.seq}
      </Link>{' '}
      <span className={c.cs.by.agent_session ? 'text-agent' : undefined}>{blameWho(c.cs.by)}</span>
    </td>
  );
}

function FileBody({ f, cells }: { f: FileResponse; cells?: (lines: number) => (BlameCell | undefined)[] }) {
  if (f.pruned) {
    return (
      <div className="pad">
        <ReadErrorPruned d={f.pruned} />
      </div>
    );
  }
  if (typeof f.content === 'string') {
    const lines = f.content.split('\n');
    if (lines.length > 1 && lines[lines.length - 1] === '') lines.pop();
    if (f.mode === 'symlink') {
      return (
        <div className="pad">
          Symlink to <span className="mono">{f.content}</span>
        </div>
      );
    }
    const origin = cells?.(lines.length);
    return (
      <div className="code-scroll">
        <table className={`code-table mono${origin ? ' with-blame' : ''}`}>
          <tbody>
            {lines.map((l, i) => (
              <tr key={i} id={`L${i + 1}`} className={origin?.[i]?.first && i > 0 ? 'bl-run' : undefined}>
                {origin && <BlameCellView c={origin[i]} />}
                <td className="ln">
                  <a href={`#L${i + 1}`} aria-label={`Line ${i + 1}`}>
                    {i + 1}
                  </a>
                </td>
                <td className="code">{l}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    );
  }
  if (f.download_url) {
    return (
      <div className="pad state-box">
        <strong>Too large to show here ({formatBytes(f.size)}).</strong>
        <p className="muted">Files over 1 MB are served through a short-lived download link (5 minutes).</p>
        <a className="btn btn-small" href={f.download_url} rel="noreferrer noopener" download>
          Download
        </a>
      </div>
    );
  }
  return (
    <div className="pad state-box">
      <strong>Binary file, not shown.</strong>
      <p className="muted mono small">
        {f.blob} · {formatBytes(f.size)}
      </p>
    </div>
  );
}

function ReadErrorPruned({ d }: { d: VersionPrunedDetails }) {
  return (
    <div className="state-box">
      <strong>This version was reclaimed by retention.</strong>
      {d.oldest_kept && (
        <Link className="btn btn-small" to={treeHref(d.path, d.oldest_kept)}>
          Read {d.oldest_kept}
        </Link>
      )}
    </div>
  );
}

/** The file's history as a strip of dots above it, oldest left; open drafts sit at the right end. */
function VersionStrip({ path, version, drafts }: { path: string; version: string; drafts: number }) {
  const p = parseVersion(version);
  const line = p?.kind === 'line' ? p.line : 'main';
  const [cursor, setCursor] = useState<string | null>(null);
  const [older, setOlder] = useState<HistoryEntry[]>([]);
  const hist = useLoad((signal) => get<HistoryResponse>('/history', { path, ref: line, cursor, limit: 12 }, signal), [path, line, cursor]);
  // useLoad keeps the last page while the next loads; do not show it twice.
  const entries = [...older, ...(hist.loading ? [] : (hist.data?.entries ?? []))];
  const viewing = p?.kind === 'line' ? p.seq : null;
  // History on main continues into legacy/<repo>, whose seqs are another line's.
  const changes = entries.filter((e): e is HistoryEntry & { seq: number } => e.kind === 'change' && e.seq !== undefined && e.ref === line);
  // The change that produced what is on screen: newest at or before the viewed seq.
  const current = changes.find((e) => viewing === null || e.seq <= viewing);
  const newest = changes[0];
  if (hist.error) return null;
  return (
    <div className="h-strip">
      <div className="h-row">
        {hist.data?.next_cursor && (
          <button
            type="button"
            className="h-b sm"
            disabled={hist.loading}
            onClick={() => {
              setOlder(entries);
              setCursor(hist.data!.next_cursor);
            }}
          >
            Earlier
          </button>
        )}
        <ol className="dots" aria-label={`Versions of ${path}, oldest first`}>
          {[...entries].reverse().map((e, i) =>
            e.kind === 'pruned' && e.pruned ? (
              <li key={`p${i}`} className="pr" title={`${e.pruned.changes} versions reclaimed`}>
                <span>…</span>
              </li>
            ) : e.seq !== undefined ? (
              <li key={`${e.ref}@${e.seq}`} className={current === e ? 'on' : ''}>
                <Link to={treeHref(path, lineAt(e.ref, e.seq))} aria-current={current === e ? 'true' : undefined} title={`${lineAt(e.ref, e.seq)}: ${firstLine(e.message)}`}>
                  <i />
                  <span className="mono">{e.seq}</span>
                </Link>
              </li>
            ) : null,
          )}
          {drafts > 0 && (
            <li className="dr">
              <i />
              <span>{drafts === 1 ? '1 draft' : `${drafts} drafts`}</span>
            </li>
          )}
        </ol>
      </div>
      {current && (
        <p className="h-m h-s">
          Showing {current.seq}
          {current === newest ? ', the newest change to this file' : ''}: {firstLine(current.message)}
          {current.by && (
            <>
              , <Who by={current.by} />
            </>
          )}
          .
        </p>
      )}
    </div>
  );
}
