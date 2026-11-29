import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import { ApiError } from '../../lib/api';
import { fetchSectionPage, type PagedRow } from '../../lib/reportResults';

/** A table the server pages, sorts and searches. */
export interface ServerTable {
  runID: string;
  tableKey: string;
  /** Every row of the table, not just the preview. */
  rowCount: number;
}
interface Query {
  limit: number;
  offset: number;
  sort?: { key: string; descending: boolean } | null;
  q: string;
}
interface Shown {
  rows: PagedRow[];
  total: number;
  /** Offset of the first row in `rows`. */
  offset: number;
}
export interface ServerTableState extends Shown {
  /** A page is on its way; the rows shown are the previous page. */
  loading: boolean;
  error: unknown;
  reload: () => void;
}

/**
 * One page of a server-paged table. The first page comes from the result's
 * preview when it already holds it; every other page, sort and search is a
 * server request. The previous page stays visible while the next one loads.
 */
export function useServerTable(table: ServerTable | undefined, preview: PagedRow[], query: Query): ServerTableState {
  const { limit, offset, q } = query;
  const sortKey = query.sort?.key ?? '';
  const descending = query.sort?.descending ?? false;
  const fromPreview = !!table && offset === 0 && !sortKey && !q && preview.length >= Math.min(limit, table.rowCount);
  const [page, setPage] = useState<Shown | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [attempt, setAttempt] = useState(0);
  const latest = useRef(0);
  const runID = table?.runID ?? '';
  const tableKey = table?.tableKey ?? '';
  useEffect(() => {
    if (!table || fromPreview) {
      latest.current++;
      setLoading(false);
      setError(null);
      return;
    }
    const id = ++latest.current;
    setLoading(true);
    setError(null);
    fetchSectionPage(runID, tableKey, {
      limit,
      offset,
      sort: sortKey || undefined,
      dir: descending ? 'desc' : 'asc',
      q: q || undefined,
    }).then(
      (next) => {
        if (id !== latest.current) return;
        setPage({ rows: next.rows ?? [], total: next.total ?? 0, offset });
        setLoading(false);
      },
      (failure: unknown) => {
        if (id !== latest.current) return;
        setError(failure);
        setLoading(false);
      },
    );
    // `table` is identified by runID/tableKey; the object itself is rebuilt each render.
  }, [runID, tableKey, fromPreview, limit, offset, sortKey, descending, q, attempt]);
  // Leaving the page drops any answer still on its way.
  useEffect(
    () => () => {
      latest.current++;
    },
    [],
  );
  const reload = useCallback(() => setAttempt((n) => n + 1), []);
  // What was last on screen, so a page that is loading never blanks the table.
  const shown = useRef<Shown>({ rows: [], total: 0, offset: 0 });
  if (!table) return { rows: [], total: 0, offset: 0, loading: false, error: null, reload };
  if (fromPreview) shown.current = { rows: preview.slice(0, limit), total: table.rowCount, offset: 0 };
  else if (page && !loading) shown.current = page;
  else if (!loading && !shown.current.rows.length) shown.current = { rows: [], total: table.rowCount, offset };
  return { ...shown.current, loading: !fromPreview && loading, error: fromPreview ? null : error, reload };
}

/** Search text that waits 300 ms after the last keystroke before it is applied. */
export function useDebouncedSearch(applied: string, apply: (value: string) => void, delay = 300) {
  const [draft, setDraft] = useState(applied);
  const pending = useRef<ReturnType<typeof setTimeout> | null>(null);
  const applyRef = useRef(apply);
  applyRef.current = apply;
  // Follow outside changes (Clear, back/forward) when nothing is being typed.
  useEffect(() => {
    if (!pending.current) setDraft(applied);
  }, [applied]);
  useEffect(
    () => () => {
      if (pending.current) clearTimeout(pending.current);
    },
    [],
  );
  const change = (value: string) => {
    setDraft(value);
    if (pending.current) clearTimeout(pending.current);
    pending.current = null;
    if (delay <= 0) {
      apply(value);
      return;
    }
    pending.current = setTimeout(() => {
      pending.current = null;
      applyRef.current(value);
    }, delay);
  };
  const reset = () => {
    if (pending.current) clearTimeout(pending.current);
    pending.current = null;
    setDraft('');
  };
  return { draft, change, reset };
}

/** A failed page load in plain words, with the action that helps. */
export function ServerTableProblem({
  error,
  onRetry,
  onRunAgain,
}: {
  error: unknown;
  onRetry: () => void;
  onRunAgain?: () => void;
}): ReactNode {
  const status = error instanceof ApiError ? error.status : 0;
  if (status === 410) {
    return (
      <div className="report-result-problem" role="alert">
        <p>This result was removed after its keep period.</p>
        {onRunAgain && (
          <button type="button" className="btn btn-primary" onClick={onRunAgain}>
            Run again
          </button>
        )}
      </div>
    );
  }
  const text =
    status === 409
      ? 'This result is not ready yet.'
      : status === 0
        ? 'These rows could not be loaded. Check your connection and try again.'
        : 'These rows could not be loaded.';
  return (
    <div className="report-result-problem" role="alert">
      <p>{text}</p>
      <button type="button" className="btn" onClick={onRetry}>
        Try again
      </button>
    </div>
  );
}
