import { useCallback, useState } from 'react';
import { NavLink, Outlet } from 'react-router';
import { isApiError, request } from '../../lib/api';
import { useIdempotencyKey } from '../../lib/hooks';
import { useSession } from '../../lib/session';

// Admin: keys, repos and imports, audit, webhooks. Each tab shows for the
// keys that hold its op; humd still decides every request.

export function AdminLayout() {
  const { can } = useSession();
  const tab = ({ isActive }: { isActive: boolean }) => `h-tab${isActive ? ' on' : ''}`;
  return (
    <div>
      <nav className="h-tabs" aria-label="Admin">
        {can('issue') && (
          <NavLink to="/admin/keys" className={tab}>
            Keys
          </NavLink>
        )}
        <NavLink to="/admin/repos" className={tab}>
          Repos
        </NavLink>
        {can('admin') && (
          <NavLink to="/admin/audit" className={tab}>
            Audit
          </NavLink>
        )}
        {can('admin') && (
          <NavLink to="/admin/webhooks" className={tab}>
            Webhooks
          </NavLink>
        )}
      </nav>
      <Outlet />
    </div>
  );
}

/** Whether the signed-in key sees the Admin link at all. */
export function canSeeAdmin(can: (op: string) => boolean): boolean {
  return can('admin') || can('issue');
}

/**
 * One write from a button: sends it with an Idempotency-Key that stays the
 * same while the body does, so pressing again after a network error
 * replays instead of applying twice.
 */
export function useWrite<T>() {
  const idem = useIdempotencyKey();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const run = useCallback(
    async (method: 'POST' | 'DELETE', path: string, body?: unknown, query?: Record<string, string>, accept: string[] = []): Promise<T | null> => {
      setBusy(true);
      setError(null);
      try {
        const key = idem.keyFor({ method, path, body, query });
        const res = await request<T>(path, { method, json: body, query, idempotencyKey: key });
        idem.done();
        return res.data;
      } catch (e) {
        // A 4xx that will not change on retry ends this action; a 5xx or a
        // network error keeps the key, so pressing again replays.
        if (isApiError(e) && e.status >= 400 && e.status < 500 && !e.retryable) idem.done();
        if (isApiError(e) && accept.includes(e.code)) return {} as T;
        setError(e);
        return null;
      } finally {
        setBusy(false);
      }
    },
    [idem],
  );
  return { run, busy, error, clear: () => setError(null) };
}
