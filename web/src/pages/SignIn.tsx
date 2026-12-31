import { useEffect, useRef, useState, type FormEvent } from 'react';
import { Link, useLocation, useNavigate } from 'react-router';
import { ErrorBox } from '../components/ui';
import { isApiError, newIdempotencyKey, request } from '../lib/api';
import { extractKey } from '../lib/auth';
import { absoluteTime } from '../lib/format';
import { useSession } from '../lib/session';
import { NEXT_KEY, VERIFIER_KEY, challengeOf, exchangeCode, issuerHost, newVerifier, safeNext, startUrl, type OidcConfig } from '../lib/oidc';
import type { Key, KeyIssued } from '../lib/types';
import { principalName } from '../lib/version';

export function SignInPage() {
  const { me, signIn, signOut, endedBy } = useSession();
  const navigate = useNavigate();
  const loc = useLocation();
  const from = (loc.state as { from?: string } | null)?.from ?? '/';
  const [text, setText] = useState('');
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);

  async function submit(e: FormEvent) {
    e.preventDefault();
    setError(null);
    const key = extractKey(text);
    if (!key) {
      setError(new Error('That does not look like a hum key. Keys start with hum_ followed by 43 characters.'));
      return;
    }
    setBusy(true);
    try {
      const res = await request<Key>('/whoami', { key });
      setText('');
      signIn(key, res.data);
      navigate(from, { replace: true });
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="signin-wrap">
      <div className="signin">
        <div className="brand mono signin-brand">hum</div>
        {me ? (
          <section className="card">
            <h1 className="h1">Signed in</h1>
            <KeySummary k={me} />
            <div className="row gap">
              <Link className="btn btn-primary" to="/">
                Go to activity
              </Link>
              <button type="button" className="btn" onClick={signOut}>
                Sign out
              </button>
            </div>
          </section>
        ) : (
          <>
          <CompanySignIn from={from} />
          <form className="card signin-form" onSubmit={submit}>
            <h1 className="h1">Sign in with a key</h1>
            <p className="muted">
              Paste a person key (<span className="mono">hum_…</span>). It stays in this tab only (session storage) and is sent to this humd as a
              bearer token. Closing the tab or signing out forgets it.
            </p>
            {endedBy && (
              <div className="alert alert-warn" role="status">
                Your previous session ended: <code className="code-chip">{endedBy.code}</code> {endedBy.message}
              </div>
            )}
            <div className="alert alert-warn">
              <strong>Do not paste an admin key in a shared browser.</strong> Anyone at this screen can act with the key until the tab is closed.
              Ask for a person key that covers only the paths you need: <span className="mono">hum key create --kind person</span>.
            </div>
            <label htmlFor="key" className="label">
              Access key
            </label>
            <input
              id="key"
              type="password"
              className="input mono"
              autoComplete="off"
              autoCapitalize="off"
              spellCheck={false}
              placeholder="hum_…"
              value={text}
              onChange={(e) => setText(e.target.value)}
              required
            />
            <ErrorBox error={error} title="Could not sign in" />
            <div className="row gap">
              <button type="submit" className="btn btn-primary" disabled={busy || !text.trim()}>
                {busy ? 'Checking…' : 'Sign in'}
              </button>
              <span className="muted small">
                Checked with <span className="mono">GET /api/v1/whoami</span>.
              </span>
            </div>
          </form>
          </>
        )}
      </div>
    </div>
  );
}

export function KeySummary({ k }: { k: Key }) {
  return (
    <dl className="kv">
      <dt>Principal</dt>
      <dd>
        <strong>{principalName(k.principal)}</strong> <span className="mono muted">{k.principal}</span>
      </dd>
      <dt>Key</dt>
      <dd>
        {k.name ? <strong>{k.name}</strong> : null} <span className="mono muted">{k.key_id}</span> <span className="chip chip-gray">{k.kind}</span>
      </dd>
      <dt>Paths</dt>
      <dd className="mono">{k.paths.join(', ')}</dd>
      <dt>Operations</dt>
      <dd className="row gap-s wrap">
        {k.ops.map((op) => (
          <span key={op} className={`chip ${op === 'admin' ? 'chip-red' : 'chip-gray'}`}>
            {op}
          </span>
        ))}
      </dd>
      {k.agent_session && (
        <>
          <dt>Agent</dt>
          <dd className="mono">
            {k.agent_session}
            {k.agent_model ? ` · ${k.agent_model}` : ''}
          </dd>
        </>
      )}
      <dt>Expires</dt>
      <dd>{k.expires_at ? absoluteTime(k.expires_at) : 'never'}</dd>
    </dl>
  );
}

/** "Continue with your company account": shown only when humd says OIDC is on. */
function CompanySignIn({ from }: { from: string }) {
  const [cfg, setCfg] = useState<OidcConfig | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  useEffect(() => {
    const ctl = new AbortController();
    request<OidcConfig>('/auth/oidc/config', { anonymous: true, signal: ctl.signal })
      .then((r) => setCfg(r.data))
      .catch(() => setCfg(null)); // older humd (404) or unreachable: no button
    return () => ctl.abort();
  }, []);
  if (!cfg?.enabled) return null;

  async function start() {
    setBusy(true);
    setError(null);
    try {
      const verifier = newVerifier();
      sessionStorage.setItem(VERIFIER_KEY, verifier);
      sessionStorage.setItem(NEXT_KEY, safeNext(from));
      window.location.assign(startUrl(await challengeOf(verifier)));
    } catch (e) {
      setBusy(false);
      setError(e);
    }
  }

  const host = issuerHost(cfg.issuer);
  return (
    <section className="card signin-form">
      <h1 className="h1">Sign in</h1>
      <button type="button" className="btn btn-primary" disabled={busy} onClick={() => void start()}>
        {busy ? 'Opening…' : 'Continue with your company account'}
      </button>
      <p className="muted small">
        {host ? (
          <>
            Signs in at <span className="mono">{host}</span> and
          </>
        ) : (
          'Signs in at your company and'
        )}{' '}
        gives this tab a person key for about 12 hours. The key stays in this tab only.
      </p>
      <ErrorBox error={error} title="Could not start company sign-in" />
    </section>
  );
}

/** Where humd's callback lands: /signin/done#hum_exchange=<code>. */
export function SignInDonePage() {
  const { signIn } = useSession();
  const navigate = useNavigate();
  const [error, setError] = useState<unknown>(null);
  const ran = useRef(false);

  useEffect(() => {
    if (ran.current) return;
    ran.current = true;
    const code = exchangeCode(window.location.hash);
    // The code must not stay in the address bar or the history.
    window.history.replaceState(null, '', window.location.pathname);
    const verifier = sessionStorage.getItem(VERIFIER_KEY);
    const next = safeNext(sessionStorage.getItem(NEXT_KEY));
    sessionStorage.removeItem(VERIFIER_KEY);
    sessionStorage.removeItem(NEXT_KEY);
    if (!code || !verifier) {
      setError(new Error('This sign-in link is incomplete or was opened in another tab. Start again from the sign-in page.'));
      return;
    }
    void (async () => {
      try {
        const res = await request<KeyIssued>('/auth/oidc/exchange', {
          method: 'POST',
          anonymous: true,
          json: { code, verifier },
          idempotencyKey: newIdempotencyKey(),
        });
        const me = await request<Key>('/whoami', { key: res.data.secret });
        signIn(res.data.secret, me.data);
        navigate(next, { replace: true });
      } catch (e) {
        setError(e);
      }
    })();
  }, [signIn, navigate]);

  const why =
    isApiError(error) && error.code === 'OIDC_SUBJECT_UNMAPPED'
      ? 'Your company account is not set up for hum yet. Ask an admin to give your name access.'
      : isApiError(error) && error.code === 'OIDC_EXCHANGE_EXPIRED'
        ? 'The sign-in took too long or was already used. Start again.'
        : null;
  return (
    <div className="signin-wrap">
      <div className="signin">
        <div className="brand mono signin-brand">hum</div>
        <section className="card">
          {error ? (
            <>
              <h1 className="h1">Could not sign in</h1>
              {why && <p>{why}</p>}
              <ErrorBox error={error} title="Company sign-in failed" />
              <Link className="btn" to="/signin" replace>
                Back to sign-in
              </Link>
            </>
          ) : (
            <p className="muted">Signing in…</p>
          )}
        </section>
      </div>
    </div>
  );
}
