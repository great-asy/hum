import { useEffect, useRef, useState } from 'react';
import { Link, useNavigate } from 'react-router';
import { get, isApiError } from '../lib/api';
import { useSession } from '../lib/session';
import type { Changeset, Draft, GitResolution, HiddenChangeset, Repo } from '../lib/types';
import { principalName, treeHref } from '../lib/version';
import { Icon } from './ui';

interface Option {
  href: string;
  label: string;
  meta?: string;
  kind: 'change' | 'code' | 'draft' | 'path';
}

const SEQ = /^(?:main@)?([1-9][0-9]{0,17})$/;
const DRAFT = /^(?:draft\/)?(d_[0-9A-HJKMNP-TV-Z]{26})(?:@r[0-9]+)?$/i;
const GIT = /^(?:git:)?([0-9a-f]{7,40})$/i;

function firstLine(s: string): string {
  return s.split('\n')[0] || '(no message)';
}

/**
 * Where Enter goes before any lookup: a version number or main@N, a draft
 * id, or a path. A git commit id needs GET /resolve, so it has none.
 */
export function directHref(raw: string): string | null {
  const q = raw.trim();
  if (!q) return null;
  if (q.startsWith('/')) return treeHref(q.indexOf('/', 1) < 0 ? `${q}/` : q);
  const seq = SEQ.exec(q);
  if (seq) return `/main/${seq[1]}`;
  const draft = DRAFT.exec(q);
  if (draft) return `/drafts/d_${draft[1]!.slice(2).toUpperCase()}`;
  return null;
}

/** Works out where a pasted version, draft id, path or git commit id leads. */
export async function jumpOptions(raw: string, scope: Repo | null, repos: Repo[], signal: AbortSignal): Promise<Option[]> {
  const q = raw.trim();
  if (!q) return [];
  const out: Option[] = [];
  const ignore = (e: unknown) => {
    if (isApiError(e) && [400, 403, 404].includes(e.status)) return null;
    throw e;
  };

  if (q.startsWith('/')) {
    // A bare repo name (`/demo`) is a folder.
    const p = q.indexOf('/', 1) < 0 ? `${q}/` : q;
    out.push({ href: treeHref(p), label: p, meta: p.endsWith('/') ? 'Open this folder at main' : 'Open this file at main', kind: 'path' });
  }

  const seq = SEQ.exec(q);
  if (seq) {
    const n = Number(seq[1]);
    const cs = await get<Changeset | HiddenChangeset>(`/changesets/${n}`, undefined, signal).catch(ignore);
    if (cs && 'hidden' in cs && cs.hidden) {
      out.push({ href: `/main/${n}`, label: `main@${n}`, meta: 'A change you cannot see', kind: 'change' });
    } else if (cs) {
      const c = cs as Changeset;
      out.push({ href: `/main/${n}`, label: `main@${n}`, meta: `${firstLine(c.message)}, by ${principalName(c.by.on_behalf_of || c.by.author)}`, kind: 'change' });
      const root = scope?.prefix ?? repos.find((r) => c.files.some((f) => f.path.startsWith(r.prefix)))?.prefix;
      if (root) out.push({ href: treeHref(root, `main@${n}`), label: `Tree at main@${n}`, meta: `Browse ${root} as it was then`, kind: 'code' });
    }
  }

  const draft = DRAFT.exec(q);
  if (draft) {
    const id = 'd_' + draft[1]!.slice(2).toUpperCase();
    const d = await get<Draft>(`/drafts/${id}`, undefined, signal).catch(ignore);
    if (d) out.push({ href: `/drafts/${d.draft_id}`, label: d.title || d.draft_id, meta: `${d.draft_id} r${d.rev}, ${d.state.replace(/_/g, ' ')}`, kind: 'draft' });
  }

  const git = GIT.exec(q);
  if (git) {
    const sha = git[1]!.toLowerCase();
    const where = scope ? [scope] : repos;
    const found = await Promise.all(where.map((r) => get<GitResolution>('/resolve', { repo: r.name, git: sha }, signal).catch(ignore)));
    for (const g of found) {
      if (!g) continue;
      const v = `${g.ref}@${g.seq}`;
      out.push({
        href: g.ref === 'main' ? `/main/${g.seq}` : treeHref(`/${g.repo}/`, v),
        label: v,
        meta: `git ${g.git.slice(0, 12)} in /${g.repo}/`,
        kind: g.ref === 'main' ? 'change' : 'code',
      });
    }
  }
  return out;
}

/** The jump box: ⌘K or Ctrl+K anywhere opens it. */
export function Jump() {
  const { repo, repos } = useSession();
  const navigate = useNavigate();
  const dialog = useRef<HTMLDialogElement>(null);
  const [q, setQ] = useState('');
  const [opts, setOpts] = useState<Option[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [sel, setSel] = useState(0);
  // Enter pressed before the options arrived (a git commit id): take the first one when they do.
  const [pending, setPending] = useState(false);
  const pendingRef = useRef(false);

  useEffect(() => {
    function onKey(e: KeyboardEvent) {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault();
        setQ('');
        setOpts([]);
        if (dialog.current && !dialog.current.open) dialog.current.showModal();
      }
    }
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, []);

  useEffect(() => {
    const ctl = new AbortController();
    setError(null);
    // Old results must not answer Enter for new text.
    setOpts([]);
    if (!q.trim()) {
      setOpts([]);
      setBusy(false);
      return;
    }
    setBusy(true);
    const t = setTimeout(() => {
      jumpOptions(q, repo, repos, ctl.signal)
        .then((o) => {
          if (ctl.signal.aborted) return;
          setOpts(o);
          setSel(0);
          setBusy(false);
          if (pendingRef.current && o[0]) {
            pendingRef.current = false;
            setPending(false);
            dialog.current?.close();
            navigate(o[0].href);
          }
        })
        .catch((e: unknown) => {
          if (ctl.signal.aborted) return;
          setOpts([]);
          setBusy(false);
          pendingRef.current = false;
          setPending(false);
          setError(isApiError(e) ? `${e.code}: ${e.message}` : 'Could not look that up.');
        });
    }, 200);
    return () => {
      clearTimeout(t);
      ctl.abort();
    };
  }, [q, repo, repos, navigate]);

  function open() {
    setQ('');
    setOpts([]);
    pendingRef.current = false;
    setPending(false);
    if (dialog.current && !dialog.current.open) dialog.current.showModal();
  }
  function go(o: Option | undefined) {
    if (!o) return;
    dialog.current?.close();
    navigate(o.href);
  }

  return (
    <>
      <button type="button" className="h-jump" onClick={open} aria-label="Jump to a path, version or draft">
        <Icon name="search" />
        <span className="jt">Jump to a path, version or draft</span>
        <kbd className="h-kbd">⌘K</kbd>
      </button>
      <dialog ref={dialog} className="h-dialog" aria-label="Jump">
        <input
          autoFocus
          value={q}
          placeholder="1235, main@1235, d_…, /repo/path or a git commit id"
          aria-label="Version, draft, path or git commit id"
          role="combobox"
          aria-expanded={opts.length > 0}
          aria-controls="jump-list"
          aria-autocomplete="list"
          aria-activedescendant={opts.length > 0 ? `jump-opt-${sel}` : undefined}
          onChange={(e) => {
            setQ(e.target.value);
            pendingRef.current = false;
            setPending(false);
          }}
          onKeyDown={(e) => {
            if (e.key === 'ArrowDown') {
              e.preventDefault();
              setSel((s) => Math.min(s + 1, Math.max(opts.length - 1, 0)));
            } else if (e.key === 'ArrowUp') {
              e.preventDefault();
              setSel((s) => Math.max(s - 1, 0));
            } else if (e.key === 'Enter') {
              e.preventDefault();
              // Options for this text are on screen: take the selected one.
              if (!busy && opts.length > 0) return go(opts[sel]);
              // Otherwise go by what was typed, without waiting for the lookup.
              const href = directHref(q);
              if (href) {
                dialog.current?.close();
                navigate(href);
              } else if (q.trim()) {
                pendingRef.current = true;
                setPending(true);
              }
            }
          }}
        />
        {opts.length > 0 && (
          <ul className="h-jl" role="listbox" aria-label="Places" id="jump-list">
            {opts.map((o, i) => (
              <li key={o.href + o.label}>
                <Link to={o.href} role="option" id={`jump-opt-${i}`} aria-selected={i === sel} onClick={() => dialog.current?.close()} onMouseEnter={() => setSel(i)}>
                  <span className="mono">{o.label}</span>
                  <span className="k">{o.kind}</span>
                  {o.meta && <span className="m">{o.meta}</span>}
                </Link>
              </li>
            ))}
          </ul>
        )}
        {pending && busy && <p className="h-jhelp">Looking it up; it opens when found.</p>}
        {q.trim() && !busy && opts.length === 0 && !error && <p className="h-jhelp">Nothing you can see matches that.</p>}
        {error && <p className="h-jhelp h-red">{error}</p>}
        <p className="h-jhelp">Takes a version number, main@N, a draft id, a path such as /repo/docs/ or an old git commit id. There is no full-text code search.</p>
      </dialog>
    </>
  );
}
