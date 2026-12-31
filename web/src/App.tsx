import type { ReactNode } from 'react';
import { BrowserRouter, Navigate, Route, Routes, useLocation } from 'react-router';
import { Shell } from './components/Shell';
import { Loading } from './components/ui';
import { SessionProvider, useSession } from './lib/session';
import { AdminLayout } from './pages/admin/AdminLayout';
import { AuditPage } from './pages/admin/Audit';
import { KeysPage } from './pages/admin/Keys';
import { ReposPage } from './pages/admin/Repos';
import { WebhooksPage } from './pages/admin/Webhooks';
import { ChangePage } from './pages/Change';
import { ConflictsPage } from './pages/Conflicts';
import { DraftPage } from './pages/Draft';
import { DraftsPage } from './pages/Drafts';
import { HomePage } from './pages/Home';
import { MainPage } from './pages/Main';
import { NotFoundPage } from './pages/NotFound';
import { SessionsPage } from './pages/Sessions';
import { SignInDonePage, SignInPage } from './pages/SignIn';
import { TreePage } from './pages/Tree';

function RequireKey({ children }: { children: ReactNode }) {
  const { me, checking } = useSession();
  const loc = useLocation();
  if (checking) return <Loading label="Checking your key…" />;
  if (!me) return <Navigate to="/signin" replace state={{ from: loc.pathname + loc.search }} />;
  return <>{children}</>;
}

/** /admin opens the first tab this key may use. */
function AdminHome() {
  const { can } = useSession();
  return <Navigate to={can('issue') ? '/admin/keys' : '/admin/repos'} replace />;
}

export function App() {
  return (
    <SessionProvider>
      <BrowserRouter>
        <Routes>
          <Route path="/signin" element={<SignInPage />} />
          <Route path="/signin/done" element={<SignInDonePage />} />
          <Route
            element={
              <RequireKey>
                <Shell />
              </RequireKey>
            }
          >
            <Route index element={<HomePage />} />
            <Route path="main" element={<MainPage />} />
            <Route path="main/:seq" element={<ChangePage />} />
            <Route path="tree" element={<TreePage />} />
            <Route path="tree/:repo/*" element={<TreePage />} />
            <Route path="drafts" element={<DraftsPage />} />
            <Route path="drafts/:id" element={<DraftPage />} />
            <Route path="drafts/:id/conflicts" element={<ConflictsPage />} />
            <Route path="admin" element={<AdminLayout />}>
              <Route index element={<AdminHome />} />
              <Route path="keys" element={<KeysPage />} />
              <Route path="repos" element={<ReposPage />} />
              <Route path="audit" element={<AuditPage />} />
              <Route path="webhooks" element={<WebhooksPage />} />
            </Route>
            <Route path="sessions" element={<SessionsPage />} />
            <Route path="sessions/:id" element={<SessionsPage />} />
            <Route path="*" element={<NotFoundPage />} />
          </Route>
        </Routes>
      </BrowserRouter>
    </SessionProvider>
  );
}
