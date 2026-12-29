import { useEffect, useMemo, useState, type ReactNode } from 'react';
import { Link, useParams } from 'react-router';
import { Command, Empty, ErrorBox, Loading, Who } from '../components/ui';
import { get, isApiError, request } from '../lib/api';
import { plural } from '../lib/format';
import { useIdempotencyKey, useLoad } from '../lib/hooks';
import { assemble, both, eolOf, merge3, withEol, type Piece } from '../lib/merge3';
import { useSession } from '../lib/session';
import { useTodo } from '../lib/todo';
import { contentId, shortHash } from '../lib/sha256';
import type { Conflict, ConflictDetails, Draft, FileResponse, HistoryResponse, Resolution, RevisionResult, UploadCheckResponse, UploadProbe } from '../lib/types';
import { treeHref } from '../lib/version';

// The conflict resolver: one place at a time, the two sides next to each
// other, and the result below, which can be typed into. For text files the
// browser rebuilds the whole file from base, main and draft (lib/merge3)
// and saves it with take=content; other files are kept whole from one side.

const KIND_TEXT: Record<string, string> = {
  both_modified: 'both sides changed the same lines',
  modify_delete: 'one side changed the file, the other deleted it',
  add_add: 'both sides added the file with different content',
  binary: 'a binary file changed on both sides',
  mode: 'both sides changed the file mode',
  case_collision: 'paths differ only by letter case',
  file_dir: 'a file and a directory share the path',
  stack_parent_gone: 'the parent draft of this stack is gone',
};

/** One file: either places to decide in text, or a whole-file pick. */
interface FilePlan {
  c: Conflict;
  /** Text files that merged here: pieces with the conflicts in order. */
  pieces?: Piece[];
  /** The file's line ending. */
  eol?: string;
  /** Why the file is decided whole, when it is. */
  whole?: string;
}

interface Place {
  file: number;
  /** Index among that file's conflict pieces. */
  k: number;
  piece: Extract<Piece, { kind: 'conflict' }>;
  /** 1-based line in the result where this place starts, for orientation. */
  line: number;
}

async function readText(path: string, ref: string, signal: AbortSignal): Promise<string | null> {
  try {
    const f = await get<FileResponse>('/files', { path, ref, hints: false }, signal);
    if (!f.exists) return null;
    return typeof f.content === 'string' ? f.content : null;
  } catch (e) {
    // Missing, reclaimed by retention, purged or not text: decide the file whole.
    if (isApiError(e) && [404, 410, 422].includes(e.status)) return null;
    throw e;
  }
}

/**
 * The common ancestor's text. After a sync the draft's base is already the
 * new main, so the ancestor is found by its content hash in the file's
 * history and read at that version.
 */
async function readBlob(path: string, blob: string, signal: AbortSignal): Promise<string | null> {
  let cursor: string | null = null;
  for (let page = 0; page < 5; page++) {
    let h: HistoryResponse;
    try {
      h = await get<HistoryResponse>('/history', { path, limit: 100, cursor }, signal);
    } catch (e) {
      if (isApiError(e) && e.status >= 400 && e.status < 500) return null;
      throw e;
    }
    const hit = h.entries.find((e) => e.kind === 'change' && e.new_blob === blob && e.seq !== undefined);
    if (hit) return readText(path, `${hit.ref}@${hit.seq}`, signal);
    if (!h.next_cursor) break;
    cursor = h.next_cursor;
  }
  return null;
}

async function plan(draft: Draft, cd: ConflictDetails, signal: AbortSignal): Promise<FilePlan[]> {
  return Promise.all(
    cd.conflicts.map(async (c): Promise<FilePlan> => {
      if (!['both_modified', 'add_add'].includes(c.kind) || !c.resolve.includes('content')) {
        return { c, whole: KIND_TEXT[c.kind] ?? c.kind.replace(/_/g, ' ') };
      }
      // Only line merges are rebuilt here; other strategies (json, none, …) have rules the browser does not know.
      if (c.strategy && !['text', 'append'].includes(c.strategy)) return { c, whole: `merged by the ${c.strategy} rule` };
      const [base, target, mine] = await Promise.all([
        c.base ? readBlob(c.path, c.base, signal) : Promise.resolve(''),
        readText(c.path, cd.against, signal),
        readText(c.path, `draft/${draft.draft_id}@r${cd.rev}`, signal),
      ]);
      if (base === null) return { c, whole: 'the version both sides started from is not readable here' };
      if (target === null || mine === null) return { c, whole: 'not a text file under 1 MB' };
      const pieces = merge3(base, target, mine);
      if (!pieces) return { c, whole: 'too large to compare line by line here' };
      // humd saw a conflict the line merge here does not: do not save a guess.
      if (!pieces.some((p) => p.kind === 'conflict')) return { c, whole: 'humd and this page merge it differently' };
      return { c, pieces, eol: eolOf(target, mine) };
    }),
  );
}

export function ConflictsPage() {
  const { id = '' } = useParams();
  const draft = useLoad((signal) => get<Draft>(`/drafts/${encodeURIComponent(id)}`, undefined, signal), [id]);
  const [done, setDone] = useState<RevisionResult | null>(null);
  // The nav badge counts conflicts too: read it again after a save.
  const todo = useTodo();
  const d = draft.data;
  if (draft.error && !d) return <ErrorBox error={draft.error} title="Could not read the draft" onRetry={draft.reload} />;
  if (!d) return <Loading />;
  return (
    <div>
      <div className="h-hd">
        <h1>{d.title || d.draft_id}</h1>
        <Link className="h-v" to={`/drafts/${d.draft_id}`}>
          {d.draft_id} r{d.rev}
        </Link>
      </div>
      {done && (
        <div className="alert alert-ok" role="status">
          Saved as r{done.rev}. The draft is now {done.state.replace(/_/g, ' ')}. <Link to={`/drafts/${d.draft_id}`}>Open the draft</Link>
        </div>
      )}
      <ConflictsTab
        key={`${d.draft_id}@${d.rev}`}
        draft={d}
        onResolved={(r) => {
          setDone(r);
          draft.reload();
          todo.reload();
        }}
        onStale={draft.reload}
      />
    </div>
  );
}

export function ConflictsTab({ draft, onResolved, onStale }: { draft: Draft; onResolved: (r: RevisionResult) => void; onStale: () => void }) {
  const { can } = useSession();
  const details = useLoad((signal) => get<ConflictDetails>(`/drafts/${draft.draft_id}/conflicts`, undefined, signal), [draft.draft_id, draft.rev]);
  const cd = details.data;
  const files = useLoad((signal) => (cd ? plan(draft, cd, signal) : undefined), [cd]);
  // Chosen text per place, by `${file}:${k}`; whole-file picks by file index.
  const [chosen, setChosen] = useState<Record<string, string>>({});
  const [whole, setWhole] = useState<Record<number, 'draft' | 'target'>>({});
  const [at, setAt] = useState(0);
  const [showBase, setShowBase] = useState(false);
  const [progress, setProgress] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const idem = useIdempotencyKey();

  const places = useMemo<Place[]>(() => {
    const out: Place[] = [];
    (files.data ?? []).forEach((f, file) => {
      if (!f.pieces) return;
      let line = 1;
      let k = 0;
      for (const p of f.pieces) {
        if (p.kind === 'same') line += countLines(p.text);
        else {
          out.push({ file, k, piece: p, line });
          line += countLines(p.target);
          k++;
        }
      }
    });
    return out;
  }, [files.data]);

  useEffect(() => setAt(0), [files.data]);

  if (details.error) return <ErrorBox error={details.error} title="Could not read conflicts" onRetry={details.reload} />;
  if (files.error) return <ErrorBox error={files.error} title="Could not read the files in conflict" onRetry={files.reload} />;
  if (!cd || !files.data) return <Loading label="Reading both sides…" />;
  if (cd.conflicts.length === 0) {
    return <Empty title="No conflicts">{draft.state === 'conflicted' ? 'Reload the draft to see its new state.' : 'Nothing to resolve.'}</Empty>;
  }
  const fs = files.data;
  const wholeFiles = fs.map((f, i) => ({ f, i })).filter(({ f }) => f.whole);
  // A text file whose sides merged cleanly here still needs saving, but has no place to decide.
  const decided = places.filter((p) => chosen[`${p.file}:${p.k}`] !== undefined).length + wholeFiles.filter(({ i }) => whole[i]).length;
  const total = places.length + wholeFiles.length;
  const canWrite = can('write');
  const sideName = cd.against.startsWith('main') ? 'main' : cd.against;
  const place = places.length ? places[Math.min(at, places.length - 1)] : undefined;
  const placeKey = place ? `${place.file}:${place.k}` : '';
  const eol = place ? (fs[place.file]!.eol ?? '\n') : '\n';
  const locked = !canWrite || progress !== null;

  async function save() {
    if (!cd) return;
    setError(null);
    try {
      const resolutions: Resolution[] = [];
      const uploads: { probe: UploadProbe; bytes: Uint8Array }[] = [];
      setProgress('Putting the files together…');
      for (let i = 0; i < fs.length; i++) {
        const f = fs[i]!;
        if (f.whole) {
          resolutions.push({ path: f.c.path, take: whole[i]! });
          continue;
        }
        const n = f.pieces!.filter((p) => p.kind === 'conflict').length;
        const text = assemble(
          f.pieces!,
          Array.from({ length: n }, (_, k) => chosen[`${i}:${k}`]),
          f.eol,
        );
        if (text === null) throw new Error(`${f.c.path} still has a place to decide.`);
        const id = await contentId(text);
        uploads.push({ probe: { path: f.c.path, sha256: id.sha256, size: id.size }, bytes: id.bytes });
        resolutions.push({ path: f.c.path, take: 'content', new_blob: id.sha256 });
      }
      if (uploads.length) {
        setProgress('Checking which content the draft still needs…');
        const check = await request<UploadCheckResponse>(`/drafts/${draft.draft_id}/uploads:check`, { method: 'POST', json: { items: uploads.map((u) => u.probe) } });
        const need = new Set(check.data.items.filter((i) => i.need).map((i) => i.sha256));
        for (const u of uploads.filter((x) => need.has(x.probe.sha256))) {
          setProgress(`Uploading ${u.probe.path}…`);
          // Content-addressed: the same bytes again are a 200, no Idempotency-Key needed.
          await request(`/drafts/${draft.draft_id}/uploads/${u.probe.sha256}`, { method: 'PUT', bytes: u.bytes });
        }
      }
      setProgress('Saving…');
      const body = { expected_rev: cd.rev, resolutions };
      const res = await request<RevisionResult>(`/drafts/${draft.draft_id}/resolve`, { method: 'POST', json: body, idempotencyKey: idem.keyFor(body) });
      idem.done();
      onResolved(res.data);
    } catch (e) {
      // Retryable failures keep the key so a retry replays.
      if (isApiError(e) && !e.retryable && e.status !== 0) idem.done();
      setError(e);
    } finally {
      setProgress(null);
    }
  }

  const who = place ? (fs[place.file]!.c.target_changes ?? [])[0] : undefined;

  return (
    <div className="h-rs">
      <p className="h-m h-s">
        {plural(cd.conflicts.length, 'file')}, {plural(total, 'place')} to decide, {decided} decided. Nothing is written until you save.
      </p>
      {place && (
        <section className="h-panel" aria-label="Place to decide">
          <div className="ph">
            <span className="mono">{fs[place.file]!.c.path}</span>
            <span className="h-m h-s">near line {place.line} of the result, both sides changed it</span>
            <span className="r h-row">
              <label className="h-s">
                <input type="checkbox" checked={showBase} onChange={(e) => setShowBase(e.target.checked)} /> Show the base
              </label>
              <button type="button" className="h-b sm" disabled={at === 0} onClick={() => setAt(at - 1)}>
                Previous
              </button>
              <span className="h-s h-m">
                {Math.min(at, places.length - 1) + 1} of {places.length}
              </span>
              <button type="button" className="h-b sm" disabled={at >= places.length - 1} onClick={() => setAt(at + 1)}>
                Next
              </button>
            </span>
          </div>
          {showBase && (
            <div className="h-pane base">
              <div className="lbl">What both sides started from</div>
              <pre className="mono">{place.piece.base || '(nothing)'}</pre>
            </div>
          )}
          <div className="h-sides">
            <div className="h-pane">
              <div className="lbl">
                On {sideName} now{' '}
                {who && (
                  <span className="h-m h-s">
                    <Who principal={who.author} by={who.agent_session ? { author: who.author, actor_kind: 'agent', agent_session: who.agent_session } : undefined} />, main@{who.seq}
                  </span>
                )}
              </div>
              <pre className="mono">{place.piece.target || '(nothing)'}</pre>
              <div className="h-row">
                <PickButton k={placeKey} text={place.piece.target} chosen={chosen} set={setChosen} disabled={locked}>
                  Use {sideName}
                </PickButton>
              </div>
            </div>
            <div className="h-pane">
              <div className="lbl">
                In your draft{' '}
                <span className="h-m h-s">
                  <Who by={draft.by} principal={draft.owner} />, r{cd.rev}
                </span>
              </div>
              <pre className="mono">{place.piece.draft || '(nothing)'}</pre>
              <div className="h-row">
                <PickButton k={placeKey} text={place.piece.draft} chosen={chosen} set={setChosen} disabled={locked}>
                  Use draft
                </PickButton>
                <PickButton k={placeKey} text={both(place.piece.target, place.piece.draft, eol)} chosen={chosen} set={setChosen} disabled={locked}>
                  Use both, {sideName} first
                </PickButton>
                <PickButton k={placeKey} text={both(place.piece.draft, place.piece.target, eol)} chosen={chosen} set={setChosen} disabled={locked}>
                  Use both, draft first
                </PickButton>
              </div>
            </div>
          </div>
          <div className="h-result">
            <label className="lbl" htmlFor="result">
              Result you can type in here
            </label>
            <textarea
              id="result"
              className="mono"
              spellCheck={false}
              placeholder="Pick a side above, or type the lines this place should have."
              rows={Math.max(4, countLines(chosen[placeKey] ?? place.piece.target) + 1)}
              value={chosen[placeKey] ?? ''}
              disabled={locked}
              onChange={(e) => setChosen((s) => ({ ...s, [placeKey]: withEol(e.target.value, eol) }))}
            />
            {chosen[placeKey] === '' && <p className="h-s h-warn">This place will be empty: its lines are removed from the file.</p>}
          </div>
        </section>
      )}

      {wholeFiles.map(({ f, i }) => (
        <section key={f.c.path} className="h-panel" aria-label={`Whole file ${f.c.path}`}>
          <div className="ph">
            <Link className="mono" to={treeHref(f.c.path, cd.against)}>
              {f.c.path}
            </Link>
            <span className="h-m h-s">Decided as a whole file: {f.whole}.</span>
          </div>
          <div className="h-row h-padx">
            {f.c.resolve.includes('target') && (
              <button type="button" className="h-b" aria-pressed={whole[i] === 'target'} disabled={locked} onClick={() => setWhole((s) => ({ ...s, [i]: 'target' }))}>
                Keep {sideName}&rsquo;s {f.c.target ? `(${shortHash(f.c.target)})` : '(deleted)'}
              </button>
            )}
            {f.c.resolve.includes('draft') && (
              <button type="button" className="h-b" aria-pressed={whole[i] === 'draft'} disabled={locked} onClick={() => setWhole((s) => ({ ...s, [i]: 'draft' }))}>
                Keep the draft&rsquo;s {f.c.draft ? `(${shortHash(f.c.draft)})` : '(deleted)'}
              </button>
            )}
          </div>
        </section>
      ))}

      <div className="h-row h-save">
        <button type="button" className="h-b pri" disabled={decided < total || !canWrite || progress !== null} onClick={() => void save()}>
          {progress ? 'Saving…' : `Save as r${cd.rev + 1}`}
        </button>
        <span className="h-m h-s" aria-live="polite">
          {progress ??
            (!canWrite
              ? 'Your key cannot write.'
              : decided < total
                ? `Decide every place first (${decided} of ${total}).`
                : 'Everything is decided. Saving writes one new revision with the whole files, or nothing.')}
        </span>
      </div>
      <p className="h-m h-s h-note">Same thing in the terminal: list the conflicts, then resolve each file with the content you want.</p>
      <Command text={`hum conflicts ${draft.draft_id}`} />

      <ErrorBox error={error} title={isApiError(error) && error.status >= 400 && error.status < 500 ? 'Nothing was saved' : 'Could not save; press Save again to retry safely'}>
        {isApiError(error) && error.code === 'REV_MISMATCH' && (
          <div className="h-s">
            <p>The draft moved to r{String(error.details.current ?? '?')} while you were deciding. Your choices here are not saved.</p>
            <button type="button" className="h-b sm" onClick={onStale}>
              See what changed
            </button>
          </div>
        )}
      </ErrorBox>
    </div>
  );
}

function PickButton({
  k,
  text,
  chosen,
  set,
  disabled,
  children,
}: {
  k: string;
  text: string;
  chosen: Record<string, string>;
  set: (f: (s: Record<string, string>) => Record<string, string>) => void;
  disabled: boolean;
  children: ReactNode;
}) {
  return (
    <button type="button" className="h-b sm" aria-pressed={chosen[k] === text} disabled={disabled} onClick={() => set((s) => ({ ...s, [k]: text }))}>
      {children}
    </button>
  );
}

function countLines(s: string): number {
  if (s === '') return 0;
  const n = s.split('\n').length;
  return s.endsWith('\n') ? n - 1 : n;
}
