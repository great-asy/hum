import { NavLink, Outlet, useLocation, useNavigate } from 'react-router';
import { ALL_REPOS, useSession } from '../lib/session';
import { TodoProvider, useTodo } from '../lib/todo';
import { principalName } from '../lib/version';
import { canSeeAdmin } from '../pages/admin/AdminLayout';
import { Jump } from './Jump';
import { ErrorBox, Icon, initials } from './ui';

const link = ({ isActive }: { isActive: boolean }) => `h-l${isActive ? ' on' : ''}`;

export function Shell() {
  return (
    <TodoProvider>
      <ShellInner />
    </TodoProvider>
  );
}

function ShellInner() {
  const { me, signOut, repos, repo, setRepo, reposError, can } = useSession();
  const todo = useTodo();
  const navigate = useNavigate();
  const loc = useLocation();
  const isAdmin = !!me?.ops.includes('admin');
  const codeHref = repo ? `/tree/${encodeURIComponent(repo.name)}/` : '/tree';

  return (
    <div className="app">
      <a className="skip-link" href="#main">
        Skip to content
      </a>
      <header>
        <nav aria-label="Main" className="h-nav">
          <NavLink to="/" className="h-brand" end>
            hum
          </NavLink>
          {repos.length > 0 && (
            <label className="h-scope" title="Pages show this repo. Changing it keeps you on this page.">
              <span className="sr-only">Repo</span>
              <select
                value={repo?.name ?? ALL_REPOS}
                onChange={(e) => {
                  const v = e.target.value;
                  setRepo(v);
                  // The tree is addressed by repo: follow it there. Other pages stay put.
                  if (loc.pathname.startsWith('/tree') && v !== ALL_REPOS) navigate(`/tree/${encodeURIComponent(v)}/`);
                }}
              >
                <option value={ALL_REPOS}>All repos</option>
                {repos.map((r) => (
                  <option key={r.name} value={r.name}>
                    {r.prefix}
                  </option>
                ))}
              </select>
              <Icon name="down" />
            </label>
          )}
          <div className="h-links">
            <NavLink to="/" end className={link}>
              Home
              {todo.todos.length > 0 && (
                <span className="h-n" aria-label={`${todo.todos.length} things need you`}>
                  {todo.todos.length}
                </span>
              )}
            </NavLink>
            <NavLink to="/main" className={link}>
              Main
            </NavLink>
            <NavLink to={codeHref} className={({ isActive }) => link({ isActive: isActive || loc.pathname.startsWith('/tree') })}>
              Code
            </NavLink>
            <NavLink to="/drafts" className={link}>
              Drafts
            </NavLink>
            <NavLink to="/sessions" className={link}>
              Sessions
            </NavLink>
            {canSeeAdmin(can) && (
              <NavLink to="/admin" className={link}>
                Admin
              </NavLink>
            )}
          </div>
          <Jump />
          {me && (
            <div className="h-me">
              <span className="h-av lg" title={`${me.principal}, key ${me.name || me.key_id}`} aria-hidden="true">
                {initials(principalName(me.principal))}
              </span>
              <span className="sr-only">Signed in as {me.principal}</span>
              <button
                type="button"
                className="h-b sm"
                onClick={() => {
                  signOut();
                  navigate('/signin');
                }}
              >
                Sign out
              </button>
            </div>
          )}
        </nav>
      </header>
      {isAdmin && (
        <div className="banner banner-warn" role="note">
          You are signed in with an admin key. Use a person key for everyday reading and reviewing, and never leave an admin key in a shared browser.
        </div>
      )}
      <main id="main" className="page">
        {reposError ? <ErrorBox error={reposError} title="Could not list repos" /> : null}
        <Outlet />
      </main>
    </div>
  );
}
