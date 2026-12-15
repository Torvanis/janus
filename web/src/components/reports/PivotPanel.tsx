/**
 * Pivot view of a two-grouping report table: rows by columns of one value,
 * with row, column and grand totals. The server builds it from the stored
 * rows (GET /reports/runs/{id}/sections/{section}/pivot), so it covers every
 * row, not just one page, and its downloads match what is shown.
 */
import { Fragment, useEffect, useRef, useState, type CSSProperties, type ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { api, ApiError, qs } from '../../lib/api';
import { useUrlState } from '../../lib/hooks';
import type { DrillTarget } from '../../lib/reportDrill';
import type { PivotSpec } from '../../lib/reportCalc';
import { valueUnit } from '../../lib/reports';
import { RowActionSheet, type RowActions } from './DrillActions';
import './pivot.css';

export interface PivotColumn {
  key: string;
  label: string;
  unit?: string;
  /** Per-request money (see ReportColumn.per_unit). */
  per_unit?: boolean;
}
export interface PivotHeader {
  key: string;
  label: string;
  other?: boolean;
}
export interface PivotBodyRow {
  key: string;
  label: string;
  cells: (number | null)[];
  total: number | null;
  other?: boolean;
}
export interface PivotData {
  table: string;
  title: string;
  metric: PivotColumn;
  rows: PivotColumn;
  columns: PivotColumn;
  column_values: PivotHeader[];
  row_values: PivotBodyRow[];
  column_totals: (number | null)[];
  grand_total: number | null;
  totals: boolean;
  row_count: number;
  other_columns: number;
  notes: string[];
}
export interface PivotResponse {
  pivot: PivotData;
  metrics: PivotColumn[];
  dimensions: string[];
  limit: number;
  has_more: boolean;
}

export const PIVOT_PAGE = 200;

export function pivotPath(
  runID: string,
  tableKey: string,
  q: { rows?: string; cols?: string; metric?: string; limit?: number; format?: string },
): string {
  return `/api/v1/reports/runs/${encodeURIComponent(runID)}/sections/${encodeURIComponent(tableKey)}/pivot${qs(q)}`;
}

/** Table | Pivot switch of a two-grouping table. */
export function ViewToggle({
  title,
  view,
  onChange,
}: {
  title: string;
  view: string;
  onChange: (view: 'table' | 'pivot') => void;
}) {
  return (
    <div className="report-view-toggle" role="group" aria-label={`${title} view`}>
      {(['table', 'pivot'] as const).map((v) => (
        <button key={v} type="button" aria-pressed={view === v} onClick={() => onChange(v)}>
          {v === 'table' ? 'Table' : 'Pivot'}
        </button>
      ))}
    </div>
  );
}

/**
 * A label that may wrap only after its separators: "typesafe/jev-router"
 * breaks as "typesafe/ | jev-router", never inside a word.
 */
export function breakable(label: string): ReactNode {
  const parts = label.split(/(?<=[/_.@:])/);
  if (parts.length < 2) return label;
  return parts.map((part, i) => (
    <Fragment key={i}>
      {i > 0 && <wbr />}
      {part}
    </Fragment>
  ));
}

/** Whether a sideways-scrolling element has more to the right (edge fade and hint). */
function useMore(ref: { current: HTMLElement | null }, watch: string) {
  const [state, setState] = useState({ overflows: false, more: false });
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const update = () => {
      const overflows = el.scrollWidth > el.clientWidth + 1;
      setState({ overflows, more: overflows && el.scrollLeft + el.clientWidth < el.scrollWidth - 1 });
    };
    update();
    el.addEventListener('scroll', update, { passive: true });
    const observer = typeof ResizeObserver === 'undefined' ? null : new ResizeObserver(update);
    observer?.observe(el);
    return () => {
      el.removeEventListener('scroll', update);
      observer?.disconnect();
    };
  }, [ref, watch]);
  return state;
}

export function PivotPanel({
  name,
  runID,
  tableKey,
  title,
  spec,
  fips,
  format,
  rowActions,
}: {
  /** URL state prefix of this panel. */
  name: string;
  runID: string;
  tableKey: string;
  title: string;
  /** The definition's saved pivot of this table, used until the reader changes it. */
  spec?: PivotSpec;
  fips?: boolean;
  format: (value: number | null | undefined, unit: string) => string;
  /** Row actions of the report (drill-down, builder, request log) for the row values. */
  rowActions?: RowActions;
}): ReactNode {
  const [picked, setPicked] = useState<DrillTarget | null>(null);
  const [metric, setMetric] = useUrlState(`${name}.pvalue`, spec?.metric ?? '');
  const [rows, setRows] = useUrlState(`${name}.prows`, spec?.rows ?? '');
  const [heat, setHeat] = useUrlState(`${name}.pheat`, '');
  const [limit, setLimit] = useState(PIVOT_PAGE);
  const query = useQuery({
    queryKey: ['reports', 'pivot', runID, tableKey, metric, rows, limit],
    queryFn: ({ signal }) => api.get<PivotResponse>(pivotPath(runID, tableKey, { metric, rows, limit }), { signal }),
    retry: false,
    staleTime: 5 * 60_000,
  });
  const scrollRef = useRef<HTMLDivElement>(null);
  const data = query.data?.pivot;
  const edge = useMore(scrollRef, `${data?.column_values.length ?? 0}:${data?.row_values.length ?? 0}`);
  if (query.error)
    return (
      <section className="report-result-panel report-pivot">
        <h3>{title}</h3>
        <p role="alert">
          {query.error instanceof ApiError && query.error.status === 410
            ? 'The rows of this report are no longer stored. Run the report again to see a pivot table.'
            : query.error instanceof ApiError
              ? query.error.message
              : 'The pivot table could not be loaded.'}
        </p>
        <button type="button" className="btn" onClick={() => void query.refetch()}>
          Try again
        </button>
      </section>
    );
  if (!data || !query.data)
    return (
      <section className="report-result-panel report-pivot" aria-busy="true">
        <h3>{title}</h3>
        <p className="secondary">Loading the pivot table…</p>
      </section>
    );
  const unit = data.metric.unit ?? '';
  const peak = Math.max(
    0,
    ...data.row_values
      .filter((r) => !r.other)
      .flatMap((r) => r.cells.filter((v): v is number => typeof v === 'number').map(Math.abs)),
  );
  const shade = (v: number | null, other?: boolean): CSSProperties | undefined =>
    heat && peak > 0 && v !== null && !other
      ? ({ '--report-heat': Math.min(1, Math.abs(v) / peak).toFixed(3) } as CSSProperties)
      : undefined;
  const cell = (v: number | null, key: string, other?: boolean, extra = '') => (
    <td
      key={key}
      className={`report-result-numeric${extra}`}
      style={shade(v, other)}
      data-heat={shade(v, other) ? '' : undefined}
      title={v === null ? 'No value' : `Exact value: ${v} ${unit}`.trim()}
    >
      {v === null ? '—' : format(v, valueUnit(data.metric))}
    </td>
  );
  const [a, b] = query.data.dimensions;
  const dimLabel = (key: string) =>
    key === data.rows.key ? data.rows.label : key === data.columns.key ? data.columns.label : key;
  const canAct = !!rowActions?.dimensions.includes(data.rows.key);
  const download = (f: string) => pivotPath(runID, tableKey, { metric: data.metric.key, rows: data.rows.key, format: f });
  return (
    <section className="report-result-panel report-pivot">
      <h3>{title}</h3>
      <div className="report-result-controls report-pivot-controls">
        <label>
          <span className="field-label">Value</span>
          <select
            className="select"
            aria-label={`${title} pivot value`}
            value={data.metric.key}
            onChange={(e) => setMetric(e.target.value)}
          >
            {query.data.metrics.map((m) => (
              <option key={m.key} value={m.key}>
                {m.label}
              </option>
            ))}
          </select>
        </label>
        {a && b && (
          <label>
            <span className="field-label">Rows</span>
            <select
              className="select"
              aria-label={`${title} pivot rows`}
              value={data.rows.key}
              onChange={(e) => setRows(e.target.value)}
            >
              {[a, b].map((k) => (
                <option key={k} value={k}>
                  {dimLabel(k)}
                </option>
              ))}
            </select>
          </label>
        )}
        <label className="report-result-heat-toggle">
          <input type="checkbox" checked={!!heat} onChange={(e) => setHeat(e.target.checked ? '1' : '')} /> Heat map
        </label>
        <span className="report-pivot-downloads">
          Download{' '}
          <a href={download('csv')} download>
            CSV
          </a>{' '}
          ·{' '}
          <a href={download('xlsx')} download>
            Excel
          </a>
          {!fips && (
            <>
              {' '}
              ·{' '}
              <a href={download('pdf')} download>
                PDF
              </a>
            </>
          )}
        </span>
      </div>
      <div className="report-result-table-wrap" data-more={edge.more || undefined}>
        <div className="report-result-table-frame">
          <div
            ref={scrollRef}
            className="report-result-table-scroll report-pivot-scroll"
            role="region"
            aria-label={`${title} pivot table, scrollable`}
            aria-busy={query.isFetching || undefined}
            tabIndex={0}
          >
            <table className="report-pivot-table">
              <caption>
                {title}: {data.metric.label} by {data.rows.label.toLowerCase()} and {data.columns.label.toLowerCase()}
              </caption>
              <thead>
                <tr>
                  <th scope="col" className="report-pivot-corner">
                    <span className="report-pivot-label">
                      <span className="report-pivot-corner-part">
                        {data.rows.label} <span aria-hidden="true">↓</span>
                      </span>{' '}
                      /{' '}
                      <span className="report-pivot-corner-part">
                        {data.columns.label} <span aria-hidden="true">→</span>
                      </span>
                    </span>
                  </th>
                  {data.column_values.map((h) => (
                    <th
                      key={h.key}
                      scope="col"
                      title={h.label}
                      aria-label={h.label}
                      className={`report-result-numeric report-pivot-head${h.other ? ' report-pivot-other' : ''}`}
                    >
                      <span className="report-pivot-label">{breakable(h.label)}</span>
                    </th>
                  ))}
                  <th scope="col" className="report-result-numeric report-pivot-total">
                    Total
                  </th>
                </tr>
              </thead>
              <tbody>
                {data.row_values.map((r) => (
                  <tr key={r.key} className={r.other ? 'report-result-other' : undefined}>
                    <th scope="row" className="report-pivot-row" title={r.label}>
                      {canAct && !r.other ? (
                        <button
                          type="button"
                          className="report-row-value report-pivot-label"
                          aria-haspopup="dialog"
                          aria-label={`Actions for ${r.label}`}
                          onClick={() => setPicked({ table: tableKey, dimension: data.rows.key, value: r.key, label: r.label })}
                        >
                          {r.label}
                        </button>
                      ) : (
                        <span className="report-pivot-label">{r.label}</span>
                      )}
                    </th>
                    {r.cells.map((v, i) => cell(v, String(i), r.other))}
                    {cell(r.total, 'total', true, ' report-pivot-total')}
                  </tr>
                ))}
              </tbody>
              <tfoot>
                <tr>
                  <th scope="row" className="report-pivot-row">
                    Total
                  </th>
                  {data.column_totals.map((v, i) => cell(v, String(i), true))}
                  {cell(data.grand_total, 'grand', true, ' report-pivot-total')}
                </tr>
              </tfoot>
            </table>
          </div>
        </div>
        {edge.overflows && (
          <p className="report-result-scroll-hint" aria-hidden="true">
            Scroll for more →
          </p>
        )}
      </div>
      <p className="report-result-pagination" aria-live="polite">
        Showing {data.row_values.length} of {data.row_count} rows
        {query.isFetching && <span className="report-result-loading"> · Loading…</span>}
      </p>
      {query.data.has_more && (
        <button type="button" className="btn" onClick={() => setLimit((n) => Math.min(n + PIVOT_PAGE * 5, 5000))}>
          Show more rows
        </button>
      )}
      {heat && (
        <p className="report-result-heat-note">
          Heat map: darker cells hold larger values in this pivot table. Totals are not shaded. Every value is also written out.
        </p>
      )}
      {picked && rowActions && <RowActionSheet target={picked} actions={rowActions} onClose={() => setPicked(null)} />}
      {data.notes.length > 0 && (
        <ul className="report-pivot-notes">
          {data.notes.map((n, i) => (
            <li key={i}>{n}</li>
          ))}
        </ul>
      )}
    </section>
  );
}
