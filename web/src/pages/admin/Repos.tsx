import { useEffect, useState } from 'react';
import { Link } from 'react-router';
import { Command, ErrorBox, Loading, Status } from '../../components/ui';
import { get, isApiError } from '../../lib/api';
import { loadGreen } from '../../lib/checks';
import { relativeTime } from '../../lib/format';
import { useLoad } from '../../lib/hooks';
import { useSession } from '../../lib/session';
import type { HistoryResponse, Job, Repo, RepoList } from '../../lib/types';
import { useWrite } from './AdminLayout';

// Repos and imports: one row per repo says whether its code is in, which
// side is the source of truth and how far git has been written back. There
// is no endpoint that lists import jobs, so the page remembers in this tab
// the jobs it started and follows them by id.

const JOBS_KEY = 'hum.admin.jobs';
const POLL_MS = 2000;

// Jobs are remembered per signed-in key, so another key in this tab does not inherit them.
let jobsKey = JOBS_KEY;

function savedJobs(): string[] {
  try {
    return JSON.parse(sessionStorage.getItem(jobsKey) ?? '[]') as string[];
  } catch {
    return [];
  }
}

function rememberJob(id: string) {
  try {
    sessionStorage.setItem(jobsKey, JSON.stringify([id, ...savedJobs().filter((j) => j !== id)].slice(0, 10)));
  } catch {
    // storage blocked: the job is followed until the page is left
  }
}

function forgetJob(id: string) {
  try {
    sessionStorage.setItem(jobsKey, JSON.stringify(savedJobs().filter((j) => j !== id)));
  } catch {
    // nothing stored
  }
}

function truth(r: Repo): { text: string; note?: string } {
  if (r.mode === 'follow') return { text: 'git, hum follows', note: 'read-only in hum' };
  if (r.mode === 'frozen') return { text: 'frozen', note: 'no writes' };
  return { text: 'hum' };
}

export function ReposPage() {
  const { can, me } = useSession();
  const admin = can('admin');
  jobsKey = `${JOBS_KEY}.${me?.key_id ?? ''}`;
  const repos = useLoad((signal) => get<RepoList>('/repos', undefined, signal), []);
  const green = useLoad((signal) => loadGreen(signal), []);
  const last = useLoad(
    (signal) =>
      repos.data
        ? Promise.all(
            repos.data.repos.map((r) =>
              get<HistoryResponse>('/history', { path: r.prefix, limit: 1 }, signal)
                .then((h) => [r.name, h.entries[0]?.seq ?? null] as const)
                .catch(() => [r.name, null] as const),
            ),
          ).then((x) => new Map(x))
        : undefined,
    [repos.data],
  );
  const [jobs, setJobs] = useState<string[]>(savedJobs);
  const [showNew, setShowNew] = useState(false);
  const rs = repos.data?.repos ?? [];
  const following = rs.filter((r) => r.mode === 'follow').length;

  return (
    <div>
      <div className="h-hd">
        <h1>Repos</h1>
        <span className="h-m h-s">
          {rs.length} in use{following ? `, ${following} following git` : ''}
        </span>
        {admin && (
          <span className="r">
            <button type="button" className="h-b pri" onClick={() => setShowNew((s) => !s)} aria-expanded={showNew}>
              Import a git repo
            </button>
          </span>
        )}
      </div>
      {showNew && admin && (
        <NewImport
          repos={rs}
          onCreated={repos.reload}
          onStarted={(job) => {
            rememberJob(`${job.kind}:${job.job_id}`);
            setJobs(savedJobs());
            setShowNew(false);
            repos.reload();
          }}
        />
      )}
      {admin &&
        jobs.map((id) => (
          <JobRow
            key={id}
            id={id}
            onDone={repos.reload}
            onGone={() => {
              forgetJob(id);
              setJobs(savedJobs());
            }}
          />
        ))}
      <ErrorBox error={repos.error} title="Could not list repos" onRetry={repos.reload} />
      {repos.loading && !repos.data && <Loading label="Reading repos…" />}
      {rs.length > 0 && (
        <div className="h-tablewrap">
          <table className="h-tbl">
            <thead>
              <tr>
                <th scope="col">Repo</th>
                <th scope="col">Source of truth</th>
                <th scope="col">Last change</th>
                <th scope="col">Verified main</th>
                <th scope="col">Copied back to git</th>
                {admin && (
                  <th scope="col">
                    <span className="sr-only">Export</span>
                  </th>
                )}
              </tr>
            </thead>
            <tbody>
              {rs.map((r) => {
                const t = truth(r);
                const head = last.data?.get(r.name) ?? null;
                const g = green.data?.get(r.name);
                return (
                  <tr key={r.name}>
                    <td>
                      <Link className="mono tt" to={`/tree/${encodeURIComponent(r.name)}/`}>
                        {r.prefix}
                      </Link>
                      {r.remote_url && <div className="h-m h-s mono">from {r.remote_url}</div>}
                    </td>
                    <td className="h-s">
                      {t.text}
                      {t.note && <div className="h-m">{t.note}</div>}
                    </td>
                    <td className="h-s mono">{head ? <Link to={`/main/${head}`}>{head}</Link> : <span className="h-m">none</span>}</td>
                    <td className="h-s">
                      {g ? (
                        <>
                          <span className="mono">{g.seq}</span>
                          {head && head > g.seq ? <span className="h-m">, newer ones not checked</span> : null}
                        </>
                      ) : (
                        <span className="h-m">no checks</span>
                      )}
                    </td>
                    <td className="h-s">
                      {r.export_remote ? (
                        r.last_exported_seq ? (
                          <>
                            <span className="mono">{r.last_exported_seq}</span>
                            {head && head > r.last_exported_seq ? <span className="h-m">, main is at {head}</span> : null}
                          </>
                        ) : (
                          <span className="h-m">not yet</span>
                        )
                      ) : (
                        <span className="h-m">off</span>
                      )}
                    </td>
                    {admin && (
                      <td>
                        {r.export_remote && (
                          <ExportButton
                            repo={r}
                            onStarted={(job) => {
                              rememberJob(`${job.kind}:${job.job_id}`);
                              setJobs(savedJobs());
                            }}
                          />
                        )}
                      </td>
                    )}
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      <p className="h-m h-s h-pad">hum cannot list import and export jobs yet; this tab follows the ones started here.</p>
    </div>
  );
}

function NewImport({ repos, onCreated, onStarted }: { repos: Repo[]; onCreated: () => void; onStarted: (j: Job) => void }) {
  const [name, setName] = useState('');
  const [url, setUrl] = useState('');
  const [branch, setBranch] = useState('');
  const create = useWrite<Repo>();
  const start = useWrite<Job>();
  const exists = repos.some((r) => r.name === name);
  const valid = /^[a-z0-9][a-z0-9._-]{0,62}$/.test(name) && url.trim() !== '';
  return (
    <form
      className="h-panel h-form wide"
      onSubmit={async (e) => {
        e.preventDefault();
        if (!valid) return;
        if (!exists) {
          // A repo made on an earlier try (its import failed) counts as made.
          const r = await create.run('POST', '/repos', { name }, undefined, ['ALREADY_EXISTS']);
          if (!r) return;
          onCreated();
        }
        const job = await start.run('POST', '/imports', { repo: name, remote_url: url.trim(), branch: branch.trim() || undefined });
        if (job) onStarted(job);
      }}
    >
      <label>
        Repo name
        <input className="mono" value={name} onChange={(e) => setName(e.target.value)} placeholder="web" />
      </label>
      <label>
        Git URL
        <input className="mono" value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://git.example.com/team/web.git" />
      </label>
      <label>
        Branch (optional)
        <input className="mono" value={branch} onChange={(e) => setBranch(e.target.value)} placeholder="main" />
      </label>
      <Command text={`hum import-git ${url.trim() || '<git url>'} --to /${name || '<repo>'}/${branch.trim() ? ` --branch ${branch.trim()}` : ''} --wait`} />
      <div className="h-row">
        <button type="submit" className="h-b pri" disabled={!valid || create.busy || start.busy}>
          {exists ? 'Import into it' : 'Create the repo and import'}
        </button>
        <span className="h-m h-s">{exists ? `/${name}/ exists; the import fills it.` : 'Creates an empty repo first.'}</span>
      </div>
      <ErrorBox error={create.error} title="Could not create the repo" />
      <ErrorBox error={start.error} title="Could not start the import" />
    </form>
  );
}

function ExportButton({ repo, onStarted }: { repo: Repo; onStarted: (j: Job) => void }) {
  const start = useWrite<Job>();
  return (
    <>
      <button
        type="button"
        className="h-b sm"
        disabled={start.busy}
        onClick={async () => {
          const j = await start.run('POST', '/exports', { repo: repo.name });
          if (j) onStarted(j);
        }}
      >
        Export now
      </button>
      <ErrorBox error={start.error} title="Could not start the export" />
    </>
  );
}

/** A job started from this tab, read again every 2 s until it ends. */
function JobRow({ id: saved, onDone, onGone }: { id: string; onDone: () => void; onGone: () => void }) {
  const [kind, id] = saved.includes(':') ? (saved.split(':', 2) as [string, string]) : ['import', saved];
  const [job, setJob] = useState<Job | null>(null);
  const [error, setError] = useState<unknown>(null);
  useEffect(() => {
    let live = true;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const ctl = new AbortController();
    const tick = async () => {
      try {
        const j = await get<Job>(`/${kind === 'export' ? 'exports' : 'imports'}/${encodeURIComponent(id)}`, undefined, ctl.signal);
        if (!live) return;
        setJob(j);
        setError(null);
        if (j.state === 'queued' || j.state === 'running') timer = setTimeout(tick, POLL_MS);
        else onDone();
      } catch (e) {
        if (!live) return;
        if (isApiError(e) && e.status === 404) {
          onGone();
          return;
        }
        setError(e);
        // A dropped connection or a busy server: keep following.
        if (!isApiError(e) || e.status === 0 || e.status >= 500 || e.retryable) timer = setTimeout(tick, POLL_MS * 3);
      }
    };
    void tick();
    return () => {
      live = false;
      ctl.abort();
      if (timer) clearTimeout(timer);
    };
    // onDone changes identity each render; the job id is what matters.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [id, kind]);
  if (error)
    return (
      <ErrorBox error={error} title={`Could not read job ${id}`}>
        <button type="button" className="h-b sm" onClick={onGone}>
          Stop following it
        </button>
      </ErrorBox>
    );
  if (!job) return null;
  const p = job.progress;
  const tone = job.state === 'failed' ? 'r' : job.state === 'succeeded' ? 'g' : 'b';
  return (
    <div className="h-job">
      <div className="h-row">
        <b className="mono">/{job.repo}/</b>
        <span className="h-m h-s">
          {job.kind} {job.job_id}, started {relativeTime(job.started_at ?? job.created_at)}
        </span>
        <span className="r">
          <Status tone={tone}>{job.state}</Status>
        </span>
      </div>
      {p && (p.done !== undefined || p.total) ? (
        <p className="h-s h-m">
          {p.done ?? 0}
          {p.total ? ` of ${p.total}` : ''} {job.kind === 'import' ? 'commits' : 'changes'}
          {p.last_git_sha ? `, at git ${p.last_git_sha.slice(0, 12)}` : ''}
        </p>
      ) : null}
      {job.result && (
        <p className="h-s h-m">
          {Object.entries(job.result)
            .filter(([, v]) => typeof v === 'number' || typeof v === 'string' || typeof v === 'boolean')
            .map(([k, v]) => `${k.replace(/_/g, ' ')} ${String(v)}`)
            .join(', ')}
        </p>
      )}
      {job.error && <p className="h-s h-red">{job.error.code}: {job.error.message}</p>}
    </div>
  );
}
