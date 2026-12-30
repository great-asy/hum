import { Link, useParams } from 'react-router';
import { DiffFile } from '../components/DiffView';
import { VersionNotes } from '../components/Notes';
import { RevertButton } from '../components/Revert';
import { Command, Empty, ErrorBox, Icon, Loading, runtimeName } from '../components/ui';
import { get, isApiError } from '../lib/api';
import { isFailing, latestPerCheck, loadGreen, loadVersionChecks } from '../lib/checks';
import { absoluteTime, firstLine, isAgent, plural, relativeTime } from '../lib/format';
import { useLoad } from '../lib/hooks';
import { useSession } from '../lib/session';
import type { Attestation, Changeset, DiffEntry, DiffResponse, HiddenChangeset, Key, Pointer, Repo } from '../lib/types';
import { principalName, treeHref } from '../lib/version';

// One version of main: who asked for it and through which key, session and
// draft it came in, what it changed, and how its checks stand. Revert has
// no endpoint yet (batch 3).

const OPEN_FILES = 3;

interface Loaded {
  cs: Changeset;
  diffs: DiffEntry[];
  checks: Attestation[];
  green: Map<string, Pointer>;
  key: Key | null;
}

/** The repos a changeset touches, by prefix. */
function reposOf(cs: Changeset, repos: Repo[]): Repo[] {
  return repos.filter((r) => cs.files.some((f) => f.path.startsWith(r.prefix)));
}

export function ChangePage() {
  const { seq: raw } = useParams();
  const seq = Number(raw);
  const { repos } = useSession();
  const valid = Number.isInteger(seq) && seq >= 1;

  const data = useLoad<Loaded | HiddenChangeset>(
    (signal) => {
      if (!valid) return undefined;
      return (async () => {
        const c = await get<Changeset | HiddenChangeset>(`/changesets/${seq}`, undefined, signal);
        if ('hidden' in c && c.hidden) return c;
        const cs = c as Changeset;
        const touched = reposOf(cs, repos);
        const [diffs, checks, green, key] = await Promise.all([
          Promise.all(
            touched.map((r) =>
              get<DiffResponse>('/diff', { from: `main@${seq - 1}`, to: `main@${seq}`, prefix: r.prefix, format: 'unified' }, signal).then((d) => d.entries),
            ),
          ).then((x) => x.flat()),
          loadVersionChecks(seq, signal),
          loadGreen(signal),
          cs.by.key_id
            ? get<Key>(`/keys/${encodeURIComponent(cs.by.key_id)}`, undefined, signal).catch((e: unknown) => {
                if (isApiError(e) && e.status < 500) return null;
                throw e;
              })
            : Promise.resolve(null),
        ]);
        return { cs, diffs, checks, green, key };
      })();
    },
    [seq, repos],
  );

  if (!valid) return <Empty title="Not a version number">Versions on main are whole numbers, for example /main/1240.</Empty>;
  if (data.error) return <ErrorBox error={data.error} title={`Could not read main@${seq}`} onRetry={data.reload} />;
  // useLoad keeps the previous version while the next one loads.
  if (!data.data || ('hidden' in data.data ? data.data.seq : data.data.cs.seq) !== seq) return <Loading label={`Reading main@${seq}…`} />;
  if ('hidden' in data.data) {
    return (
      <div>
        <div className="h-hd">
          <h1>A change you cannot see</h1>
          <span className="h-v">main@{seq}</span>
        </div>
        <p className="h-m">
          main@{seq} was written {relativeTime(data.data.created_at)}, but your key cannot read any of its files.
        </p>
      </div>
    );
  }

  const { cs, diffs, checks, green, key } = data.data;
  const touched = reposOf(cs, repos);
  const latest = latestPerCheck(checks);
  const failed = latest.filter(isFailing);
  const passed = latest.filter((a) => a.status === 'pass');
  const by = cs.by;
  const person = principalName(by.on_behalf_of || by.author);
  const agent = isAgent(by);
  const root = touched[0]?.prefix;
  const shownPaths = new Set(diffs.map((d) => d.path));
  const notShown = cs.files.filter((f) => !shownPaths.has(f.path));

  return (
    <div>
      <div className="h-hd">
        <h1>{firstLine(cs.message)}</h1>
        <span className="h-v">main@{seq}</span>
        <span className="r h-row">
          {root && (
            <Link className="h-sel" to={treeHref(root, `main@${seq}`)}>
              Browse at {seq}
            </Link>
          )}
          {seq > 1 && (
            <Link className="h-sel" to={`/main/${seq - 1}`}>
              Previous
            </Link>
          )}
          <Link className="h-sel" to={`/main/${seq + 1}`}>
            Next
          </Link>
          <RevertButton seq={seq} />
        </span>
      </div>
      {cs.reverts && (
        <p className="h-s">
          Takes back <Link to={`/main/${cs.reverts.replace(/^main@/, '')}`}>{cs.reverts}</Link>.
        </p>
      )}
      {cs.message.includes('\n') && <p className="h-msg">{cs.message.slice(cs.message.indexOf('\n') + 1).trim()}</p>}

      <ol className="h-prov" aria-label="Where this change came from">
        <li>
          <b>{person}</b>
          {agent ? 'asked for it' : 'wrote it'}
          {by.ticket ? `, ticket ${by.ticket}` : ''}
        </li>
        <li>
          <b>{key?.name ? `Key ${key.name}` : by.key_id ? `Key ${by.key_id.slice(0, 12)}…` : 'Key'}</b>
          {key ? `${key.paths.join(' ')}, ${key.ops.join(', ')}` : 'Only its owner, issuer or an admin can see the key.'}
        </li>
        <li className={agent ? 'ag' : 'none'}>
          <b>{agent ? `${by.agent_runtime ? runtimeName(by.agent_runtime) : 'Agent'}${by.agent_session ? ` session ${by.agent_session}` : ''}` : 'No agent'}</b>
          {agent ? (by.agent_model ?? '') : 'Written by a person'}
        </li>
        <li className={cs.draft_id ? '' : 'none'}>
          <b>{cs.draft_id ? `Draft r${cs.draft_rev ?? '?'}` : 'No draft'}</b>
          {cs.draft_id ? (
            <>
              <Link to={`/drafts/${cs.draft_id}`}>{cs.draft_id}</Link>, {plural(cs.file_count, 'file')}
            </>
          ) : (
            cs.kind.replace(/_/g, ' ')
          )}
        </li>
        <li>
          <b>Merged</b>
          <span title={absoluteTime(cs.created_at)}>{relativeTime(cs.created_at)}</span>, as main@{seq}
          {cs.auto_merged_files ? `, ${plural(cs.auto_merged_files, 'file')} merged automatically` : ''}
        </li>
        <li className={failed.length ? 'bad' : passed.length ? 'ok' : 'none'}>
          <b className={failed.length ? 'h-red' : undefined}>
            {failed.length ? (failed.length === 1 ? `${failed[0]!.check} failed` : `${failed.length} checks failed`) : passed.length ? 'Checks passed' : latest.length ? 'No check passed' : 'No checks'}
          </b>
          {latest.length ? `${passed.length} of ${latest.length} passed` : 'Nothing reported yet'}
        </li>
      </ol>

      <div className="h-g2">
        <div>
          {diffs.length === 0 && <Empty title="No file changes you can read" />}
          {diffs.map((d, i) => (
            <DiffFile key={d.path} entry={d} defaultOpen={i < OPEN_FILES} />
          ))}
          {notShown.length > 0 && (
            <p className="h-m h-s h-pad">
              {plural(notShown.length, 'more file')} outside the repos listed for your key: {notShown.map((f) => f.path).join(', ')}
            </p>
          )}
          {cs.git_commits && cs.git_commits.length > 0 && (
            <p className="h-m h-s h-pad">
              Git commit{cs.git_commits.length > 1 ? 's' : ''}: <span className="mono">{cs.git_commits.map((g) => g.slice(0, 12)).join(', ')}</span>
            </p>
          )}
        </div>
        <aside className="h-side">
          <div>
            <h3>Checks on main@{seq}</h3>
            {latest.length === 0 ? (
              <p className="h-m h-s">No check has reported on this version.</p>
            ) : (
              <ul className="h-chk">
                {latest.map((a) => (
                  <li key={a.attestation_id} className={isFailing(a) ? 'bad' : a.status === 'pass' ? 'y' : 'z'}>
                    <Icon name={isFailing(a) ? 'x' : a.status === 'pass' ? 'check' : 'dash'} />
                    <div>
                      <b className={isFailing(a) ? 'h-red' : undefined}>
                        {a.check} {a.status === 'pass' ? 'passed' : a.status === 'fail' ? 'failed' : a.status}
                      </b>
                      <p className="h-m h-s">
                        {a.summary ? `${a.summary}, ` : ''}reported by {principalName(a.reporter)} {relativeTime(a.created_at)}
                        {a.self_reported ? ' (self-reported)' : ''}
                      </p>
                      {a.watch.length > 0 && <p className="h-m h-s">Watches {a.watch.join(', ')}</p>}
                      {a.url && /^https?:\/\//i.test(a.url) && (
                        <a className="h-s" href={a.url} target="_blank" rel="noreferrer noopener">
                          Open log
                        </a>
                      )}
                    </div>
                  </li>
                ))}
              </ul>
            )}
          </div>
          {touched.length > 0 && (
            <div>
              <h3>What this holds up</h3>
              {touched.map((r) => {
                const g = green.get(r.name);
                return (
                  <p key={r.name} className="h-s">
                    {!g ? (
                      <>
                        <span className="mono">{r.prefix}</span> has no verified version yet.
                      </>
                    ) : g.seq >= seq ? (
                      <>
                        <span className="mono">{r.prefix}</span> is verified up to <span className="h-v">main@{g.seq}</span>, which includes this change.
                      </>
                    ) : (
                      <>
                        Verified main for <span className="mono">{r.prefix}</span> stays at <span className="h-v">main@{g.seq}</span> until this passes. New drafts can still start from there.
                      </>
                    )}
                  </p>
                );
              })}
            </div>
          )}
          <div>
            <h3>Notes</h3>
            <VersionNotes seq={seq} repos={touched} />
          </div>
          <div>
            <h3>Same thing in the terminal</h3>
            <Command text={`hum show main@${seq} --patch`} />
            <Command text={`hum revert main@${seq}`} />
            <p className="h-m h-s h-note">Reverting opens a draft that takes this change back on top of main; history stays as it is, and the draft is reviewed and merged like any other.</p>
          </div>
        </aside>
      </div>
    </div>
  );
}
