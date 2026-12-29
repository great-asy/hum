import { useState, type ReactNode } from 'react';
import { Link } from 'react-router';
import { ApiError, isApiError } from '../lib/api';
import { agentLabel, isAgent, stateLabel } from '../lib/format';
import type { DraftState, Provenance } from '../lib/types';
import { principalName, treeHref } from '../lib/version';

/** An error from humd (or the network) with its code, `next` hints and request id. */
export function ErrorBox({ error, title, onRetry, children }: { error: unknown; title?: string; onRetry?: () => void; children?: ReactNode }) {
  if (!error) return null;
  const e: ApiError | null = isApiError(error) ? error : null;
  const message = e ? e.message : error instanceof Error ? error.message : String(error);
  return (
    <div className="alert alert-error" role="alert">
      <div className="alert-head">
        <strong>{title ?? 'Something went wrong'}</strong>
        {e && <code className="code-chip">{e.code}</code>}
        {e && e.status > 0 && <span className="muted small">HTTP {e.status}</span>}
      </div>
      <p className="alert-body">{message}</p>
      {children}
      {e && e.next.length > 0 && (
        <div className="next">
          <span className="muted small">Next</span>
          <ul>
            {e.next.map((n) => (
              <li key={n}>
                <code>{n}</code>
              </li>
            ))}
          </ul>
        </div>
      )}
      <div className="alert-foot">
        {e?.requestId && (
          <span className="muted small mono">
            request_id {e.requestId}
          </span>
        )}
        {onRetry && (
          <button type="button" className="btn btn-small" onClick={onRetry}>
            Try again
          </button>
        )}
      </div>
    </div>
  );
}

export function Loading({ label = 'Loading…' }: { label?: string }) {
  return (
    <div className="loading" role="status" aria-live="polite">
      <span className="spinner" aria-hidden="true" />
      {label}
    </div>
  );
}

export function Empty({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="empty">
      <strong>{title}</strong>
      {children && <div className="muted">{children}</div>}
    </div>
  );
}

const STATE_CLASS: Record<string, string> = {
  open: 'chip-blue',
  in_review: 'chip-purple',
  mergeable: 'chip-green',
  conflicted: 'chip-red',
  merged: 'chip-gray',
  abandoned: 'chip-gray-muted',
  expired: 'chip-gray-muted',
  folded: 'chip-gray',
};

export function StateChip({ state }: { state: DraftState }) {
  return <span className={`chip ${STATE_CLASS[state] ?? 'chip-gray'}`}>{stateLabel(state)}</span>;
}

/** `main@1847`, linking to the tree at that version. */
export function VersionChip({ version, path, dark }: { version: string; path?: string; dark?: boolean }) {
  const cls = `version-chip mono${dark ? ' version-chip-dark' : ''}`;
  if (path) {
    return (
      <Link className={cls} to={treeHref(path, version)}>
        {version}
      </Link>
    );
  }
  return <span className={cls}>{version}</span>;
}

export function AgentBadge({ by }: { by: Provenance | null | undefined }) {
  const label = agentLabel(by);
  if (!label) return null;
  return (
    <span className="agent-badge" title={by?.agent_session ? `session ${by.agent_session}` : undefined}>
      {label}
    </span>
  );
}

export function Avatar({ principal, agent }: { principal: string; agent?: boolean }) {
  const name = principalName(principal);
  const initials = name.slice(0, 2).toUpperCase();
  return (
    <span className={`avatar${agent ? ' avatar-agent' : ''}`} aria-hidden="true">
      {initials}
    </span>
  );
}

/** Copy-to-clipboard for ids and commands. */
export function CopyButton({ text, label = 'Copy' }: { text: string; label?: string }) {
  const [done, setDone] = useState(false);
  return (
    <button
      type="button"
      className="btn btn-ghost btn-small"
      onClick={() => {
        void navigator.clipboard?.writeText(text).then(() => {
          setDone(true);
          setTimeout(() => setDone(false), 1200);
        });
      }}
    >
      {done ? 'Copied' : label}
    </button>
  );
}

export function Card({ title, children, className, actions }: { title?: ReactNode; children: ReactNode; className?: string; actions?: ReactNode }) {
  return (
    <section className={`card${className ? ` ${className}` : ''}`}>
      {(title || actions) && (
        <div className="card-head">
          {title && <h2>{title}</h2>}
          {actions}
        </div>
      )}
      {children}
    </section>
  );
}

/** Two letters for an avatar: `claude-code` -> CC, `alice` -> AL. */
const KNOWN: Record<string, string> = { codex: 'CX', 'claude-code': 'CC', claude: 'CC' };

export function initials(name: string): string {
  const known = KNOWN[name.toLowerCase()];
  if (known) return known;
  const words = name.split(/[^A-Za-z0-9]+/).filter(Boolean);
  if (words.length >= 2) return (words[0]![0]! + words[1]![0]!).toUpperCase();
  return (words[0] ?? name).slice(0, 2).toUpperCase();
}

/** `claude-code` -> `Claude Code`. */
export function runtimeName(s: string): string {
  return s
    .split(/[-_]+/)
    .filter(Boolean)
    .map((w) => w[0]!.toUpperCase() + w.slice(1))
    .join(' ');
}

/** Who wrote something: a blue circle for a person, an orange square for an agent and whom it works for. */
export function Who({ by, principal, suffix }: { by?: Provenance | null; principal?: string; suffix?: ReactNode }) {
  const person = principalName(by?.on_behalf_of || by?.author || principal || '');
  if (by && isAgent(by)) {
    const tool = by.agent_runtime ? runtimeName(by.agent_runtime) : by.agent_model || 'Agent';
    return (
      <span className="h-who" title={by.agent_session ? `session ${by.agent_session}` : undefined}>
        <span className="h-av ag" aria-hidden="true">
          {initials(by.agent_runtime || by.agent_model || 'agent')}
        </span>
        <span>
          {tool} for {person}
          {suffix}
        </span>
      </span>
    );
  }
  return (
    <span className="h-who">
      <span className="h-av" aria-hidden="true">
        {initials(person || '?')}
      </span>
      <span>
        {by?.author_name || person}
        {suffix}
      </span>
    </span>
  );
}

/** A status dot and a word. Only things that need a person get a colour. */
export function Status({ tone, children }: { tone?: 'g' | 'r' | 'p' | 'b' | 'y' | 'o'; children: ReactNode }) {
  return <span className={`h-st${tone ? ` ${tone}` : ''}`}>{children}</span>;
}

/** A command with a copy button; every write in the UI has one. */
export function Command({ text }: { text: string }) {
  return (
    <div className="h-cmd">
      <code>{text}</code>
      <CopyButton text={text} />
    </div>
  );
}

export function Icon({ name }: { name: 'down' | 'search' | 'x' | 'check' | 'dash' }) {
  const d: Record<string, ReactNode> = {
    down: <path d="m4 6 4 4 4-4" />,
    search: (
      <>
        <circle cx="7" cy="7" r="4.5" />
        <path d="M10.5 10.5 14 14" />
      </>
    ),
    x: <path d="m4 4 8 8M12 4l-8 8" />,
    check: <path d="m3 8.5 3.3 3.3L13 4.8" />,
    dash: <path d="M4 8h8" />,
  };
  return (
    <svg className="h-i" viewBox="0 0 16 16" aria-hidden="true">
      {d[name]}
    </svg>
  );
}
