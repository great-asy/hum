import { Fragment, useMemo, useState, type ReactNode } from 'react';
import { parseUnifiedDiff } from '../lib/diff';
import { shortHash } from '../lib/sha256';
import type { DiffEntry, Thread } from '../lib/types';
import { threadLines } from './Threads';

const OP_LABEL: Record<string, string> = { add: 'added', modify: 'modified', delete: 'deleted', chmod: 'mode changed' };

/** Line discussions in a diff: threads on new-side lines, and where to start one. */
export interface DiffThreads {
  threads: Thread[];
  render: (t: Thread) => ReactNode;
  /** Clicking a new-side line number asks to comment on it. */
  onLine?: (line: number) => void;
  /** The new-side line whose comment box is open, and the box. */
  composer?: { line: number; node: ReactNode };
}

export function DiffFile({ entry, defaultOpen = true, discuss, bar }: { entry: DiffEntry; defaultOpen?: boolean; discuss?: DiffThreads; bar?: ReactNode }) {
  const [open, setOpen] = useState(defaultOpen);
  // Threads shown under the last line they cover; ones without a place now go at the end.
  const byLine = new Map<number, Thread[]>();
  const loose: Thread[] = [];
  for (const t of discuss?.threads ?? []) {
    const l = threadLines(t);
    if (!l) loose.push(t);
    else byLine.set(l.to, [...(byLine.get(l.to) ?? []), t]);
  }
  const placed = new Set<number>();
  const parsed = useMemo(() => (entry.unified ? parseUnifiedDiff(entry.unified) : null), [entry.unified]);
  const why = !parsed
    ? entry.pruned
      ? 'Content of one side was reclaimed by retention; no line diff.'
      : entry.op === 'chmod'
        ? `Mode ${entry.old_mode ?? '?'} → ${entry.new_mode ?? '?'}.`
        : 'Binary or over 1 MB: no line diff.'
    : null;

  return (
    <article className="card diff-file">
      <button type="button" className="diff-head" aria-expanded={open} onClick={() => setOpen((o) => !o)}>
        <span className={`caret${open ? ' caret-open' : ''}`} aria-hidden="true" />
        <span className="mono diff-path">{entry.path}</span>
        <span className={`op op-${entry.op}`}>{OP_LABEL[entry.op] ?? entry.op}</span>
        {discuss && discuss.threads.length > 0 && (
          <span className="h-s h-tcount">{discuss.threads.length === 1 ? '1 discussion' : `${discuss.threads.length} discussions`}</span>
        )}
        {parsed && (
          <span className="diff-stats">
            <span className="add-count">+{parsed.added}</span> <span className="del-count">−{parsed.removed}</span>
          </span>
        )}
        <span className="spacer" />
        <span className="mono muted small">
          {shortHash(entry.old_blob)}
          {entry.old_blob || entry.new_blob ? ' → ' : ''}
          {shortHash(entry.new_blob)}
        </span>
      </button>
      {bar}
      {open && (
        <div className="diff-body">
          {why && <p className="muted diff-note">{why}</p>}
          {parsed && (
            <div className="code-scroll">
              <table className="diff-table mono">
                <tbody>
                  {parsed.lines.map((l, i) => {
                    const here = l.newNo !== undefined && l.newNo !== null && l.kind !== 'del' ? byLine.get(l.newNo) : undefined;
                    if (here) placed.add(l.newNo!);
                    const composing = discuss?.composer && l.kind !== 'del' && l.newNo === discuss.composer.line;
                    return (
                    <Fragment key={i}>
                    <tr className={`dl dl-${l.kind}`}>
                      <td className="ln" aria-hidden="true">
                        {l.oldNo ?? ''}
                      </td>
                      <td className="ln">
                        {discuss?.onLine && l.newNo && l.kind !== 'del' && l.kind !== 'hunk' ? (
                          <button type="button" className="ln-b" title={`Comment on line ${l.newNo}`} onClick={() => discuss.onLine!(l.newNo!)}>
                            {l.newNo}
                          </button>
                        ) : (
                          <span aria-hidden="true">{l.newNo ?? ''}</span>
                        )}
                      </td>
                      <td className="sign" aria-hidden="true">
                        {l.kind === 'add' ? '+' : l.kind === 'del' ? '−' : ''}
                      </td>
                      <td className="code">
                        {l.kind === 'add' && <span className="sr-only">added: </span>}
                        {l.kind === 'del' && <span className="sr-only">removed: </span>}
                        {l.text}
                      </td>
                    </tr>
                    {(here || composing) && (
                      <tr className="dl-threads">
                        <td colSpan={4}>
                          {here?.map((t) => <Fragment key={t.thread_id}>{discuss!.render(t)}</Fragment>)}
                          {composing && discuss!.composer!.node}
                        </td>
                      </tr>
                    )}
                    </Fragment>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )}
          {discuss &&
            [...loose, ...[...byLine.entries()].filter(([n]) => !parsed || !placed.has(n)).flatMap(([, ts]) => ts)].map((t) => (
              <div key={t.thread_id} className="dl-loose">
                {discuss.render(t)}
              </div>
            ))}
        </div>
      )}
    </article>
  );
}
