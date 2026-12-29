import { useState } from 'react';
import { Command, CopyButton, ErrorBox, Loading, Status } from '../../components/ui';
import { get, isApiError } from '../../lib/api';
import { absoluteTime, relativeTime } from '../../lib/format';
import { useLoad } from '../../lib/hooks';
import type { Webhook, WebhookCreated, WebhookList } from '../../lib/types';
import { useWrite } from './AdminLayout';

// Webhooks: the top line says whether every address is receiving. A hook
// that is retrying or paused is the one that needs a person.

const TYPES = ['changeset.merged', 'draft.conflict', 'draft.created', 'draft.revised', 'draft.state_changed', 'attestation.added', 'ref.green_advanced'];

function stateOf(h: Webhook): { tone?: 'g' | 'r' | 'y'; text: string } {
  if (h.state === 'paused') return { tone: 'r', text: 'paused' };
  if (h.state === 'retrying')
    return {
      tone: 'y',
      text: `retrying${h.attempts ? `, ${h.attempts} attempts` : ''}${h.next_attempt_at ? `, next ${relativeTime(h.next_attempt_at)}` : ''}`,
    };
  return { text: `nothing waiting, at event ${h.cursor}` };
}

export function WebhooksPage() {
  const list = useLoad((signal) => get<WebhookList>('/webhooks', undefined, signal), []);
  const del = useWrite<unknown>();
  const [asking, setAsking] = useState<string | null>(null);
  const hooks = list.data?.webhooks ?? [];
  const failing = hooks.filter((h) => h.state !== 'active').length;

  return (
    <div className="h-g2">
      <div>
        <div className="h-hd">
          <h1>Webhooks</h1>
          {hooks.length > 0 && (
            <span className="r">
              {failing ? <Status tone="r">{failing === 1 ? '1 is not receiving' : `${failing} are not receiving`}</Status> : <Status tone="g">All receiving</Status>}
            </span>
          )}
        </div>
        <p className="h-m h-s">hum keeps retrying an address that does not answer. The error below each one is the last answer it got.</p>
        <ErrorBox error={list.error} title="Could not list webhooks" onRetry={list.reload} />
        <ErrorBox error={del.error} title="Could not remove the webhook" />
        {list.loading && !list.data && <Loading label="Reading webhooks…" />}
        {list.data && hooks.length === 0 && <p className="h-empty">No webhooks yet.</p>}
        {hooks.length > 0 && (
          <div className="h-tablewrap">
            <table className="h-tbl">
              <thead>
                <tr>
                  <th scope="col">Address</th>
                  <th scope="col">Sends</th>
                  <th scope="col">State</th>
                  <th scope="col">
                    <span className="sr-only">Remove</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                {hooks.map((h) => {
                  const st = stateOf(h);
                  return (
                    <tr key={h.hook_id}>
                      <td>
                        <span className="mono tt">{h.url}</span>
                        <div className="h-m h-s">
                          {h.prefixes.length ? h.prefixes.join(' ') : 'everything the key can read'}, added <span title={absoluteTime(h.created_at)}>{relativeTime(h.created_at)}</span>
                        </div>
                      </td>
                      <td className="h-s">{h.types.length ? h.types.join(', ') : 'all events'}</td>
                      <td className="h-s">
                        <Status tone={st.tone}>{st.text}</Status>
                        {h.last_error && (
                          <div className="h-m">
                            {h.last_status ? `HTTP ${h.last_status}: ` : ''}
                            {h.last_error}
                          </div>
                        )}
                      </td>
                      <td>
                        {asking === h.hook_id ? (
                          <span className="h-row">
                            <button
                              type="button"
                              className="h-b sm dng"
                              disabled={del.busy}
                              onClick={async () => {
                                const r = await del.run('DELETE', `/webhooks/${encodeURIComponent(h.hook_id)}`);
                                if (r !== null) {
                                  setAsking(null);
                                  list.reload();
                                }
                              }}
                            >
                              Remove
                            </button>
                            <button type="button" className="h-b sm" onClick={() => setAsking(null)}>
                              Keep
                            </button>
                          </span>
                        ) : (
                          <button type="button" className="h-b sm" onClick={() => setAsking(h.hook_id)}>
                            Remove
                          </button>
                        )}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>
      <aside>
        <NewHook onAdded={list.reload} />
      </aside>
    </div>
  );
}

function NewHook({ onAdded }: { onAdded: () => void }) {
  const [url, setUrl] = useState('');
  const [types, setTypes] = useState<string[]>(['changeset.merged']);
  const [prefixes, setPrefixes] = useState('');
  const add = useWrite<WebhookCreated>();
  const [created, setCreated] = useState<WebhookCreated | null>(null);
  const ps = prefixes
    .split(/[\s,]+/)
    .map((p) => p.trim())
    .filter(Boolean);
  const valid = /^https?:\/\/\S+$/i.test(url.trim()) && ps.every((p) => p.startsWith('/'));
  return (
    <section className="h-panel">
      <div className="ph">
        <h2 className="h-h3">Add a webhook</h2>
      </div>
      <form
        className="h-form"
        onSubmit={async (e) => {
          e.preventDefault();
          if (!valid) return;
          const r = await add.run('POST', '/webhooks', { url: url.trim(), types, prefixes: ps });
          onAdded();
          if (r) {
            setUrl('');
            setCreated(r);
          }
        }}
      >
        <label>
          Address
          <input className="mono" value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://ci.example.com/hook" />
        </label>
        <fieldset>
          <legend>Events (none = all)</legend>
          {TYPES.map((t) => (
            <label key={t} className="inline">
              <input type="checkbox" checked={types.includes(t)} onChange={(e) => setTypes((s) => (e.target.checked ? [...s, t] : s.filter((x) => x !== t)))} />{' '}
              <span className="mono">{t}</span>
            </label>
          ))}
        </fieldset>
        <label>
          Folders (optional)
          <input className="mono" value={prefixes} onChange={(e) => setPrefixes(e.target.value)} placeholder="/repo/" />
        </label>
        <Command text={`hum webhook add ${url.trim() || '<url>'}${types.length ? ` --types ${types.join(',')}` : ''}${ps.length ? ` --prefix ${ps.join(',')}` : ''}`} />
        <button type="submit" className="h-b pri" disabled={!valid || add.busy || created !== null}>
          Add webhook
        </button>
        <ErrorBox error={add.error} title="Could not add the webhook">
          {isApiError(add.error) && add.error.code === 'SECRET_NOT_REPLAYABLE' && (
            <p className="h-s">The webhook was added, but its signing secret was lost on the way. Remove it in the list and add it again.</p>
          )}
        </ErrorBox>
        {created && (
          <div className="h-secret" role="status">
            <p>
              <b>Signing secret for {created.webhook.url}.</b> The receiver checks Hum-Signature with it. Copy it now; hum does not show it again.
            </p>
            <div className="h-cmd">
              <code>{created.secret}</code>
              <CopyButton text={created.secret} />
            </div>
            <button type="button" className="h-b sm" onClick={() => setCreated(null)}>
              I have stored it
            </button>
          </div>
        )}
      </form>
    </section>
  );
}
