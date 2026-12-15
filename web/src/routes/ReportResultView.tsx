import { useEffect, useRef, useState, type CSSProperties, type ReactNode } from 'react';
import { pageOffset } from '../lib/collections';
import { useUrlState, useUrlStateBatch } from '../lib/hooks';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useSearchParams } from 'react-router-dom';
import { hasViewParams, viewFromParams, viewParams, type ReportView, type ViewPanel } from '../lib/reportViews';
import type { ReportApprox, ReportPlan, ReportResult } from '../lib/reports';
import { useFIPSEdition, useLocalOnly } from '../app/session';
import { isCostMetric, USD_PER_UNIT, valueUnit } from '../lib/reports';
import { formatNumber, formatReportPercent, formatUSD } from '../lib/format';
import { changeMark, compareBase, compareToLabel, isRateUnit, pointsMark, pointsText, ratePoints } from '../lib/reportCompare';
import { api, ApiError } from '../lib/api';
import {
  otherLabel,
  showingText,
  tableKeys,
  topNNote,
  type PagedResult,
  type PagedRow,
  type ReportTopN,
} from '../lib/reportResults';
import { ServerTableProblem, useDebouncedSearch, useServerTable, type ServerTable } from '../components/reports/ReportTablePager';
import { ReportExports } from '../components/reports/ReportExports';
import { RowActionSheet, type RowActions } from '../components/reports/DrillActions';
import type { DrillTarget } from '../lib/reportDrill';
import { PivotPanel, ViewToggle } from '../components/reports/PivotPanel';
import { FinanceSummary } from '../components/reports/FinanceSummary';
import { ForecastSpendChart } from '../components/reports/ForecastSpendChart';
import { SLASummary } from '../components/reports/SLASummary';
import type { PivotSpec } from '../lib/reportCalc';
import { AreaChart, ShareBar, StackedBarChart, seriesColor, useElementWidth } from '../components/charts';
import './report-result.css';

type Column = ReportResult['columns'][number];
// Format a column's values with valueText(v, valueUnit(column)): per-request
// money columns (column.per_unit) keep the exact amount.
function valueText(value: number | null | undefined, unit: string): string {
  if (value == null || !Number.isFinite(value)) return 'Unknown';
  // Per-request amounts (cost per request) are exact, like the request log.
  if (unit === USD_PER_UNIT) return formatUSD(Math.round(value * 1e9));
  if (/^(?:nano_?usd|USD)$/i.test(unit)) {
    const usd = /nano/i.test(unit) ? value / 1e9 : value;
    // Report figures are summaries: under one cent reads "<$0.01" (the exact
    // value is the cell's title); exports keep the raw number.
    if (usd !== 0 && Math.abs(usd) < 0.01) return usd < 0 ? '-<$0.01' : '<$0.01';
    return new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD' }).format(usd);
  }
  if (unit === 'ratio' || unit === 'percent' || unit === '%') {
    const percent = unit === 'ratio' ? value * 100 : value;
    // Keep genuinely tiny measurements visible instead of rounding them to zero.
    if (Math.abs(percent) > 0 && Math.abs(percent) < 0.1)
      return `${new Intl.NumberFormat('en-US', { maximumSignificantDigits: 6 }).format(percent)}%`;
    // Near 100 keeps two decimals; only exactly 100 reads as 100%.
    return formatReportPercent(percent);
  }
  const number = Number.isInteger(value)
    ? formatNumber(value)
    : unit === 'number'
      ? // Calculated numbers: a readable precision; the exact value is in the title.
        new Intl.NumberFormat(
          'en-US',
          Math.abs(value) >= 100
            ? { maximumFractionDigits: 1 }
            : Math.abs(value) >= 1
              ? { maximumFractionDigits: 2 }
              : { maximumSignificantDigits: 3 },
        ).format(value)
      : new Intl.NumberFormat(undefined, { maximumSignificantDigits: 15 }).format(value);
  // Column headings already name counts and tokens; other units stay explicit.
  return `${number}${unit === 'percent' || unit === '%' ? '%' : unit && !['count', 'ratio', 'number', 'tokens', 'requests'].includes(unit) ? ` ${unit}` : ''}`;
}
// Estimates are shown with two significant digits so they never look more
// precise than the histogram behind them; milliseconds read as seconds from 1 s.
function roughText(value: number, unit: string): string {
  if (unit === 'ms') {
    const two = (n: number) => new Intl.NumberFormat('en-US', { maximumSignificantDigits: 2 }).format(n);
    return Math.abs(value) >= 1000 ? `${two(value / 1000)} s` : `${two(value)} ms`;
  }
  return valueText(value, unit);
}
/** "≈ 1.2 s" and its range, for a value the server marked as an estimate. */
function approxText(value: number, unit: string, approx: ReportApprox): { text: string; title: string } {
  return {
    text: `≈ ${roughText(value, unit)}`,
    title: `Estimated: between ${roughText(approx.low, unit)} and ${roughText(approx.high, unit)}`,
  };
}
/** Display text and tooltip for a numeric value, exact or estimated. */
function shownValue(value: number | null | undefined, unit: string, approx?: ReportApprox): { text: string; title: string } {
  if (approx && value != null && Number.isFinite(value)) return approxText(value, unit, approx);
  return { text: valueText(value, unit), title: `${value ?? 'Unknown'} ${unit === USD_PER_UNIT ? 'USD' : unit}`.trim() };
}
// Reader heading: producer labels such as "team name (current)" or "disabled cost
// requests" become "Team" / "Disabled cost requests"; the unit appears once.
export function columnTitle(column: Column): string {
  let text = (column.label || column.key.replaceAll('_', ' ')).trim().replace(/ name \(current\)$/, '');
  if (!text) text = column.key.replace(/_label$/, '').replaceAll('_', ' ');
  return text.charAt(0).toUpperCase() + text.slice(1);
}
export function columnHeading(column: Column): string {
  const title = columnTitle(column);
  const unit = column.unit.trim();
  if (!unit || /^(count|number|requests|ratio|percent|%)$/i.test(unit)) return title;
  if (/^tokens$/i.test(unit)) return /token/i.test(title) ? title : `${title} (tokens)`;
  // Durations carry their own unit ("850 ms", "≈ 21 s"), so the heading names none.
  if (/^ms$/i.test(unit)) return title;
  if (title.toLowerCase().includes(unit.toLowerCase())) return title;
  return `${title} (${/^nano_?usd$/i.test(unit) ? 'USD' : unit})`;
}
// Opaque identities are replaced by their display-name companion when present.
// A rate's relative change (a percent of a percent) is left out: its Change
// column already reads in points.
function readerColumns(columns: Column[], rows: Row[]): Column[] {
  return columns.filter(
    (column) =>
      !rateRelativeChange(column, columns) &&
      (column.key.endsWith('_label') || !rows.some((row) => Object.hasOwn(row.dimensions, `${column.key}_label`))),
  );
}
/** Unit of a compared metric: its own column's, else the unit its change column carries. */
function metricUnitOf(metric: string, columns: Column[]): string {
  return columns.find((c) => c.key === metric)?.unit || columns.find((c) => c.key === `${metric}_change`)?.unit || '';
}
function rateRelativeChange(column: Column, columns: Column[]): boolean {
  const base = compareBase(column.key);
  return base?.suffix === '_change_ratio' && isRateUnit(metricUnitOf(base.metric, columns));
}
/** Short sub-heading of a column inside its metric's group. */
const COMPARE_SUBHEADING: Record<string, string> = { _previous: 'Earlier', _change: 'Change', _change_ratio: 'Change %' };
/** Calendar dimensions whose values are dates ("2026-12-15"). */
const DATE_DIMENSIONS = new Set(['day', 'week', 'month']);
/**
 * Header groups of a compared table: each metric with its comparison columns
 * (consecutive, in order) is one group headed by the metric; other columns
 * stand alone. Null when nothing is compared (one header row).
 */
export function compareHeaderGroups(
  shown: Column[],
  columns: Column[],
): { key: string; title: string; columns: { column: Column; label: string }[] }[] | null {
  const metricKeys = columns.map((c) => c.key);
  // Only metrics with a comparison column on screen form a group.
  const compared = new Set(shown.map((c) => compareBase(c.key, metricKeys)?.metric).filter((m): m is string => !!m));
  if (!compared.size) return null;
  const groups: { key: string; title: string; columns: { column: Column; label: string }[] }[] = [];
  for (const column of shown) {
    const base = compareBase(column.key, metricKeys);
    const key = base?.metric ?? (compared.has(column.key) ? column.key : '');
    const label = base ? (COMPARE_SUBHEADING[base.suffix] ?? columnHeading(column)) : 'Now';
    const last = groups[groups.length - 1];
    if (key && last?.key === key) {
      last.columns.push({ column, label });
      continue;
    }
    const metric = columns.find((c) => c.key === key);
    groups.push({ key, title: key && metric ? columnHeading(metric) : columnHeading(column), columns: [{ column, label }] });
  }
  return groups.some((g) => g.key) ? groups : null;
}
/**
 * Whether a sideways-scrolling element has more to the right: drives the
 * edge fade and the "Scroll for more" hint, which go away at the end.
 */
function useMoreToTheRight(ref: { current: HTMLElement | null }, watch: string) {
  const [state, setState] = useState({ overflows: false, more: false });
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const check = () => {
      const overflows = el.scrollWidth - el.clientWidth > 2;
      const more = overflows && el.scrollWidth - el.clientWidth - el.scrollLeft > 2;
      setState((prev) => (prev.overflows === overflows && prev.more === more ? prev : { overflows, more }));
    };
    check();
    el.addEventListener('scroll', check, { passive: true });
    const observer = typeof ResizeObserver === 'undefined' ? null : new ResizeObserver(check);
    observer?.observe(el);
    if (el.firstElementChild) observer?.observe(el.firstElementChild);
    return () => {
      el.removeEventListener('scroll', check);
      observer?.disconnect();
    };
  }, [ref, watch]);
  return state;
}
const worseWhenHigher = /cost|error|denial|block|latency|ttfb|unpriced|estimated|unknown|_ms$/i;
function change(
  key: string,
  current: number | null | undefined,
  previous: number | null | undefined,
  unit: string,
  priorApprox?: ReportApprox,
): { text: string; tone: 'good' | 'bad' | 'neutral'; arrow: string } {
  if (current == null || previous == null || !Number.isFinite(current) || !Number.isFinite(previous))
    return { text: 'No prior-period value', tone: 'neutral', arrow: '' };
  const difference = current - previous;
  const prior = priorApprox ? approxText(previous, unit, priorApprox).text : valueText(previous, unit);
  if (difference === 0) return { text: `No change vs prior (${prior})`, tone: 'neutral', arrow: '' };
  const rising = difference > 0;
  const good = worseWhenHigher.test(key) ? !rising : rising;
  // Rates move in percentage points: 99.1% → 93.1% is −6.0 points, not −6%.
  if (isRateUnit(unit)) {
    const points = ratePoints(difference, unit);
    if (Math.abs(points) < 0.05) return { text: `No change vs prior (${prior})`, tone: 'neutral', arrow: '' };
    return { text: `${pointsText(points)} vs prior (${prior})`, tone: good ? 'good' : 'bad', arrow: rising ? '▲' : '▼' };
  }
  if (previous === 0) return { text: `New this period (prior ${prior})`, tone: 'neutral', arrow: '▲' };
  const percent = (difference / Math.abs(previous)) * 100;
  if (Math.abs(percent) < 0.05) return { text: `No change vs prior (${prior})`, tone: 'neutral', arrow: '' };
  const amount = new Intl.NumberFormat('en-US', { maximumFractionDigits: 1 }).format(Math.abs(percent));
  return {
    text: `${rising ? '+' : '−'}${amount}% vs prior (${prior})`,
    tone: good ? 'good' : 'bad',
    arrow: rising ? '▲' : '▼',
  };
}
// A "nice" 1/2/2.5/5 × 10^n step giving about four intervals.
function niceStep(span: number, whole: boolean): number {
  const target = (span || 1) / 4;
  let step = 10 ** Math.floor(Math.log10(target));
  step *= (whole ? [1, 2, 5, 10] : [1, 2, 2.5, 5, 10]).find((factor) => step * factor >= target) ?? 10;
  return whole ? Math.max(1, Math.round(step)) : step;
}
// Warnings repeated for the prior period are merged so each caveat reads once.
function readerNotices(result: ReportResult): string[] {
  const order: string[] = [];
  const seen = new Map<string, { current: boolean; prior: boolean }>();
  for (const warning of [...result.warnings, ...(result.comparison_warnings ?? [])]) {
    const text = warning.replace(/^Previous period: /, '');
    const state = seen.get(text) ?? { current: false, prior: false };
    if (text === warning) state.current = true;
    else state.prior = true;
    if (!seen.has(text)) order.push(text);
    seen.set(text, state);
  }
  return order.map((text) => {
    const state = seen.get(text)!;
    if (state.current && state.prior) return `${text} Applies to this and the prior period.`;
    return state.prior ? `Prior period: ${text}` : text;
  });
}
function periodLabel(start: string, end: string, timezone: string): string {
  const zone = timezone || 'UTC';
  const s = new Date(start);
  const e = new Date(end);
  const midnight = (d: Date) =>
    new Intl.DateTimeFormat('en-US', { timeZone: zone, hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }).format(d) ===
    '00:00';
  const date = (d: Date, year = true) =>
    d.toLocaleDateString('en-US', { month: 'short', day: 'numeric', ...(year ? { year: 'numeric' } : {}), timeZone: zone });
  if (!Number.isFinite(s.getTime()) || !Number.isFinite(e.getTime())) return 'Unknown period';
  if (midnight(s) && midnight(e)) {
    const last = new Date(e.getTime() - 1);
    return `${date(s, date(s).slice(-4) !== date(last).slice(-4))} – ${date(last)}`;
  }
  const time = (d: Date) =>
    d.toLocaleString('en-US', {
      month: 'short',
      day: 'numeric',
      year: 'numeric',
      hour: '2-digit',
      minute: '2-digit',
      hourCycle: 'h23',
      timeZone: zone,
    });
  return `${time(s)} – ${time(e)}`;
}
type Row = PagedRow;
function cell(row: Row, column: Column): string | number | null {
  if (Object.hasOwn(row.dimensions, column.key)) return row.dimensions[column.key] || null;
  const value = row.values[column.key];
  return value == null || !Number.isFinite(value) ? null : value;
}
// Escape separators as well as URL characters so run and section IDs cannot collide.
function panelName(...parts: string[]): string {
  return `report.${parts.map((part) => encodeURIComponent(part).replace(/\./g, '%2E')).join('.')}`;
}
// Signed number for a change column ("+12", "−3.5%").
function signedText(value: number, unit: string): string {
  const text = valueText(Math.abs(value), unit);
  return value > 0 ? `+${text}` : value < 0 ? `−${text}` : text;
}
/** A comparison cell: baseline values as they are, changes signed, marks for large changes. */
function CompareCell({
  column,
  value,
  approx,
  baseUnit,
  highlightPercent,
  extraClass = '',
}: {
  column: Column;
  value: number | null;
  approx?: ReportApprox;
  baseUnit: string;
  highlightPercent?: number;
  /** Extra class names, each with a leading space. */
  extraClass?: string;
}): ReactNode {
  const kind = compareBase(column.key)?.suffix;
  if (value === null)
    return (
      <td className={`report-result-numeric report-result-compare${extraClass}`} title="No comparison value">
        —
      </td>
    );
  if (kind === '_previous') {
    const shown = shownValue(value, valueUnit(column) || baseUnit, approx);
    return (
      <td className={`report-result-numeric report-result-compare${extraClass}`} title={shown.title}>
        {shown.text}
      </td>
    );
  }
  const unit = kind === '_change_ratio' ? 'ratio' : valueUnit(column) || baseUnit;
  // A rate's change reads in percentage points and carries the mark itself.
  const rate = kind === '_change' && isRateUnit(unit);
  const format = (v: number) => (rate ? pointsText(ratePoints(v, unit)) : signedText(v, unit));
  const mark =
    kind === '_change_ratio'
      ? changeMark(value, highlightPercent)
      : rate
        ? pointsMark(ratePoints(value, unit), highlightPercent)
        : null;
  const text = `${approx ? '≈ ' : ''}${format(value)}`;
  return (
    <td
      className={`report-result-numeric report-result-compare${mark ? ' report-result-marked' : ''}${extraClass}`}
      data-mark={mark ?? undefined}
      title={approx ? `Estimated: between ${format(approx.low)} and ${format(approx.high)}` : `Exact value: ${value}`}
    >
      {mark && (
        <span className="report-result-mark" aria-hidden="true">
          {mark === 'up' ? '▲ ' : '▼ '}
        </span>
      )}
      {text}
      {mark && (
        <span className="sr-only">
          {' '}
          · {mark === 'up' ? 'up' : 'down'} by at least {highlightPercent}
          {rate ? ' points' : '%'}
        </span>
      )}
    </td>
  );
}
function DataPanel({
  name,
  title,
  columns,
  rows,
  onDrillDown,
  rowActions,
  tableKey = 'main',
  server,
  topN,
  onRunAgain,
  highlightPercent,
  comparisonUnavailable = false,
}: {
  name: string;
  title: string;
  columns: Column[];
  rows: Row[];
  onDrillDown?: (dimension: string, value: string) => void;
  /** Row values open drill-down and request actions (replaces the Explore column). */
  rowActions?: RowActions;
  /** The table's key on the server: 'main' or a section's key. */
  tableKey?: string;
  /** Set when the server holds the rows: paging, sort and search become server requests. */
  server?: ServerTable;
  /** The groups cap of this table, when it produced an Other row. */
  topN?: ReportTopN | null;
  onRunAgain?: () => void;
  /** Mark relative changes of at least this many percent (comparison columns). */
  highlightPercent?: number;
  /** The comparison period lacks data (coverage): earlier values are not shown either. */
  comparisonUnavailable?: boolean;
}): ReactNode {
  const [search] = useUrlState(`${name}.q`, '');
  const [hiddenValue] = useUrlState(`${name}.hide`, '');
  const [heat, setHeat] = useUrlState(`${name}.heat`, '');
  const hidden = new Set(hiddenValue.split(',').filter(Boolean));
  const [pageValue] = useUrlState(`${name}.page`, '0');
  const [sortValue] = useUrlState(`${name}.sort`, '');
  const [size] = useUrlState(`${name}.size`, '25');
  const limit = [10, 25, 50, 100].includes(Number(size)) ? Number(size) : 25;
  const batch = useUrlStateBatch();
  const update = (key: string, value: string) => batch({ [`${name}.${key}`]: value, [`${name}.page`]: null });
  const setOffset = (next: number) => batch({ [`${name}.page`]: next ? String(next) : null });
  // Server tables wait for a pause in typing; snapshot tables filter as you type.
  const typed = useDebouncedSearch(search, (value) => update('q', value), server ? 300 : 0);
  const sort = /:(asc|desc)$/.test(sortValue)
    ? { key: sortValue.replace(/:(asc|desc)$/, ''), descending: sortValue.endsWith(':desc') }
    : null;
  const sortColumn = columns.find((column) => column.key === sort?.key);
  const term = search.trim().toLowerCase();
  const requested = pageOffset(pageValue, limit);
  const remote = useServerTable(server, rows, {
    limit,
    offset: requested,
    sort: sortColumn ? sort : null,
    q: search.trim(),
  });
  // Only visible columns are searchable; hidden values in old snapshots stay hidden.
  const filtered = server
    ? rows
    : rows.filter(
        (row) =>
          columns.some((column) =>
            String(cell(row, column) ?? 'Unknown')
              .toLowerCase()
              .includes(term),
          ) || !term,
      );
  const total = server ? remote.total : filtered.length;
  const sample = server ? [...rows, ...remote.rows] : rows;
  const dimension = columns.find((column) => sample.some((row) => Object.hasOwn(row.dimensions, column.key)));
  const available = readerColumns(columns, sample);
  // Hidden columns stay hidden; at least one column is always shown.
  const kept = available.filter((column) => !hidden.has(column.key));
  const shown = kept.length ? kept : available.slice(0, 1);
  const setHidden = (key: string, hide: boolean) => {
    const next = new Set(hidden);
    if (hide) next.add(key);
    else next.delete(key);
    batch({ [`${name}.hide`]: [...next].join(',') || null });
  };
  const metricKeys = columns.map((c) => c.key);
  const compareOf = (column: Column) => compareBase(column.key, metricKeys);
  const firstDimension = shown.find((column) => sample.some((row) => Object.hasOwn(row.dimensions, column.key)));
  const sorted = [...filtered];
  if (!server && sort && sortColumn)
    sorted.sort((a, b) => {
      // The Other row stays last in either direction, as on the server.
      if (!!a.other !== !!b.other) return a.other ? 1 : -1;
      const av = cell(a, sortColumn),
        bv = cell(b, sortColumn);
      if (av === null) return bv === null ? 0 : 1;
      if (bv === null) return -1;
      const order = typeof av === 'number' && typeof bv === 'number' ? av - bv : String(av).localeCompare(String(bv));
      return sort.descending ? -order : order;
    });
  const offset = pageOffset(pageValue, limit, total);
  // Wait for the server's total before repairing an offset past the end.
  const settled = !server || (!remote.loading && !remote.error);
  useEffect(() => {
    if (settled && pageValue !== String(offset)) batch({ [`${name}.page`]: offset ? String(offset) : null });
  }, [settled, pageValue, offset, name, batch]);
  const expired = server && remote.error instanceof ApiError && remote.error.status === 410;
  const visible = server ? (expired ? [] : remote.rows) : sorted.slice(offset, offset + limit);
  const shownOffset = server ? remote.offset : offset;
  // Paging moves from the page asked for, even while it is still loading.
  const navOffset = server ? requested : offset;
  const note = topNNote(topN, columnTitle(columns.find((column) => column.key === topN?.metric) ?? metricColumn(topN?.metric)));
  // Heat map: each numeric column is shaded against its largest shown magnitude.
  const heatMax = new Map<string, number>();
  if (heat)
    for (const column of shown) {
      if (compareOf(column)?.suffix === '_previous' || !compareOf(column)) {
        const values = visible.filter((row) => !row.other).map((row) => cell(row, column));
        const peak = Math.max(0, ...values.filter((v): v is number => typeof v === 'number').map(Math.abs));
        if (peak > 0) heatMax.set(column.key, peak);
      }
    }
  const compareColumns = available.filter((column) => compareOf(column));
  const groups = compareHeaderGroups(shown, columns);
  // First column of each metric group: a divider line runs down from its header.
  const groupStart = new Set((groups ?? []).filter((g) => g.key).map((g) => g.columns[0]!.column.key));
  const startClass = (column: Column) => (groupStart.has(column.key) ? ' report-result-group-start' : '');
  // Dates keep to one line, so the column is never narrower than a date.
  const dateClass = (column: Column) => (DATE_DIMENSIONS.has(column.key) ? ' report-result-date' : '');
  const scrollRef = useRef<HTMLDivElement>(null);
  const edge = useMoreToTheRight(scrollRef, `${shown.length}:${visible.length}:${groups?.length ?? 0}`);
  const isDimension = (column: Column) => sample.some((row) => Object.hasOwn(row.dimensions, column.key));
  const [picked, setPicked] = useState<DrillTarget | null>(null);
  // The Explore column is the older single action; row actions replace it.
  const explore = !rowActions && onDrillDown && dimension;
  /** The drillable dimension a cell shows (its id or its name column), if any. */
  const drillDimension = (row: Row, column: Column) => {
    const key = column.key.replace(/_label$/, '');
    return rowActions?.dimensions.includes(key) && !row.other && row.dimensions[key] ? key : '';
  };
  /** A sortable column header; label is what shows, the button names the full column. */
  const headerCell = (column: Column, label: string, rowSpan?: number) => (
    <th
      key={column.key}
      scope="col"
      rowSpan={rowSpan}
      className={
        ((isDimension(column) ? '' : 'report-result-numeric') + startClass(column) + dateClass(column)).trim() || undefined
      }
      aria-sort={sort?.key === column.key ? (sort.descending ? 'descending' : 'ascending') : 'none'}
    >
      <button
        type="button"
        aria-label={`Sort by ${columnHeading(column)}`}
        onClick={() => {
          update('sort', `${column.key}:${sort?.key === column.key && !sort.descending ? 'desc' : 'asc'}`);
        }}
      >
        {label}
        {sort?.key === column.key ? (sort.descending ? '\u00a0↓' : '\u00a0↑') : '\u00a0↕'}
      </button>
    </th>
  );
  return (
    <section className="report-result-panel" data-collection-mode={server ? 'server-page' : 'frozen-report'}>
      <h3>{title}</h3>
      {note && <p className="report-result-topn">{note}</p>}
      <div className="report-result-controls">
        <input
          className="input"
          type="search"
          aria-label={`Search ${title}`}
          placeholder={`Search ${title}`}
          value={typed.draft}
          onChange={(e) => typed.change(e.target.value)}
        />
        <label className="page-size">
          Rows per page{' '}
          <select
            className="select"
            aria-label={`${title} rows per page`}
            value={limit}
            onChange={(e) => update('size', e.target.value)}
          >
            {[10, 25, 50, 100].map((n) => (
              <option key={n} value={n}>
                {n}
              </option>
            ))}
          </select>
        </label>
        <span>
          {server
            ? search
              ? `${formatNumber(total)} matching of ${formatNumber(server.rowCount)} rows`
              : `${formatNumber(server.rowCount)} rows`
            : filtered.length === rows.length
              ? `${rows.length} rows`
              : `${filtered.length} of ${rows.length} rows`}
        </span>
        <details className="report-result-columns">
          <summary>Columns{hidden.size ? ` (${available.length - shown.length} hidden)` : ''}</summary>
          <fieldset>
            <legend className="sr-only">{title} columns</legend>
            {compareColumns.length > 0 && (
              <button
                type="button"
                onClick={() => {
                  const allHidden = compareColumns.every((c) => hidden.has(c.key));
                  const next = new Set(hidden);
                  for (const c of compareColumns) {
                    if (allHidden) next.delete(c.key);
                    else next.add(c.key);
                  }
                  batch({ [`${name}.hide`]: [...next].join(',') || null });
                }}
              >
                {compareColumns.every((c) => hidden.has(c.key)) ? 'Show comparison columns' : 'Hide comparison columns'}
              </button>
            )}
            {available.map((column) => (
              <label key={column.key} className="row">
                <input
                  type="checkbox"
                  checked={!hidden.has(column.key)}
                  disabled={!hidden.has(column.key) && shown.length === 1}
                  onChange={(e) => setHidden(column.key, !e.target.checked)}
                />
                {columnHeading(column)}
              </label>
            ))}
          </fieldset>
        </details>
        <label className="report-result-heat-toggle">
          <input type="checkbox" checked={!!heat} onChange={(e) => setHeat(e.target.checked ? '1' : '')} /> Heat map
        </label>
        {(search || sortValue) && (
          <button
            type="button"
            aria-label={`Clear ${title} filters and sort`}
            onClick={() => {
              typed.reset();
              batch({ [`${name}.q`]: null, [`${name}.sort`]: null, [`${name}.page`]: null });
            }}
          >
            Clear filters and sort
          </button>
        )}
      </div>
      <div className="report-result-table-wrap" data-more={edge.more || undefined}>
        <div className="report-result-table-frame">
          <div
            ref={scrollRef}
            className="report-result-table-scroll"
            role="region"
            aria-label={`${title} scrollable table`}
            aria-busy={remote.loading || undefined}
            data-loading={remote.loading || undefined}
            tabIndex={0}
          >
            <table className={groups ? 'report-result-grouped' : undefined}>
              <caption>{title}</caption>
              {groups && (
                <>
                  {groups.map((g, i) => (g.key ? <colgroup key={`g${i}`} span={g.columns.length} /> : <col key={`c${i}`} />))}
                  {explore && <col />}
                </>
              )}
              <thead>
                {groups ? (
                  <>
                    <tr>
                      {groups.map((g, i) =>
                        g.key ? (
                          <th key={`g${i}`} scope="colgroup" colSpan={g.columns.length} className="report-result-group">
                            {g.title}
                          </th>
                        ) : (
                          headerCell(g.columns[0]!.column, columnHeading(g.columns[0]!.column), 2)
                        ),
                      )}
                      {explore && (
                        <th scope="col" rowSpan={2}>
                          Explore
                        </th>
                      )}
                    </tr>
                    <tr className="report-result-subhead">
                      {groups.flatMap((g) => (g.key ? g.columns.map((c) => headerCell(c.column, c.label)) : []))}
                    </tr>
                  </>
                ) : (
                  <tr>
                    {shown.map((column) => headerCell(column, columnHeading(column)))}
                    {explore && <th scope="col">Explore</th>}
                  </tr>
                )}
              </thead>
              <tbody>
                {visible.map((row, i) => (
                  <tr key={shownOffset + i} className={row.other ? 'report-result-other' : undefined}>
                    {shown.map((column) => {
                      const value = cell(row, column);
                      if (row.other && Object.hasOwn(row.dimensions, column.key))
                        return (
                          <td key={column.key} className="report-result-other-label">
                            {column === firstDimension ? otherLabel(topN) : ''}
                          </td>
                        );
                      if (typeof value === 'string') {
                        const key = drillDimension(row, column);
                        if (!key)
                          return (
                            <td key={column.key} className={dateClass(column).trim() || undefined}>
                              {value}
                            </td>
                          );
                        const label = row.dimensions[`${key}_label`] || row.dimensions[key] || value;
                        return (
                          <td key={column.key} className={dateClass(column).trim() || undefined}>
                            <button
                              type="button"
                              className="report-row-value"
                              aria-haspopup="dialog"
                              aria-label={`Actions for ${label}`}
                              onClick={() =>
                                setPicked({ table: tableKey, dimension: key, value: row.dimensions[key] ?? '', label })
                              }
                            >
                              {value}
                            </button>
                          </td>
                        );
                      }
                      const approx = value === null ? undefined : row.approx?.[column.key];
                      const comparison = compareOf(column);
                      // Before data began, an earlier 0 is not a real value.
                      if (comparison?.suffix === '_previous' && comparisonUnavailable)
                        return (
                          <td
                            key={column.key}
                            className={`report-result-numeric report-result-compare${startClass(column)}`}
                            title="Comparison unavailable: incomplete coverage"
                          >
                            —
                          </td>
                        );
                      if (comparison && comparison.suffix !== '_previous')
                        return (
                          <CompareCell
                            key={column.key}
                            column={column}
                            value={value}
                            approx={approx}
                            baseUnit={valueUnit(columns.find((c) => c.key === comparison.metric) ?? {})}
                            highlightPercent={highlightPercent}
                            extraClass={startClass(column)}
                          />
                        );
                      const estimate = approx && value !== null ? approxText(value, valueUnit(column), approx) : null;
                      const peak = heatMax.get(column.key);
                      return (
                        <td
                          key={column.key}
                          style={
                            peak && value !== null && !row.other
                              ? ({ '--report-heat': Math.min(1, Math.abs(value) / peak).toFixed(3) } as CSSProperties)
                              : undefined
                          }
                          data-heat={peak && value !== null && !row.other ? '' : undefined}
                          className={`report-result-numeric${estimate ? ' report-result-approx' : ''}${comparison ? ' report-result-compare' : ''}${startClass(column)}`}
                          title={
                            estimate
                              ? estimate.title
                              : value === null
                                ? 'Not recorded'
                                : `Exact value: ${value} ${column.unit}`.trim()
                          }
                        >
                          {estimate ? (
                            <>
                              {estimate.text}
                              <span className="sr-only">. {estimate.title}</span>
                            </>
                          ) : (
                            valueText(value, valueUnit(column))
                          )}
                        </td>
                      );
                    })}
                    {explore && (
                      <td>
                        {!row.other && (
                          <button
                            type="button"
                            aria-label={`Explore ${row.dimensions[`${dimension.key}_label`] || row.dimensions[dimension.key] || 'Unknown'}`}
                            onClick={() => onDrillDown(dimension.key, row.dimensions[dimension.key] ?? '')}
                          >
                            Explore
                          </button>
                        )}
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
        {edge.overflows && (
          <p className="report-result-scroll-hint" aria-hidden="true">
            Scroll for more →
          </p>
        )}
      </div>
      {heat && (
        <p className="report-result-heat-note">
          Heat map: darker cells hold larger values within their column on this page. Every value is also written out.
        </p>
      )}
      {picked && rowActions && <RowActionSheet target={picked} actions={rowActions} onClose={() => setPicked(null)} />}
      {server && !!remote.error && <ServerTableProblem error={remote.error} onRetry={remote.reload} onRunAgain={onRunAgain} />}
      {(server ? server.rowCount === 0 : rows.length === 0) && (
        <p className="report-result-empty">
          {title === 'Report data' ? 'No rows matched this frozen report.' : 'No rows in this section.'}
        </p>
      )}
      {(server
        ? server.rowCount > 0 && !!search && !remote.loading && !remote.error && total === 0
        : rows.length > 0 && filtered.length === 0) && (
        <p className="report-result-empty" role="status">
          No matching snapshot rows. Clear the search to see all frozen rows.
        </p>
      )}
      <div className="report-result-pagination">
        <p aria-live="polite">
          {server ? (
            <>
              {showingText(shownOffset, visible.length, total)}
              {remote.loading && <span className="report-result-loading"> · Loading…</span>}
            </>
          ) : (
            <>
              Showing {visible.length} of {filtered.length} · Rows {filtered.length ? offset + 1 : 0}–{offset + visible.length}
            </>
          )}
        </p>
        <div>
          <button
            type="button"
            aria-label={`Previous ${title} page`}
            disabled={navOffset === 0}
            onClick={() => setOffset(Math.max(0, navOffset - limit))}
          >
            Previous
          </button>
          <button
            type="button"
            aria-label={`Next ${title} page`}
            disabled={server ? navOffset + limit >= total : offset + visible.length >= filtered.length}
            onClick={() => setOffset(navOffset + limit)}
          >
            Next
          </button>
        </div>
      </div>
    </section>
  );
}
/** "Grouped by cost center and model. Each row is one combination." */
export function groupedByText(dimensions: Column[]): string {
  const names = dimensions.map((c) => {
    const title = columnTitle(c);
    // Keep acronyms ("SLA status"); lower-case ordinary words.
    return /^[A-Z][^A-Z]/.test(title) ? title.charAt(0).toLowerCase() + title.slice(1) : title;
  });
  const list = names.length > 1 ? `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}` : (names[0] ?? '');
  return `Grouped by ${list}. Each row is one combination.`;
}
// Measures where a lower value is the worse one (ranked lowest first when worst first).
const LOWER_IS_WORSE = /availability|success/;
// A ranking metric missing from the visible columns still gets a readable name.
function metricColumn(key = ''): Column {
  return { key, label: key.replace(/_nano_?usd$|_usd$/i, '').replaceAll('_', ' '), unit: '' };
}
// Calendar coordinates, not instants: source buckets are dates in the report zone.
function calendarTime(instant: string, timezone: string): number {
  const date = new Date(instant);
  if (!Number.isFinite(date.getTime())) return NaN;
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: timezone,
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hourCycle: 'h23',
  }).formatToParts(date);
  const part = (type: Intl.DateTimeFormatPartTypes) => Number(parts.find((p) => p.type === type)?.value);
  return Date.UTC(
    part('year'),
    part('month') - 1,
    part('day'),
    part('hour'),
    part('minute'),
    part('second'),
    date.getUTCMilliseconds(),
  );
}
// Groupings where one request can count in several groups.
const OVERLAPPING = /^(team|group)$/;
// Measures whose group values add up to the total (not ratios, percentiles or distinct people).
function additive(column: Column): boolean {
  return /^(?:count|tokens|requests|USD|nano_?usd)$/i.test(column.unit) && !/active_users|_rate$|_ratio$|_ms$/.test(column.key);
}
const SPLIT_LAYERS = 6;
// On a phone-width panel thin bar segments are hard to see and to tap: show
// fewer layers and taller bars.
const SPLIT_LAYERS_NARROW = 4;
const NARROW_PANEL = 560;
/** Stacked bars or areas over time for a time grouping plus one other grouping. */
function TimeSplitChart({
  title,
  placement,
  columns,
  metrics,
  rows,
  time,
  split,
  total,
  topN,
  rowsHome,
}: {
  title: string;
  placement: string;
  columns: Column[];
  metrics: Column[];
  rows: Row[];
  time: Column;
  split: Column;
  total?: number;
  topN?: ReportTopN | null;
  rowsHome: string;
}): ReactNode {
  const [metricKey, setMetricKey] = useState('');
  const [view, setView] = useState<'bars' | 'area' | 'table'>('bars');
  const [panelRef, panelWidth] = useElementWidth<HTMLElement>();
  const narrow = panelWidth > 0 && panelWidth < NARROW_PANEL;
  const maxLayers = narrow ? SPLIT_LAYERS_NARROW : SPLIT_LAYERS;
  const metric = metrics.find((c) => c.key === metricKey) ?? metrics[0]!;
  const preview = total !== undefined && total > rows.length;
  const buckets = [...new Set(rows.map((r) => r.dimensions[time.key] ?? '').filter(Boolean))].sort();
  const index = new Map(buckets.map((b, i) => [b, i]));
  const byGroup = new Map<string, { label: string; values: number[]; sum: number; other: boolean }>();
  for (const row of rows) {
    const key = row.other ? '\u0000other' : (row.dimensions[split.key] ?? '');
    const label = row.other ? otherLabel(topN) : row.dimensions[`${split.key}_label`] || row.dimensions[split.key] || 'Unknown';
    const g = byGroup.get(key) ?? { label, values: buckets.map(() => 0), sum: 0, other: !!row.other };
    const v = cell(row, metric);
    const at = index.get(row.dimensions[time.key] ?? '');
    if (typeof v === 'number' && at !== undefined) {
      g.values[at] = (g.values[at] ?? 0) + v;
      g.sum += v;
    }
    byGroup.set(key, g);
  }
  const groups = [...byGroup.entries()].filter(([, g]) => !g.other).sort((a, b) => b[1].sum - a[1].sum);
  const kept = groups.slice(0, maxLayers);
  const restGroups = [...groups.slice(maxLayers), ...[...byGroup.entries()].filter(([, g]) => g.other)];
  const layers = kept.map(([key, g]) => ({ key, label: g.label, values: g.values }));
  if (restGroups.length)
    layers.push({
      key: '\u0000rest',
      label: `Everything else (${restGroups.length})`,
      values: buckets.map((_, i) => restGroups.reduce((sum, [, g]) => sum + (g.values[i] ?? 0), 0)),
    });
  const format = (v: number) => valueText(v, valueUnit(metric));
  const label = `${columnTitle(metric)} per ${time.key} by ${split.label}`;
  return (
    <section ref={panelRef} className={`report-result-panel ${placement}`}>
      <h3>{title}</h3>
      <div className="report-result-controls">
        <label>
          Chart metric{' '}
          <select value={metric.key} onChange={(e) => setMetricKey(e.target.value)}>
            {metrics.map((c) => (
              <option key={c.key} value={c.key}>
                {columnHeading(c)}
              </option>
            ))}
          </select>
        </label>
        <div aria-label={`${title} display`}>
          <button type="button" aria-pressed={view === 'bars'} onClick={() => setView('bars')}>
            Stacked bars
          </button>
          <button type="button" aria-pressed={view === 'area'} onClick={() => setView('area')}>
            Stacked area
          </button>
          <button type="button" aria-pressed={view === 'table'} onClick={() => setView('table')}>
            Table
          </button>
        </div>
      </div>
      <p>
        {label} · {buckets.length} {buckets.length === 1 ? time.key : `${time.key}s`}
        {layers.length > kept.length ? ` · the ${kept.length} largest shown, the rest combined` : ''}
        {preview && ` · first ${formatNumber(rows.length)} of ${formatNumber(total!)} rows`}
      </p>
      {view === 'bars' && (
        <StackedBarChart buckets={buckets} layers={layers} label={label} format={format} height={narrow ? 260 : 200} />
      )}
      {view === 'area' && (
        <AreaChart
          metric="requests"
          label={label}
          format={format}
          height={narrow ? 240 : 180}
          buckets={buckets}
          series={layers.map((l, i) => ({ key: l.key, label: l.label, color: seriesColor(i), values: l.values }))}
        />
      )}
      {view === 'table' && (
        <div className="report-result-table-scroll" role="region" aria-label={`${label} table`} tabIndex={0}>
          <table>
            <caption>{label}</caption>
            <thead>
              <tr>
                <th scope="col">{columnTitle(time)}</th>
                {layers.map((l) => (
                  <th scope="col" key={l.key} className="report-result-numeric">
                    {l.label}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {buckets.map((b, i) => (
                <tr key={b}>
                  <th scope="row">{b}</th>
                  {layers.map((l) => (
                    <td key={l.key} className="report-result-numeric">
                      {format(l.values[i] ?? 0)}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      <details className="report-result-chart-notes">
        <summary>Chart notes</summary>
        <p>
          A missing part means no returned row for that {time.key}, shown as zero height. Exact values are in {rowsHome}.
        </p>
        {columns.some((c) =>
          compareBase(
            c.key,
            columns.map((x) => x.key),
          ),
        ) && <p>Comparison values are in the table, not the chart.</p>}
      </details>
    </section>
  );
}
// Approximate width of one character of the 0.8rem axis text, in px.
const AXIS_CHAR = 7;
/**
 * The date axis under a time chart: the first and last dates, plus weekly
 * ticks that fit between them without touching (at 390 px only a few do).
 */
function DateAxis({ first, last, ticks }: { first: string; last: string; ticks: { key: number; at: number; label: string }[] }) {
  const [ref, width] = useElementWidth<HTMLDivElement>();
  let shown = ticks.filter(({ at }) => at > 14 && at < 84);
  if (width > 0) {
    let clear = first.length * AXIS_CHAR + 12;
    const limit = width - last.length * AXIS_CHAR - 12;
    shown = ticks.filter(({ at, label }) => {
      const centre = (at / 100) * width;
      const half = (label.length * AXIS_CHAR) / 2;
      if (centre - half < clear || centre + half > limit) return false;
      clear = centre + half + 12;
      return true;
    });
  }
  return (
    <div ref={ref} className="report-result-date-axis">
      <span>{first}</span>
      {shown.map(({ key, at, label }) => (
        <span key={key} aria-hidden="true" className="report-result-date-tick" style={{ left: `${at}%` }}>
          {label}
        </span>
      ))}
      <span>{last}</span>
    </div>
  );
}
function SummaryChart({
  name,
  title,
  columns,
  rows,
  start,
  end,
  timezone,
  placement = '',
  total,
  topN,
  rowsHome = 'Complete data',
  tableBelow = false,
  defaultMetric = '',
  worstFirst = false,
}: {
  name: string;
  title: string;
  columns: Column[];
  rows: Row[];
  /** Every row of the table; more than `rows` when only a preview is here. */
  total?: number;
  topN?: ReportTopN | null;
  start: string;
  end: string;
  timezone: string;
  placement?: string;
  /** Where every row can be read, for the chart's notes. */
  rowsHome?: string;
  /** The full table follows on the page: no summary table for several groupings. */
  tableBelow?: boolean;
  /** The metric shown first when present (else the first metric). */
  defaultMetric?: string;
  /** Rank the worst rows first: lowest availability or success rate, else highest value. */
  worstFirst?: boolean;
}) {
  const [metricKey, setMetricKey] = useState('');
  const [view, setView] = useState('chart');
  const [kind, setKind] = useState<'ranked' | 'share'>('ranked');
  const metricKeys = columns.map((c) => c.key);
  // Comparison columns are read in the tables; charts plot the metrics themselves.
  const metrics = columns.filter((c) => rows.some((r) => Object.hasOwn(r.values, c.key)) && !compareBase(c.key, metricKeys));
  const dimensions = columns.filter((c) => !c.key.endsWith('_label') && rows.some((r) => Object.hasOwn(r.dimensions, c.key)));
  const dimension = dimensions.find((c) => /^(day|week|month)$/.test(c.key)) ?? dimensions[0];
  const metric = metrics.find((c) => c.key === (metricKey || defaultMetric)) ?? metrics[0];
  if (!metric || !dimension || !rows.length) return null;
  const ascending = worstFirst && LOWER_IS_WORSE.test(metric.key);
  // A time grouping plus one other grouping that does not overlap: stacked over time.
  const split =
    dimensions.length === 2 && /^(day|week|month)$/.test(dimension.key) ? dimensions.find((c) => c !== dimension) : undefined;
  if (split && !OVERLAPPING.test(split.key) && metrics.some((c) => additive(c))) {
    return (
      <TimeSplitChart
        title={title}
        placement={placement}
        columns={columns}
        metrics={metrics.filter((c) => additive(c))}
        rows={rows}
        time={dimension}
        split={split}
        total={total}
        topN={topN}
        rowsHome={rowsHome}
      />
    );
  }
  // Never collapse grouped ratios or overlapping populations into an unlabeled series.
  if (dimensions.length > 1) {
    if (tableBelow) return null;
    return (
      <section className={`report-result-panel ${placement}`}>
        <h3>{title}</h3>
        <p>{groupedByText(dimensions)}</p>
        <DataPanel name={`${name}.summary`} title={`${title} summary`} columns={columns} rows={rows} />
      </section>
    );
  }
  const measured = rows
    .map((row, i) => {
      const raw = row.dimensions[dimension.key] || 'Unknown';
      const label = row.other ? otherLabel(topN) : row.dimensions[`${dimension.key}_label`] || raw;
      return {
        label: /^[0-9a-f]{8}-[0-9a-f-]{27}$/i.test(label) ? `Unnamed ${dimension.label} ${i + 1}` : label,
        value: cell(row, metric) as number | null,
        approx: row.approx?.[metric.key],
      };
    })
    .sort((a, b) => (a.value === null ? 1 : b.value === null ? -1 : ascending ? a.value - b.value : b.value - a.value));
  const temporal = /^(day|week|month)$/.test(dimension.key);
  // Shares of a total only add up for additive measures over groups that do not overlap.
  const shareable =
    !temporal && additive(metric) && !OVERLAPPING.test(dimension.key) && !(total !== undefined && total > rows.length);
  const share = shareable && kind === 'share';
  const preview = total !== undefined && total > rows.length;
  const bucketStart = new Date(calendarTime(start, timezone));
  bucketStart.setUTCHours(0, 0, 0, 0);
  if (dimension.key === 'week') bucketStart.setUTCDate(bucketStart.getUTCDate() - ((bucketStart.getUTCDay() + 6) % 7));
  if (dimension.key === 'month') bucketStart.setUTCDate(1);
  const axisStart = bucketStart.getTime();
  const axisEnd = calendarTime(end, timezone);
  const observations = rows
    .map((row) => ({
      date: row.dimensions[dimension.key] ?? '',
      value: cell(row, metric) as number | null,
      approx: row.approx?.[metric.key],
    }))
    .sort((a, b) => Date.parse(a.date) - Date.parse(b.date));
  const unplaced = observations.filter(
    (r) => !Number.isFinite(Date.parse(r.date)) || Date.parse(r.date) < axisStart || Date.parse(r.date) >= axisEnd,
  ).length;
  const top = measured.slice(0, 5);
  // The rows past the top five, combined, so the bars account for every row.
  const restRows = measured.slice(5);
  const rest =
    additive(metric) && !OVERLAPPING.test(dimension.key) && restRows.length > 0 && !preview
      ? {
          label: `All other rows (${restRows.length})`,
          value: restRows.reduce((sum, r) => sum + (r.value ?? 0), 0),
          approx: undefined,
        }
      : null;
  const ranked = rest ? [...top, rest] : top;
  const rawMinimum = [...measured, ...(rest ? [rest] : [])].reduce((min, r) => Math.min(min, r.value ?? 0), 0);
  const rawMaximum =
    [...measured, ...(rest ? [rest] : [])].reduce((max, r) => Math.max(max, r.value ?? 0), 0) || (rawMinimum === 0 ? 1 : 0);
  // Round axis bounds to "nice" ticks (0 / 1,000 / 2,000 …); whole units stay whole.
  const wholeCount = temporal && /^(count|tokens|requests)$/.test(metric.unit);
  const step = temporal ? niceStep(rawMaximum - rawMinimum, wholeCount) : 0;
  const minimum = temporal ? Math.floor(rawMinimum / step) * step : rawMinimum;
  const maximum = temporal ? Math.max(Math.ceil(rawMaximum / step) * step, minimum + step) : rawMaximum;
  const ticks = temporal ? Array.from({ length: Math.round((maximum - minimum) / step) + 1 }, (_, i) => maximum - i * step) : [];
  const range = maximum - minimum;
  const yPosition = (value: number) => 15 + ((maximum - value) / range) * 170;
  const baseline = yPosition(0);
  const hasUnknown = measured.some((r) => r.value === null);
  return (
    <section className={`report-result-panel ${placement}`}>
      <h3>{title}</h3>
      <div className="report-result-controls">
        <label>
          Chart metric{' '}
          <select value={metric.key} onChange={(e) => setMetricKey(e.target.value)}>
            {metrics.map((c) => (
              <option key={c.key} value={c.key}>
                {columnHeading(c)}
              </option>
            ))}
          </select>
        </label>
        <div aria-label={`${title} display`}>
          <button
            type="button"
            aria-pressed={view === 'chart' && (temporal || !share)}
            onClick={() => (setView('chart'), setKind('ranked'))}
          >
            {temporal ? 'Chart' : 'Ranked bars'}
          </button>
          {shareable && (
            <button type="button" aria-pressed={view === 'chart' && share} onClick={() => (setView('chart'), setKind('share'))}>
              Share of total
            </button>
          )}
          <button type="button" aria-pressed={view === 'table'} onClick={() => setView('table')}>
            Table
          </button>
        </div>
      </div>
      {temporal ? (
        <p>
          {columnTitle(metric)} per {dimension.key} · {observations.length}{' '}
          {observations.length === 1 ? dimension.key : `${dimension.key}s`}
          {preview && ` · first ${formatNumber(rows.length)} of ${formatNumber(total!)} rows; every row is in ${rowsHome}.`}
        </p>
      ) : preview ? (
        <p>
          {ascending ? 'Lowest' : 'Top'} {top.length} of the first {formatNumber(rows.length)} rows by{' '}
          {columnTitle(metric).toLowerCase()} · {formatNumber(total!)} rows in {rowsHome}.
        </p>
      ) : (
        <p>
          {ascending ? 'Lowest' : 'Top'} {top.length} of {rows.length} by {columnTitle(metric).toLowerCase()} · every row is in{' '}
          {rowsHome}.
        </p>
      )}
      {temporal && view === 'chart' && (
        <div className="report-result-trend">
          <div className="report-result-axis">
            {ticks.map((tick) => (
              <span key={tick}>{valueText(tick, valueUnit(metric))}</span>
            ))}
          </div>
          <svg
            role="img"
            aria-label={`${metric.label} by ${dimension.label} — entire period`}
            data-start={start}
            data-end={end}
            width="100%"
            height="200"
          >
            <line x1="0" x2="100%" y1={baseline} y2={baseline} stroke="currentColor" opacity=".3" />
            {ticks.map((tick) => (
              <line key={tick} x1="0" x2="100%" y1={yPosition(tick)} y2={yPosition(tick)} className="report-result-gridline" />
            ))}
            {observations.map((r, i) => {
              const date = Date.parse(r.date);
              if (!Number.isFinite(date) || axisEnd <= axisStart || date < axisStart || date >= axisEnd) return null;
              const x = `${2 + ((date - axisStart) / (axisEnd - axisStart)) * 96}%`;
              const y = yPosition(r.value ?? 0);
              return (
                <g key={i}>
                  <title>
                    {r.date}: {r.value ?? 'Unknown'} {metric.unit}
                  </title>
                  {r.value !== null && (
                    <>
                      <line x1={x} x2={x} y1={baseline} y2={y} stroke="currentColor" strokeWidth="3" />
                      <circle data-observation cx={x} cy={y} r="4" fill="currentColor" />
                    </>
                  )}
                </g>
              );
            })}
          </svg>
          {unplaced > 0 && (
            <p>
              {unplaced} {unplaced === 1 ? 'row cannot' : 'rows cannot'} be placed on the date axis; inspect {rowsHome}.
            </p>
          )}
          <DateAxis
            first={bucketStart.toLocaleDateString('en-US', { month: 'short', day: 'numeric', year: 'numeric', timeZone: 'UTC' })}
            last={new Date(end).toLocaleDateString('en-US', {
              month: 'short',
              day: 'numeric',
              year: 'numeric',
              timeZone: timezone,
            })}
            ticks={
              dimension.key === 'day'
                ? Array.from(
                    { length: Math.floor((axisEnd - axisStart) / (7 * 864e5)) },
                    (_, i) => axisStart + (i + 1) * 7 * 864e5,
                  ).map((tick) => ({
                    key: tick,
                    at: 2 + ((tick - axisStart) / (axisEnd - axisStart)) * 96,
                    label: new Date(tick).toLocaleDateString('en-US', { month: 'short', day: 'numeric', timeZone: 'UTC' }),
                  }))
                : []
            }
          />
        </div>
      )}
      {share && view === 'chart' ? (
        <ShareBar
          label={`${columnTitle(metric)} by ${dimension.label}, share of the total`}
          parts={measured.map((r, i) => ({ key: `${i}`, label: r.label, value: r.value ?? 0 }))}
          format={(v) => valueText(v, valueUnit(metric))}
        />
      ) : !temporal && view === 'chart' ? (
        <div role="img" aria-label={`${metric.label} by ${dimension.label} — all rows ranked`} className="report-result-bars">
          {ranked.map((r, i) => (
            <div key={i} title={`${r.label}: ${shownValue(r.value, valueUnit(metric), r.approx).title}`}>
              <div className="report-result-bar-label">
                <span>{r.label}</span>
                <strong>{shownValue(r.value, valueUnit(metric), r.approx).text}</strong>
              </div>
              <div className="report-result-track">
                {r.value !== null && (
                  <span
                    style={{
                      width: `${(Math.abs(r.value ?? 0) / range) * 100}%`,
                      marginLeft: `${((Math.min(0, r.value ?? 0) - minimum) / range) * 100}%`,
                    }}
                  />
                )}
              </div>
            </div>
          ))}
        </div>
      ) : view === 'table' ? (
        <div className="report-result-table-scroll">
          <table>
            <caption>{title} summary</caption>
            <thead>
              <tr>
                <th>{dimension.label}</th>
                <th>{metric.label}</th>
              </tr>
            </thead>
            <tbody>
              {(temporal
                ? observations.map((r) => ({ label: r.date, value: r.value, approx: r.approx }))
                : share
                  ? measured
                  : ranked
              ).map((r, i) => {
                const shown = shownValue(r.value, valueUnit(metric), r.approx);
                return (
                  <tr key={i}>
                    <td>{r.label}</td>
                    <td title={shown.title}>{shown.text}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : null}
      {(temporal || hasUnknown || minimum < 0) && (
        <details className="report-result-chart-notes">
          <summary>Chart notes</summary>
          {temporal && (
            <p>Gaps mean no returned row, not zero. The first and last buckets may be partial. Exact values are in {rowsHome}.</p>
          )}
          {hasUnknown && <p>Unknown measurements are unplotted; zero is a known measurement.</p>}
          {minimum < 0 && <p>{temporal ? 'Negative values extend below zero.' : 'Negative values extend left of zero.'}</p>}
        </details>
      )}
    </section>
  );
}
function readableInstant(instant: string, timezone: string): string {
  const date = new Date(instant);
  if (!Number.isFinite(date.getTime())) return instant;
  return date.toLocaleString('en-US', {
    month: 'short',
    day: 'numeric',
    year: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    timeZone: timezone || 'UTC',
    timeZoneName: 'short',
  });
}
/** "Nov 24, 15:25 UTC" in the report timezone; the year only when it is not this year. */
export function dataThroughText(instant: string, timezone: string): string {
  const date = new Date(instant);
  if (!Number.isFinite(date.getTime())) return '';
  const zone = timezone || 'UTC';
  const year = (d: Date) => new Intl.DateTimeFormat('en-US', { year: 'numeric', timeZone: zone }).format(d);
  return date.toLocaleString('en-US', {
    month: 'short',
    day: 'numeric',
    ...(year(date) !== year(new Date()) ? { year: 'numeric' } : {}),
    hour: '2-digit',
    minute: '2-digit',
    hourCycle: 'h23',
    timeZone: zone,
    timeZoneName: 'short',
  });
}
const count = (n: number, one: string, many: string) => `${formatNumber(n)} ${n === 1 ? one : many}`;
/** Plain-language sentences about where the figures came from. */
export function planSentences(plan: ReportPlan, estimated: boolean): string[] {
  const out: string[] = [];
  const periods = [...(plan.periods ?? [])].sort((a, b) => Number(a.period === 'previous') - Number(b.period === 'previous'));
  for (const p of periods) {
    const prefix = p.period === 'previous' ? 'Previous period: ' : periods.length > 1 ? 'This period: ' : '';
    let sentence: string;
    if (plan.engine === 'raw' || p.cube_hours <= 0) {
      sentence =
        p.raw_rows > 0 ? `read ${count(p.raw_rows, 'request', 'requests')} one by one` : 'no matching requests were found';
    } else {
      const sources = [`hourly summaries for ${count(p.cube_hours, 'hour', 'hours')}`];
      if (p.raw_rows > 0) sources.push(count(p.raw_rows, 'individual request', 'individual requests'));
      sentence = `read from ${sources.join(' and ')}`;
    }
    out.push(`${prefix}${prefix ? sentence : sentence.charAt(0).toUpperCase() + sentence.slice(1)}.`);
  }
  if (plan.engine === 'raw' && plan.fallback) {
    out.push(
      /exact/i.test(plan.fallback)
        ? 'Every request was read because exact percentiles were chosen.'
        : 'Every request was read because hourly summaries do not cover this period yet.',
    );
  }
  if (estimated) {
    out.push(
      'Percentiles such as median latency are estimated from the summaries. Estimates are marked ≈ and come with their likely range.',
    );
  } else if (plan.precision === 'exact') {
    out.push('Percentiles are exact.');
  }
  return out;
}
/** Save / reset this person's view (hidden columns, sort, search) of a saved report's tables. */
function SavedViewControls({ reportID, runID, panels }: { reportID: string; runID: string; panels: ViewPanel[] }): ReactNode {
  const client = useQueryClient();
  const [params] = useSearchParams();
  const batch = useUrlStateBatch();
  const [status, setStatus] = useState('');
  const path = `/api/v1/reports/${encodeURIComponent(reportID)}/view`;
  const view = useQuery({
    queryKey: ['reports', 'view', reportID],
    queryFn: () => api.get<{ view: ReportView | null }>(path),
    retry: false,
  });
  // A saved view fills the address once per opened result, unless the
  // address (a shared link, a reload) already says how to show the tables.
  const applied = useRef('');
  useEffect(() => {
    if (!view.data || applied.current === runID) return;
    applied.current = runID;
    if (view.data.view && !hasViewParams(params, panels)) batch(viewParams(view.data.view, panels));
  }, [view.data, runID, params, panels, batch]);
  const save = useMutation({
    mutationFn: () => api.put<{ view: ReportView | null }>(path, { view: viewFromParams(params, panels) }),
    onSuccess: (data) => {
      client.setQueryData(['reports', 'view', reportID], data);
      setStatus(data.view ? 'View saved. It opens this way next time.' : 'Nothing to save: the view is the standard one.');
    },
    onError: () => setStatus(''),
  });
  const reset = useMutation({
    mutationFn: () => api.del(path),
    onSuccess: () => {
      client.setQueryData(['reports', 'view', reportID], { view: null });
      batch(viewParams(null, panels));
      setStatus('View reset to the standard columns and order.');
    },
    onError: () => setStatus(''),
  });
  const error = save.error ?? reset.error;
  // No access to the saved report (or it is gone): no view to keep.
  if (view.error) return null;
  return (
    <div className="report-result-view-controls">
      <button type="button" className="btn btn-ghost" disabled={save.isPending} onClick={() => save.mutate()}>
        Save view
      </button>
      <button
        type="button"
        className="btn btn-ghost"
        disabled={reset.isPending || (!view.data?.view && !hasViewParams(params, panels))}
        onClick={() => reset.mutate()}
      >
        Reset view
      </button>
      <p role="status" className="report-result-view-status">
        {error ? 'The view could not be saved. Try again.' : status}
      </p>
    </div>
  );
}
/** The grouping keys of a section's rows (display-name companions aside). */
function rowDimensions(columns: Column[], rows: Row[]): string[] {
  return columns
    .filter((c) => !/_(label|name)$/.test(c.key) && rows.some((r) => Object.hasOwn(r.dimensions, c.key)))
    .map((c) => c.key);
}
/**
 * A table grouped by exactly two things offers Table | Pivot. The pivot is
 * built by the server from every stored row; the definition's saved pivot
 * makes it the first view.
 */
function PivotSwitch({
  name,
  title,
  runID,
  tableKey,
  enabled,
  spec,
  fips,
  rowActions,
  children,
}: {
  name: string;
  title: string;
  runID: string;
  tableKey: string;
  enabled: boolean;
  spec?: PivotSpec;
  fips?: boolean;
  rowActions?: RowActions;
  children: ReactNode;
}): ReactNode {
  const [view, setView] = useUrlState<'table' | 'pivot'>(`${name}.view`, spec ? 'pivot' : 'table');
  if (!enabled) return children;
  return (
    <>
      <ViewToggle title={title} view={view} onChange={setView} />
      {view === 'pivot' ? (
        <PivotPanel
          name={name}
          runID={runID}
          tableKey={tableKey}
          title={title}
          spec={spec}
          fips={fips}
          format={valueText}
          rowActions={rowActions}
        />
      ) : (
        children
      )}
    </>
  );
}
export function ReportResultView({
  result: input,
  runID,
  reportID,
  onDrillDown,
  drillableDimensions,
  rowActions,
  onRunAgain,
}: {
  result: ReportResult | PagedResult;
  runID: string;
  /** The saved report this run belongs to: its view can be saved. */
  reportID?: string;
  onDrillDown?: (dimension: string, value: string) => void;
  drillableDimensions?: string[];
  /** Row values open drill-down and request actions instead of the Explore column. */
  rowActions?: RowActions;
  /** Starts a new run of the same report, for a result that was removed. */
  onRunAgain?: () => void;
}): ReactNode {
  const localOnly = useLocalOnly();
  // The Janus FIPS edition does not include PDF export (the PDF library needs
  // SHA-1, MD5 and RC4); the server refuses it, so the menu does not offer it.
  const fipsEdition = useFIPSEdition();
  const result = input as PagedResult;
  // Defense in depth for old frozen runs. Server downloads enforce their own policy.
  const hidden = (text: string) =>
    /prompt|user[_ -]?agent|\bip[_ -]?address\b/i.test(text) ||
    (localOnly &&
      (isCostMetric(text) ||
        /budget|scenario|billing|currency|revenue|charge|amount|\b(?:eur|gbp|jpy|dollars?|cents?)\b|[$€£¥]/i.test(text)));
  const safeColumns = (columns: Column[]) => columns.filter((column) => !hidden(`${column.key} ${column.label} ${column.unit}`));
  const columns = safeColumns(result.columns);
  const warnings = [...new Set(readerNotices(result))].map((warning) =>
    hidden(warning) ? 'A report warning was withheld under the current visibility policy.' : warning,
  );
  const costNote =
    !localOnly && columns.some((c) => /^(?:nano_?usd|USD)$/i.test(c.unit))
      ? 'Recorded amounts do not establish complete pricing coverage. Zero recorded cost is not a claim of free usage; unknown measurements are not zero.'
      : '';
  // The cost caveat is only shown when no engine notice already covers pricing confidence.
  const notices =
    costNote && !warnings.some((w) => /pricing confidence|recorded zero/i.test(w)) ? [costNote, ...warnings] : warnings;
  // Keys come from every section, before any is withheld, so they match the server's.
  const keys = tableKeys(result.sections);
  const sections = result.sections
    .map((section, i) => ({ ...section, key: keys[i] ?? section.id }))
    .filter((section) => !hidden(`${section.id} ${section.title}`))
    .map((section) => ({
      ...section,
      columns: safeColumns(section.columns),
      notes: section.notes.filter((note) => !hidden(note)),
    }));
  const executive = sections.find((s) => s.id === 'executive' && s.rows.length === 1);
  const kpiValues = { ...(executive?.rows[0]?.values ?? {}), ...result.totals };
  const kpiApprox: Record<string, ReportApprox> = { ...(executive?.rows[0]?.approx ?? {}), ...(result.totals_approx ?? {}) };
  const estimated =
    Object.keys(kpiApprox).length > 0 ||
    [...result.rows, ...sections.flatMap((section) => section.rows)].some((row) => Object.keys(row.approx ?? {}).length > 0);
  const dataThrough = result.data_as_of ? dataThroughText(result.data_as_of, result.definition.timezone) : '';
  const plan = result.plan ? planSentences(result.plan, estimated) : [];
  const metrics = [
    ...columns.filter((column) => Object.hasOwn(result.totals, column.key)),
    ...(executive?.columns.filter((c) => !columns.some((column) => column.key === c.key) && Object.hasOwn(kpiValues, c.key)) ??
      []),
  ];
  const primaryKeys = ['requests', metrics.find((c) => /^(?:nano_?usd|USD)$/i.test(c.unit))?.key, 'success_rate', 'active_users'];
  const primaryMetrics = executive ? primaryKeys.flatMap((key) => metrics.filter((c) => c.key === key)) : metrics;
  const secondaryMetrics = metrics.filter((c) => !primaryMetrics.includes(c));
  // A paged result holds a preview of large tables; the server serves their pages.
  const serverTable = (key: string, table: { paged?: boolean; row_count?: number; rows: Row[] }): ServerTable | undefined =>
    result.paged && table.paged
      ? { runID, tableKey: key, rowCount: Math.max(table.row_count ?? 0, table.rows.length) }
      : undefined;
  const rowCount = (table: { row_count?: number; rows: Row[] }) => Math.max(table.row_count ?? 0, table.rows.length);
  const highlightPercent = result.comparison?.highlight_percent ?? result.definition.compare_highlight_percent ?? 0;
  // The same test the overview cards use for "Comparison unavailable: incomplete coverage".
  const comparisonUnavailable = !!result.definition.compare && result.comparison_reliable === false;
  // Rates are marked by points, so the note says so when a table compares one.
  const comparesRate = [columns, ...sections.map((s) => s.columns)].some((cols) =>
    cols.some((c) => compareBase(c.key)?.suffix === '_change' && isRateUnit(c.unit)),
  );
  const panels: ViewPanel[] = [
    { tableKey: 'main', name: panelName(runID, 'data') },
    ...sections.map((section) => ({ tableKey: section.key, name: panelName(runID, 'section', section.key) })),
  ];
  // Provider SLA: the main chart ranks providers by availability from the SLA
  // table (worst first) rather than by request count.
  const slaSection =
    result.definition.template === 'provider_sla'
      ? sections.find((s) => s.id === 'provider_sla' && s.rows.length > 0)
      : undefined;
  // Spend forecast: one daily spend chart (with spend to date) replaces the
  // main cost-per-day chart it would otherwise repeat.
  const forecastDaily = localOnly
    ? undefined
    : sections.find((s) => s.id === 'forecast_daily' && s.rows.length > 0 && s.columns.some((c) => c.key === 'cost_usd'));
  const forecastBudgets = sections.find((s) => s.id === 'forecast_budgets');
  const mainRepeatsForecast =
    !!forecastDaily && result.definition.dimensions.length === 1 && result.definition.dimensions[0] === 'day';
  const grouped = sections.filter(
    (s) =>
      s !== slaSection &&
      s !== forecastDaily &&
      s.rows.length > 0 &&
      s.columns.some((c) => s.rows.some((r) => Object.hasOwn(r.dimensions, c.key))),
  );
  return (
    <article className="report-result">
      <header className="report-result-header">
        <div>
          <p>
            Report snapshot · <span>Version {result.version}</span>
          </p>
          <h2>{hidden(result.definition.name) ? 'Frozen report' : result.definition.name}</h2>
        </div>
        {reportID && <SavedViewControls reportID={reportID} runID={runID} panels={panels} />}
        <details className="report-result-export">
          <summary>Download</summary>
          <section aria-label="Downloads" className="report-result-export-panel">
            <ReportExports
              runID={runID}
              fips={fipsEdition}
              dataThrough={dataThrough}
              dataAsOf={result.data_as_of}
              timezone={result.definition.timezone}
              onRunAgain={onRunAgain}
            />
          </section>
        </details>
      </header>
      <p className="report-result-audience">
        {result.definition.scope === 'organization'
          ? 'Organization scope'
          : result.definition.scope === 'team'
            ? 'Team scope'
            : 'Self scope'}{' '}
        · {periodLabel(result.start, result.end, result.definition.timezone)} · {result.definition.timezone || 'UTC'}
      </p>
      {result.comparison && (
        <p className="report-result-audience report-result-comparison">
          Compared with {periodLabel(result.comparison.start, result.comparison.end, result.definition.timezone)} (
          {compareToLabel(result.comparison.compare_to)}).
          {highlightPercent > 0 &&
            ` Changes of ${highlightPercent}% or more${comparesRate ? ` (${highlightPercent} points for rates)` : ''} are marked ▲ up or ▼ down in the tables.`}
        </p>
      )}
      {(dataThrough || plan.length > 0) && (
        <div className="report-result-basis">
          {dataThrough && (
            <p className="report-result-asof">
              Data through <time dateTime={result.data_as_of ?? undefined}>{dataThrough}</time>
            </p>
          )}
          {plan.length > 0 && (
            <details className="report-result-plan">
              <summary>How this was calculated</summary>
              {plan.map((sentence, i) => (
                <p key={i}>{sentence}</p>
              ))}
            </details>
          )}
        </div>
      )}
      <section aria-label="Overview" className="report-result-metrics">
        {primaryMetrics.map((column: Column) => (
          <div className="report-result-card" key={column.key}>
            <h3>{columnHeading(column)}</h3>
            {(() => {
              const approx = kpiApprox[column.key];
              const shown = shownValue(kpiValues[column.key], valueUnit(column), approx);
              return (
                <>
                  <strong title={shown.title}>{shown.text}</strong>
                  {approx && shown.text.startsWith('≈') && <p className="report-result-range">{shown.title}</p>}
                </>
              );
            })()}
            {result.definition.compare &&
              (() => {
                if (comparisonUnavailable)
                  return <p className="report-result-change">Comparison unavailable: incomplete coverage</p>;
                // Executive-only KPIs (errors, success rate) have no column total;
                // compare the value the card shows.
                const c = change(
                  column.key,
                  kpiValues[column.key],
                  result.previous_totals?.[column.key],
                  valueUnit(column),
                  result.previous_totals_approx?.[column.key],
                );
                return (
                  <p className="report-result-change" data-tone={c.tone}>
                    {c.arrow && <span aria-hidden="true">{c.arrow} </span>}
                    {c.text}
                  </p>
                );
              })()}
          </div>
        ))}
      </section>
      {!localOnly && <FinanceSummary result={{ ...result, sections }} />}
      <SLASummary result={{ ...result, sections }} />
      {notices.length === 1 && (
        <p className="report-result-warnings report-result-notice" role="note">
          {notices[0]}
        </p>
      )}
      {notices.length > 1 && (
        <details className="report-result-warnings">
          <summary>{notices.length} notices about data coverage</summary>
          <ul>
            {notices.map((warning, i) => (
              <li key={i}>{warning}</li>
            ))}
          </ul>
        </details>
      )}
      <div className="report-result-visuals">
        {slaSection ? (
          <SummaryChart
            key={runID}
            name={panelName(runID, 'data')}
            title="Report chart"
            placement="report-result-primary"
            rowsHome={`the ${slaSection.title} table`}
            tableBelow
            columns={slaSection.columns.filter((c) => c.key !== 'sla_status' && !c.key.endsWith('_breach'))}
            rows={slaSection.rows}
            total={rowCount(slaSection)}
            topN={slaSection.top_n}
            start={result.start}
            end={result.end}
            timezone={result.definition.timezone}
            defaultMetric="availability"
            worstFirst
          />
        ) : (
          !mainRepeatsForecast && (
            <SummaryChart
              key={runID}
              name={panelName(runID, 'data')}
              title="Report chart"
              placement="report-result-primary"
              rowsHome="the Report data table"
              tableBelow
              columns={columns}
              rows={result.rows}
              total={rowCount(result)}
              topN={result.rows_top_n}
              start={result.start}
              end={result.end}
              timezone={result.definition.timezone}
              // Chargeback is about money: rank cost centers by spend.
              defaultMetric={result.definition.template === 'chargeback' ? 'cost_usd' : ''}
            />
          )
        )}
        {forecastDaily && (
          <ForecastSpendChart
            key={`${runID}-${forecastDaily.id}`}
            title={forecastDaily.title}
            placement={mainRepeatsForecast ? 'report-result-primary' : ''}
            rows={forecastDaily.rows}
            budgets={forecastBudgets?.rows ?? []}
          />
        )}
        {grouped
          .sort((a, b) => Number(/model/i.test(b.id)) - Number(/model/i.test(a.id)))
          .map((s) => (
            <SummaryChart
              key={`${runID}-${s.id}`}
              name={panelName(runID, 'section', s.id)}
              title={s.title}
              placement={/user/i.test(s.id) ? 'report-result-users' : /model/i.test(s.id) ? 'report-result-models' : ''}
              columns={s.columns}
              rows={s.rows}
              total={rowCount(s)}
              topN={s.top_n}
              start={result.start}
              end={result.end}
              timezone={result.definition.timezone}
            />
          ))}
      </div>
      {/* The full table sits in view: its row values open drill-down and the
          Table | Pivot switch is where people read the data. */}
      <div className="report-result-data">
        <PivotSwitch
          key={`${runID}-pivot`}
          name={panelName(runID, 'data')}
          title="Report data"
          runID={runID}
          tableKey="main"
          enabled={result.definition.dimensions.length === 2 && rowCount(result) > 0}
          spec={result.definition.pivot?.main}
          fips={fipsEdition}
          rowActions={rowActions}
        >
          <DataPanel
            key={runID}
            name={panelName(runID, 'data')}
            title="Report data"
            columns={columns}
            rows={result.rows}
            onDrillDown={onDrillDown}
            rowActions={rowActions}
            tableKey="main"
            server={serverTable('main', { ...result, paged: (result.row_count ?? 0) > result.rows.length })}
            topN={result.rows_top_n}
            onRunAgain={onRunAgain}
            highlightPercent={highlightPercent}
            comparisonUnavailable={comparisonUnavailable}
          />
        </PivotSwitch>
      </div>
      <details className="report-result-complete">
        <summary>Complete data and provenance</summary>
        <dl className="report-result-provenance">
          <div>
            <dt>Period</dt>
            <dd title={`${result.start} — ${result.end} (end exclusive)`}>
              {periodLabel(result.start, result.end, result.definition.timezone)}
            </dd>
          </div>
          <div>
            <dt>Timezone</dt>
            <dd>{result.definition.timezone}</dd>
          </div>
          <div>
            <dt>Generated at</dt>
            <dd>
              <time dateTime={result.generated_at}>{readableInstant(result.generated_at, result.definition.timezone)}</time>
            </dd>
          </div>
          <div>
            <dt>Data cutoff</dt>
            <dd>
              <time dateTime={result.data_cutoff}>{readableInstant(result.data_cutoff, result.definition.timezone)}</time>
            </dd>
          </div>
          {dataThrough && (
            <div>
              <dt>Data through</dt>
              <dd>
                <time dateTime={result.data_as_of ?? undefined}>{dataThrough}</time>
              </dd>
            </div>
          )}
          <div>
            <dt>Source coverage</dt>
            <dd>{formatNumber(result.source_rows)} source rows</dd>
          </div>
        </dl>
        {secondaryMetrics.length > 0 && (
          <DataPanel
            name={panelName(runID, 'totals')}
            title="Additional totals"
            columns={secondaryMetrics}
            rows={[{ dimensions: {}, values: kpiValues, approx: kpiApprox }]}
          />
        )}
        {sections.map((section, i) => (
          <div key={`${runID}-${section.id}-${i}`} className="report-result-section">
            <PivotSwitch
              name={panelName(runID, 'section', section.key)}
              title={section.title}
              runID={runID}
              tableKey={section.key}
              enabled={rowDimensions(section.columns, section.rows).length === 2}
              spec={result.definition.pivot?.[section.key]}
              fips={fipsEdition}
              rowActions={rowActions}
            >
              <DataPanel
                name={panelName(runID, 'section', section.key)}
                title={section.title}
                columns={section.columns}
                rows={section.rows}
                server={serverTable(section.key, section)}
                rowActions={rowActions}
                tableKey={section.key}
                topN={section.top_n}
                onRunAgain={onRunAgain}
                highlightPercent={highlightPercent}
                comparisonUnavailable={comparisonUnavailable}
                onDrillDown={
                  section.columns.some((c) => (drillableDimensions ?? result.definition.dimensions).includes(c.key))
                    ? onDrillDown
                    : undefined
                }
              />
            </PivotSwitch>
            <ul>
              {section.notes.map((note, j) => (
                <li key={j}>{note}</li>
              ))}
            </ul>
          </div>
        ))}
        <section className="report-result-methodology">
          <h3>Methodology</h3>
          <p>
            This is a frozen result, not a live query. Generation time and data cutoff above remain unchanged when searching,
            sorting, paging or changing charts. Exports download the complete frozen run, not the visible page.
          </p>
          <p>
            Totals and prior-period comparisons are supplied by the report engine. Group rows may overlap: never add their values
            to reconstruct deduplicated totals. Unknown values mean unavailable measurements, not zero. Ratios are supplied
            measurements, not recomputed from displayed groups.
          </p>
          <p>
            Teams are grouped by{' '}
            {result.definition.group_mode === 'current' ? 'current membership' : 'membership at the time of each request'}. Scope:{' '}
            {result.definition.scope}. Template:{' '}
            {hidden(result.definition.template) ? 'Restricted' : result.definition.template.replaceAll('_', ' ')}.
          </p>
        </section>
      </details>
    </article>
  );
}
