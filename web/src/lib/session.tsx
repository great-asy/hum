import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from 'react';
import { configureApi, get, type ApiError } from './api';
import { clearKey, loadKey, saveKey } from './auth';
import type { Key, Repo, RepoList } from './types';

interface Session {
  /** The signed-in key's metadata (GET /whoami), never its secret. */
  me: Key | null;
  /** True while the stored key is being checked on first load. */
  checking: boolean;
  /** Why the last session ended (expired/revoked key), shown on sign-in. */
  endedBy: ApiError | null;
  signIn: (key: string, me: Key) => void;
  signOut: () => void;
  can: (op: string) => boolean;
  repos: Repo[];
  reposError: unknown;
  /** True once GET /repos answered (or failed). */
  reposLoaded: boolean;
  /** The repo the pages are scoped to; null means all repos the key can read. */
  repo: Repo | null;
  /** A repo name, or ALL_REPOS. Changing it keeps the current page. */
  setRepo: (name: string) => void;
}

/** The scope value for "All repos". */
export const ALL_REPOS = '*';

const SessionContext = createContext<Session | null>(null);
const REPO_KEY = 'hum.repo';

export function SessionProvider({ children }: { children: ReactNode }) {
  // The key itself is kept only in sessionStorage and read per request.
  const [me, setMe] = useState<Key | null>(null);
  const [checking, setChecking] = useState<boolean>(() => loadKey() !== null);
  const [endedBy, setEndedBy] = useState<ApiError | null>(null);
  const [repos, setRepos] = useState<Repo[]>([]);
  const [reposError, setReposError] = useState<unknown>(undefined);
  const [reposLoaded, setReposLoaded] = useState(false);
  const [repoName, setRepoName] = useState<string | null>(() => {
    try {
      return localStorage.getItem(REPO_KEY);
    } catch {
      return null;
    }
  });

  const signOut = useCallback(() => {
    clearKey();
    setMe(null);
    setRepos([]);
  }, []);

  useEffect(() => {
    configureApi({
      key: loadKey,
      unauthorized: (err) => {
        clearKey();
        setMe(null);
        setEndedBy(err);
      },
    });
  }, []);

  // A key stored earlier in this tab: check it is still good.
  useEffect(() => {
    if (!loadKey()) return;
    let live = true;
    get<Key>('/whoami')
      .then((k) => live && setMe(k))
      .catch(() => live && signOut())
      .finally(() => live && setChecking(false));
    return () => {
      live = false;
    };
  }, [signOut]);

  useEffect(() => {
    if (!me) return;
    let live = true;
    setReposError(undefined);
    setReposLoaded(false);
    get<RepoList>('/repos')
      .then((r) => live && setRepos(r.repos))
      .catch((e: unknown) => live && setReposError(e))
      .finally(() => live && setReposLoaded(true));
    return () => {
      live = false;
    };
  }, [me]);

  const signIn = useCallback((key: string, k: Key) => {
    saveKey(key);
    setEndedBy(null);
    setMe(k);
  }, []);

  const setRepo = useCallback((name: string) => {
    setRepoName(name);
    try {
      localStorage.setItem(REPO_KEY, name); // a repo name, not a secret
    } catch {
      // per-tab only
    }
  }, []);

  const value = useMemo<Session>(() => {
    // Nothing chosen yet: the only repo, or all of them.
    const repo = repoName === ALL_REPOS ? null : (repos.find((r) => r.name === repoName) ?? (repos.length === 1 ? repos[0]! : null));
    return {
      me,
      checking,
      endedBy,
      signIn,
      signOut,
      can: (op: string) => !!me?.ops.includes(op),
      repos,
      reposError,
      reposLoaded,
      repo,
      setRepo,
    };
  }, [me, checking, endedBy, signIn, signOut, repos, reposError, reposLoaded, repoName, setRepo]);

  return <SessionContext.Provider value={value}>{children}</SessionContext.Provider>;
}

export function useSession(): Session {
  const s = useContext(SessionContext);
  if (!s) throw new Error('useSession outside SessionProvider');
  return s;
}
