# hum web UI

The browser UI for humd. It is a single-page app (Vite, React 18, TypeScript)
that talks only to humd's public `/api/v1`, the same API the CLI uses. The
build is embedded into humd by `internal/webui` and served from `/`.

## Pages

- **Sign in** (`/signin`): paste a person key. It is checked with
  `GET /api/v1/whoami` and kept only in `sessionStorage` for this tab.
- **Home** (`/`): what needs you now (your conflicted drafts, failing checks
  on your drafts and on main), your drafts that wait on others, and how
  verified main is in each repo.
- **Main** (`/main`): the main line in the chosen repo, newest first, one
  directory-history request per page; versions at or below the repo's green
  pointer are drawn green and your open drafts hang off the version they
  start from.
- **One change** (`/main/<seq>`): where a version came from (person, key,
  agent session, draft, merge, checks), its diff and its checks.
- **Repo scope**: the picker at the top left scopes every page to one repo
  or all of them and keeps you on the page you are on.
- **Jump** (⌘K or Ctrl+K): a version number, `main@N`, a draft id, a path or
  an old git commit id (through `GET /resolve`).
- **Code** (`/tree/<repo>/<path>?v=main@123`): a directory lists the last
  change of each file (`GET /tree?last_change=true`) and which files open
  drafts change; a file shows a strip of its versions above the content.
- **Drafts** (`/drafts`): your drafts (or another owner's) grouped by who
  moves next, with how far main moved on in the draft's repo since its base.
- **Draft** (`/drafts/<id>`): the diff, the conflicts (the same resolver as below),
  merge, abandon and restore.
- **Conflicts** (`/drafts/<id>/conflicts`): one place at a time, main and the
  draft side by side, and an editable result. The browser rebuilds each text
  file from base, main and draft (`src/lib/merge3.ts`) and saves it as
  content (`take: content`).
- **Admin** (`/admin/*`, for keys with `issue` or `admin`): **Keys** draws
  the key tree, revokes a key (and says which keys under it go too) and
  issues a session key for an agent, showing its secret once; **Repos**
  lists repos with their source of truth, last change, verified main and
  last export, and starts an import or an export (there is no endpoint that
  lists jobs, so the tab follows the ones it started); **Audit** verifies
  the hash chains and lists the newest entries; **Webhooks** lists, adds and
  removes webhooks and shows the ones that are not receiving.

## Develop

You need Node 20 or newer and a running humd (see `docs/selfhost.md`).

```sh
npm --prefix web ci
npm --prefix web run dev       # http://localhost:5173
```

The dev server proxies `/api`, `/healthz` and `/readyz` to
`http://127.0.0.1:8080`. Point it at another humd with
`HUM_DEV_SERVER=http://host:port npm --prefix web run dev`.

Sign in with a person key, for example one made with
`hum key create --kind person --paths /demo/ --out me.key`. Do not use an
admin key in a shared browser.

Use only synthetic data on public demo servers (see the
[deployment guide](../deploy/README.md#对外开放的演示机)).

## Build

```sh
npm --prefix web ci
npm --prefix web run build     # writes internal/webui/dist
go build ./cmd/humd            # embeds it
```

`build` deletes the previous `index.html` and `assets/` from
`internal/webui/dist` (keeping the tracked `.keep`), type-checks and runs
`vite build`. The output is not committed. A humd built without it serves a
short page that says how to build the UI.

## Check

```sh
npm --prefix web run typecheck
npm --prefix web run lint
npm --prefix web test          # vitest: version names, diff parsing, sha256, checks, merge3
```

## Rules the code keeps

- humd serves the UI with a strict Content-Security-Policy: no inline
  scripts, no `eval`, no third-party scripts, fonts or styles. Everything is
  bundled; fonts come from the system.
- The key is sent only as `Authorization: Bearer …`. It is never logged,
  never put in a URL and never stored outside `sessionStorage`. A 401
  clears it and returns to sign-in.
- Every write sends an `Idempotency-Key`. One user action keeps the same key
  across retries of the same request, so a retry replays instead of applying
  twice.
- Field names follow `api/openapi.yaml`; unknown fields and enum values are
  tolerated.
- Buttons for operations the key does not hold (from `whoami.ops`) are
  disabled; humd still makes the final decision.
