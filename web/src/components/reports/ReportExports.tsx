import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import { ApiError } from '../../lib/api';
import {
  availableUntil,
  createExport,
  exportDownloadPath,
  exportPending,
  fileSize,
  legacyDownloadPath,
  listExports,
  type ReportExport,
} from '../../lib/reportResults';

export const exportFormats = [
  { format: 'pdf', name: 'PDF', detail: 'Formatted report with charts, for sharing and printing' },
  { format: 'xlsx', name: 'Excel', detail: 'Workbook with summary, every section and typed numbers' },
  { format: 'csv', name: 'CSV', detail: 'Main table only, one header row, for data tools' },
  { format: 'json', name: 'JSON', detail: 'Complete machine-readable snapshot with identifiers' },
];
const formatName = (format: string) => exportFormats.find((f) => f.format === format)?.name ?? format.toUpperCase();
/** How often a file being prepared is checked on. */
export const EXPORT_POLL_MS = 2000;

const newestFirst = (a: ReportExport, b: ReportExport) => Date.parse(b.created_at) - Date.parse(a.created_at);
function upsert(list: ReportExport[], item: ReportExport): ReportExport[] {
  return [item, ...list.filter((e) => e.id !== item.id)].sort(newestFirst);
}
// Every finished file stays listed; a failed or removed one only while it is the newest of its format.
function visibleFiles(list: ReportExport[]): ReportExport[] {
  const newest = new Map<string, string>();
  for (const e of [...list].sort(newestFirst)) if (!newest.has(e.format)) newest.set(e.format, e.id);
  return [...list].sort(newestFirst).filter((e) => e.status === 'complete' || exportPending(e) || newest.get(e.format) === e.id);
}
function problemText(error: unknown): string {
  if (error instanceof ApiError) {
    if (error.status === 410) return 'This result was removed after its keep period.';
    if (error.status === 409) return 'This result is not ready yet.';
    if (error.status === 0) return 'Janus could not be reached. Check your connection and try again.';
    if (error.status === 400 && error.message) return error.message;
  }
  return 'Something went wrong. Try again.';
}

/**
 * Downloads of a finished run. Each format is made once on the server and kept
 * for a while; asking again reuses the file. Older servers without saved files
 * get direct download links instead.
 */
export function ReportExports({
  runID,
  fips,
  dataThrough,
  dataAsOf,
  timezone,
  onRunAgain,
}: {
  runID: string;
  fips: boolean;
  dataThrough?: string;
  dataAsOf?: string | null;
  timezone: string;
  onRunAgain?: () => void;
}): ReactNode {
  const [files, setFiles] = useState<ReportExport[] | null>(null);
  const [serverFormats, setServerFormats] = useState<string[] | null>(null);
  const [legacy, setLegacy] = useState(false);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [creating, setCreating] = useState('');
  const [createError, setCreateError] = useState<{ format: string; error: unknown } | null>(null);
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  const load = useCallback(async () => {
    try {
      const data = await listExports(runID);
      if (!alive.current) return;
      setFiles([...(data.exports ?? [])].sort(newestFirst));
      setServerFormats(data.formats ?? null);
      setLoadError(null);
    } catch (error) {
      if (!alive.current) return;
      if (error instanceof ApiError && error.status === 404) setLegacy(true);
      else setLoadError(error);
    }
  }, [runID]);
  useEffect(() => {
    setFiles(null);
    setLegacy(false);
    setLoadError(null);
    setCreateError(null);
    void load();
  }, [load]);
  const preparing = !!files?.some(exportPending);
  // Check on files being prepared every 2 s; stops when they are done or the page is left.
  useEffect(() => {
    if (!preparing || legacy || loadError) return;
    const timer = setTimeout(() => void load(), EXPORT_POLL_MS);
    return () => clearTimeout(timer);
  }, [files, preparing, legacy, loadError, load]);
  const create = async (format: string) => {
    setCreating(format);
    setCreateError(null);
    try {
      const { export: made } = await createExport(runID, format);
      if (!alive.current) return;
      setFiles((current) => upsert(current ?? [], made));
    } catch (error) {
      if (!alive.current) return;
      if (error instanceof ApiError && error.status === 404) setLegacy(true);
      else setCreateError({ format, error });
    } finally {
      if (alive.current) setCreating('');
    }
  };
  const formats = exportFormats.filter(
    (f) => !(fips && f.format === 'pdf') && (legacy || !serverFormats || serverFormats.includes(f.format)),
  );
  const shown = visibleFiles(files ?? []);
  return (
    <div className="report-downloads">
      {dataThrough && (
        <p className="report-downloads-asof">
          Data through <time dateTime={dataAsOf ?? undefined}>{dataThrough}</time>
        </p>
      )}
      {legacy ? (
        <nav aria-label="Download report">
          {formats.map((f) => (
            <a key={f.format} href={legacyDownloadPath(runID, f.format)} download>
              <strong>{f.name}</strong>
              <span>{f.detail}</span>
            </a>
          ))}
        </nav>
      ) : (
        <>
          <div className="report-downloads-formats" role="group" aria-label="Create a file">
            {formats.map((f) => {
              const pending = files?.some((e) => e.format === f.format && exportPending(e));
              return (
                <button
                  key={f.format}
                  type="button"
                  disabled={creating === f.format || pending}
                  onClick={() => void create(f.format)}
                >
                  <strong>{f.name}</strong>
                  <span>{pending ? 'Preparing a file; it appears below when ready' : f.detail}</span>
                </button>
              );
            })}
          </div>
          {createError && (
            <div className="report-result-problem" role="alert">
              <p>
                {formatName(createError.format)}: {problemText(createError.error)}
              </p>
              {createError.error instanceof ApiError && createError.error.status === 410 ? (
                onRunAgain && (
                  <button type="button" className="btn btn-primary" onClick={onRunAgain}>
                    Run again
                  </button>
                )
              ) : (
                <button type="button" className="btn" onClick={() => void create(createError.format)}>
                  Try again
                </button>
              )}
            </div>
          )}
          {!!loadError && (
            <div className="report-result-problem" role="alert">
              <p>Your files could not be loaded. {problemText(loadError)}</p>
              <button type="button" className="btn" onClick={() => void load()}>
                Try again
              </button>
            </div>
          )}
          {files === null && !loadError && <p className="report-downloads-empty">Loading your files…</p>}
          {files !== null && shown.length === 0 && (
            <p className="report-downloads-empty">Choose a format to create a file. It stays available for a while.</p>
          )}
          {shown.length > 0 && (
            <ul className="report-downloads-files" aria-label="Your files">
              {shown.map((file) => (
                <li key={file.id} data-status={file.status}>
                  <div>
                    <strong>{formatName(file.format)}</strong>
                    {file.file_name && <span className="report-downloads-name">{file.file_name}</span>}
                  </div>
                  {exportPending(file) && (
                    <p role="status" className="report-downloads-preparing">
                      Preparing…
                    </p>
                  )}
                  {file.status === 'complete' && (
                    <p className="report-downloads-ready">
                      <a href={exportDownloadPath(runID, file.id)} download={file.file_name || true}>
                        Download {formatName(file.format)}
                      </a>
                      <span>{[fileSize(file.size), availableUntil(file.expires_at, timezone)].filter(Boolean).join(' · ')}</span>
                    </p>
                  )}
                  {file.status === 'failed' && (
                    <div className="report-downloads-failed">
                      <p>{file.error || 'This file could not be created.'}</p>
                      <button type="button" disabled={creating === file.format} onClick={() => void create(file.format)}>
                        Try again
                      </button>
                    </div>
                  )}
                  {file.status === 'expired' && (
                    <div className="report-downloads-failed">
                      <p>This file was removed after its keep period.</p>
                      <button type="button" disabled={creating === file.format} onClick={() => void create(file.format)}>
                        Create again
                      </button>
                    </div>
                  )}
                </li>
              ))}
            </ul>
          )}
        </>
      )}
    </div>
  );
}
