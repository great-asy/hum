import type { ReactNode } from 'react';
import { BrowserRouter, Navigate, Route, Routes, useLocation } from 'react-router';
import { Shell } from './components/Shell';
import { Loading } from './components/ui';
import { SessionProvider, useSession } from './lib/session';
import { ChangePage } from './pages/Change';
import { ConflictsPage } from './pages/Conflicts';
import { DraftPage } from './pages/Draft';
import { DraftsPage } from './pages/Drafts';
import { HomePage } from './pages/Home';
import { MainPage } from './pages/Main';
import { NotFoundPage } from './pages/NotFound';
import { SignInPage } from './pages/SignIn';
import { TreePage } from './pages/Tree';

function RequireKey({ children }: { children: ReactNode }) {
  const { me, checking } = useSession();
  const loc = useLocation();
  if (checking) return <Loading label="Checking your key…" />;
  if (!me) return <Navigate to="/signin" replace state={{ from: loc.pathname + loc.search }} />;
  return <>{children}</>;
}

export function App() {
  return (
    <SessionProvider>
      <BrowserRouter>
        <Routes>
          <Route path="/signin" element={<SignInPage />} />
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
            <Route path="*" element={<NotFoundPage />} />
          </Route>
        </Routes>
      </BrowserRouter>
    </SessionProvider>
  );
}
