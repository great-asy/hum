import { useMemo, useState } from 'react';
import { Command, CopyButton, ErrorBox, Loading, initials } from '../../components/ui';
import { get, isApiError } from '../../lib/api';
import { absoluteTime, relativeTime } from '../../lib/format';
import { useLoad } from '../../lib/hooks';
import { useSession } from '../../lib/session';
import type { Key, KeyIssued, KeyList } from '../../lib/types';
import { principalName } from '../../lib/version';
import { useWrite } from './AdminLayout';

// Keys: a person signs a narrower key for an agent, so keys form a tree.
// The page draws the tree (by parent_key_id), revokes a key and says which
// keys under it go too, and issues a session key for an agent.

/** Ops that widen what a key can do, marked in yellow. */
const STRONG = new Set(['merge', 'issue', 'admin']);
const AGENT_OPS = ['read', 'write', 'merge'];
const TTLS = [1, 4, 12, 24];

interface Row {
  k: Key;
  depth: number;
}

/** Depth-first order: each key followed by the keys it issued. */
export function keyTree(keys: Key[]): Row[] {
  const byParent = new Map<string, Key[]>();
  const ids = new Set(keys.map((k) => k.key_id));
  const roots: Key[] = [];
  for (const k of keys) {
    if (k.parent_key_id && ids.has(k.parent_key_id)) {
      const l = byParent.get(k.parent_key_id) ?? [];
      l.push(k);
      byParent.set(k.parent_key_id, l);
    } else roots.push(k);
  }
  const out: Row[] = [];
  const walk = (k: Key, depth: number) => {
    out.push({ k, depth });
    for (const c of byParent.get(k.key_id) ?? []) walk(c, depth + 1);
  };
  for (const r of roots) walk(r, 0);
  return out;
}

/** Keys that go when `id` is revoked: its whole subtree. */
export function under(keys: Key[], id: string): Key[] {
  const out: Key[] = [];
  const stack = [id];
  while (stack.length) {
    const p = stack.pop()!;
    for (const k of keys) {
      if (k.parent_key_id === p && !k.revoked_at && !expired(k)) {
        out.push(k);
        stack.push(k.key_id);
      }
    }
  }
  return out;
}

function expired(k: Key): boolean {
  return !!k.expires_at && Date.parse(k.expires_at) <= Date.now();
}

function label(k: Key): string {
  if (k.kind === 'session') return k.agent_session ?? k.name ?? k.key_id;
  return k.name || k.key_id;
}

export function KeysPage() {
  const { me, can } = useSession();
  const [showRevoked, setShowRevoked] = useState(false);
  const list = useLoad(
    async (signal) => {
      // Oldest first on the server: read every page so new keys are not cut off.
      const all: Key[] = [];
      let cursor: string | null = null;
      do {
        const r: KeyList = await get<KeyList>('/keys', { include_revoked: showRevoked || undefined, limit: 500, cursor }, signal);
        all.push(...r.keys);
        cursor = r.next_cursor;
      } while (cursor);
      return { keys: all, next_cursor: null } as KeyList;
    },
    [showRevoked],
  );
  const keys = useMemo(() => list.data?.keys ?? [], [list.data]);
  const rows = useMemo(() => keyTree(keys), [keys]);
  const revoke = useWrite<Key>();
  const [asking, setAsking] = useState<string | null>(null);

  const live = keys.filter((k) => !k.revoked_at && !expired(k));
  const people = live.filter((k) => k.kind === 'person').length;
  const services = live.filter((k) => k.kind === 'service' || k.kind === 'build').length;
  const sessions = live.filter((k) => k.kind === 'session').length;

  return (
    <div className="h-g2">
      <div>
        <div className="h-hd">
          <h1>Keys</h1>
          <span className="h-m h-s">
            {people} {people === 1 ? 'person' : 'people'}, {services} {services === 1 ? 'service' : 'services'}, {sessions} agent{' '}
            {sessions === 1 ? 'session' : 'sessions'}
          </span>
          <label className="r h-sel">
            <input type="checkbox" checked={showRevoked} onChange={(e) => setShowRevoked(e.target.checked)} /> Revoked keys
          </label>
        </div>
        <ErrorBox error={list.error} title="Could not list keys" onRetry={list.reload} />
        <ErrorBox error={revoke.error} title="Could not revoke the key" />
        {list.loading && !list.data && <Loading label="Reading keys…" />}
        {rows.length > 0 && (
          <div className="h-tablewrap">
            <table className="h-tbl">
              <thead>
                <tr>
                  <th scope="col">Key</th>
                  <th scope="col">Can touch</th>
                  <th scope="col">Can do</th>
                  <th scope="col">Ends</th>
                  <th scope="col">Used</th>
                  <th scope="col">
                    <span className="sr-only">Revoke</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                {rows.map(({ k, depth }) => {
                  const kids = under(keys, k.key_id);
                  const mine = k.key_id === me?.key_id;
                  return (
                    <tr key={k.key_id} className={k.revoked_at || expired(k) ? 'off' : undefined}>
                      <td>
                        <span className="h-who" style={{ paddingLeft: depth * 18 }}>
                          <span className={`h-av${k.kind === 'session' ? ' ag' : ''}`} aria-hidden="true">
                            {k.kind === 'session' ? initials(k.agent_runtime || 'agent') : initials(principalName(k.principal))}
                          </span>
                          <span>
                            <b className="mono">{label(k)}</b>{' '}
                            <span className="h-m">
                              {k.kind === 'session' ? `for ${principalName(k.principal)}` : k.kind === 'person' ? principalName(k.principal) : k.kind}
                              {mine ? ', this key' : ''}
                            </span>
                          </span>
                        </span>
                      </td>
                      <td className="mono h-s">{k.paths.join(' ')}</td>
                      <td>
                        <span className="h-ops">
                          {k.ops.map((o) => (
                            <span key={o} className={STRONG.has(o) ? 'hi' : undefined}>
                              {o}
                            </span>
                          ))}
                        </span>
                      </td>
                      <td className="h-s h-m">
                        {k.revoked_at ? (
                          <span title={k.revoked_reason ?? undefined}>revoked {relativeTime(k.revoked_at)}</span>
                        ) : k.expires_at ? (
                          <span title={absoluteTime(k.expires_at)}>{expired(k) ? `ended ${relativeTime(k.expires_at)}` : relativeTime(k.expires_at)}</span>
                        ) : (
                          'never'
                        )}
                      </td>
                      <td className="h-s h-m">{k.last_used_at ? relativeTime(k.last_used_at) : 'not yet'}</td>
                      <td>
                        {!k.revoked_at && !expired(k) && !mine && (
                          asking === k.key_id ? (
                            <span className="h-row">
                              <button
                                type="button"
                                className="h-b sm dng"
                                disabled={revoke.busy}
                                onClick={async () => {
                                  const r = await revoke.run('DELETE', `/keys/${encodeURIComponent(k.key_id)}`, undefined, { reason: 'revoked in the web UI' });
                                  if (r) {
                                    setAsking(null);
                                    list.reload();
                                  }
                                }}
                              >
                                Revoke{kids.length ? ` ${kids.length + 1} keys` : ''}
                              </button>
                              <button type="button" className="h-b sm" onClick={() => setAsking(null)}>
                                Keep
                              </button>
                            </span>
                          ) : (
                            <button type="button" className="h-b sm" disabled={!can('issue')} onClick={() => setAsking(k.key_id)}>
                              Revoke
                            </button>
                          )
                        )}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
        {asking && under(keys, asking).length > 0 && (
          <p className="h-s h-pad h-warn">
            Revoking {label(keys.find((k) => k.key_id === asking)!)} also revokes the {under(keys, asking).length} keys issued under it:{' '}
            {under(keys, asking)
              .map(label)
              .join(', ')}
            .
          </p>
        )}
        <p className="h-m h-s h-pad">You see the keys you issued and the keys under them; an admin sees every key. Secrets are never shown again.</p>
      </div>
      <aside>{me && can('issue') ? <NewAgentKey me={me} onIssued={list.reload} /> : null}</aside>
    </div>
  );
}

function NewAgentKey({ me, onIssued }: { me: Key; onIssued: () => void }) {
  const [path, setPath] = useState(me.paths[0] ?? '/');
  const [ops, setOps] = useState<string[]>(() => ['read', 'write'].filter((o) => me.ops.includes(o)));
  const [ttl, setTtl] = useState(12);
  const [session, setSession] = useState('');
  const [runtime, setRuntime] = useState('');
  const [issued, setIssued] = useState<KeyIssued | null>(null);
  const issue = useWrite<KeyIssued>();
  const allowed = AGENT_OPS.filter((o) => me.ops.includes(o));
  const sessionName = session.trim();
  const valid = path.startsWith('/') && path.endsWith('/') && ops.length > 0 && sessionName !== '';
  const command = `hum key create --kind session --session ${sessionName || '<name>'} --paths ${path} --ops ${ops.join(',')} --ttl ${ttl}h${runtime ? ` --runtime ${runtime}` : ''}`;

  return (
    <section className="h-panel">
      <div className="ph">
        <h2 className="h-h3">New key for an agent</h2>
      </div>
      <form
        className="h-form"
        onSubmit={async (e) => {
          e.preventDefault();
          if (!valid) return;
          const body = { kind: 'session', paths: [path], ops, expires_in: ttl * 3600, agent_session: sessionName, agent_runtime: runtime || undefined, name: sessionName };
          const r = await issue.run('POST', '/keys', body);
          if (!r) onIssued();
          if (r) {
            setIssued(r);
            onIssued();
          }
        }}
      >
        <label>
          Folder it can touch
          <input className="mono" value={path} onChange={(e) => setPath(e.target.value)} placeholder="/repo/dir/" />
        </label>
        <fieldset>
          <legend>What it can do</legend>
          {allowed.map((o) => (
            <label key={o} className="inline">
              <input type="checkbox" checked={ops.includes(o)} onChange={(e) => setOps((s) => (e.target.checked ? [...s, o] : s.filter((x) => x !== o)))} /> {o}
            </label>
          ))}
        </fieldset>
        <p className="h-m h-s">
          {ops.includes('merge')
            ? 'This key can merge its own drafts into main.'
            : ops.includes('write')
              ? 'This key can write drafts, but a person has to merge them.'
              : 'This key can only read.'}
        </p>
        <label>
          Session name
          <input className="mono" value={session} onChange={(e) => setSession(e.target.value)} placeholder="s_fix-diff3" />
        </label>
        <label>
          Agent (optional)
          <input className="mono" value={runtime} onChange={(e) => setRuntime(e.target.value)} placeholder="claude-code" />
        </label>
        <label>
          Ends in
          <select value={ttl} onChange={(e) => setTtl(Number(e.target.value))}>
            {TTLS.map((h) => (
              <option key={h} value={h}>
                {h} h
              </option>
            ))}
          </select>
        </label>
        <Command text={command} />
        <div className="h-row">
          <button type="submit" className="h-b pri" disabled={!valid || issue.busy || issued !== null}>
            {issue.busy ? 'Creating…' : 'Create key'}
          </button>
          <span className="h-m h-s">It can never be wider than {me.name || 'your key'}. The secret is shown once.</span>
        </div>
        <ErrorBox error={issue.error} title="Could not create the key">
          {isApiError(issue.error) && issue.error.code === 'SECRET_NOT_REPLAYABLE' && (
            <p className="h-s">
              The key was created, but its secret was lost on the way. Revoke <span className="mono">{String(issue.error.details.key_id ?? '')}</span> in
              the list and create a new one.
            </p>
          )}
        </ErrorBox>
        {issued && (
          <div className="h-secret" role="status">
            <p>
              <b>Key for {issued.key.agent_session}.</b> Copy it now; hum does not keep it.
            </p>
            <div className="h-cmd">
              <code>{issued.secret}</code>
              <CopyButton text={issued.secret} />
            </div>
            <button type="button" className="h-b sm" onClick={() => setIssued(null)}>
              I have stored it
            </button>
          </div>
        )}
      </form>
    </section>
  );
}
