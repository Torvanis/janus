import { useCallback, useEffect, useId, useMemo, useRef, useState, type ReactNode } from 'react';
import type { Breakdown, TimePoint } from '../lib/types';
import { formatNumber, formatUSDSummary, usdSummary } from '../lib/format';
import { sortCollection } from '../lib/collections';
import { BreakdownDetails } from './BreakdownDetails';

const SERIES_VARS = [
  'var(--janus-chart-1)',
  'var(--janus-chart-2)',
  'var(--janus-chart-3)',
  'var(--janus-chart-4)',
  'var(--janus-chart-5)',
  'var(--janus-chart-6)',
  'var(--janus-chart-7)',
  'var(--janus-chart-8)',
];

// Dash patterns pair with color so a series is still distinguishable when hue
// alone is not perceivable.
const DASH_PATTERNS = ['0', '0', '5 3', '2 3', '8 3', '5 3 1 3', '1 3', '10 4'];

// Defaults for stacked layers: every consecutive layer gets a DISTINCT pattern
// ('0' = solid) so hue is never the sole encoding between adjacent layers.
const STACK_DASH_PATTERNS = ['0', '5 3', '2 3', '8 3', '5 3 1 3', '1 3', '10 4', '3 2'];

export function seriesColor(index: number): string {
  return SERIES_VARS[index % SERIES_VARS.length]!;
}

/** Default stroke-dash pattern for stacked layer `index` ('0' means solid). */
export function seriesDash(index: number): string {
  return STACK_DASH_PATTERNS[index % STACK_DASH_PATTERNS.length]!;
}

/**
 * One sub-series layer of a stacked AreaChart, ordered bottom-up in the array
 * passed to the chart: the first entry is drawn at the baseline, each later
 * entry stacks on top, and the top boundary equals the sum of all layers.
 */
export interface AreaSeries {
  /** Stable identifier for the layer (React key). */
  key: string;
  /** Legend label, e.g. t('explore.tokensIn'). */
  label: string;
  /** Layer color — pass a chart palette token via seriesColor(i), never raw hex. */
  color: string;
  /**
   * Optional stroke-dasharray for the layer boundary ("5 3" or "5,3"). When
   * omitted the layer gets a distinct default from seriesDash(i) so color is
   * never the only thing telling two layers apart.
   */
  dash?: string;
  /** Y-values, one per x bucket; all layers must share the same length. */
  values: number[];
}

// Accepts "5,3" (CSS-ish) as well as "5 3" (SVG); SVG wants space separation.
function normalizeDash(dash: string): string {
  return dash.replace(/,/g, ' ').replace(/\s+/g, ' ').trim();
}

function isStackedSeries(series: readonly TimePoint[] | readonly AreaSeries[]): series is AreaSeries[] {
  const first = series[0];
  return first !== undefined && 'values' in first;
}

// 'cost' stays a valid metric for flag-off deployments; pages exclude it from
// their metric pickers in local-only mode (useLocalOnly), so these components
// are never asked to chart cost there.
export type MetricKey = 'requests' | 'tokens' | 'tokens_out' | 'cost';

const METRIC_LABEL: Record<MetricKey, string> = {
  requests: 'Requests',
  tokens: 'Tokens',
  tokens_out: 'Tokens out',
  cost: 'Spend',
};

function metricValue(point: TimePoint, metric: MetricKey): number {
  switch (metric) {
    case 'requests':
      return point.totals.request_count;
    case 'tokens':
      return point.totals.tokens_in + point.totals.tokens_out;
    case 'tokens_out':
      return point.totals.tokens_out;
    case 'cost':
      return point.totals.cost_nanousd;
  }
}

/** Value of one breakdown row under a metric — shared by BarList and DonutChart. */
export function breakdownValue(row: Breakdown, metric: MetricKey): number {
  switch (metric) {
    case 'requests':
      return row.totals.request_count;
    case 'tokens':
      return row.totals.tokens_in + row.totals.tokens_out;
    case 'tokens_out':
      return row.totals.tokens_out;
    case 'cost':
      return row.totals.cost_nanousd;
  }
}

/** Chart figures are summaries: cost under one cent reads "<$0.01". */
export function formatMetric(value: number, metric: MetricKey): string {
  return metric === 'cost' ? formatUSDSummary(value, { compact: true }) : formatNumber(value, { compact: true });
}

/** Hover title with the exact cost when formatMetric rounded it. */
export function metricTitle(value: number, metric: MetricKey): string | undefined {
  return metric === 'cost' ? usdSummary(value, { compact: true }).title : undefined;
}

/**
 * Nice round axis maximum at or above `value`, so gridlines land on numbers a
 * human would choose (10, 25, 50, 100, 250…) instead of the raw peak.
 */
export function niceAxisMax(value: number): number {
  if (!Number.isFinite(value) || value <= 0) return 1;
  const magnitude = Math.pow(10, Math.floor(Math.log10(value)));
  const normalized = value / magnitude;
  const step = normalized <= 1 ? 1 : normalized <= 2 ? 2 : normalized <= 2.5 ? 2.5 : normalized <= 5 ? 5 : 10;
  return step * magnitude;
}

/**
 * The y-axis scale for a chart: gridline values rendered as HTML beside the
 * plot. Charts stretch their viewBox (preserveAspectRatio="none"), which would
 * squash SVG <text>, so the labels live outside the SVG and are positioned by
 * percentage against the same 0..max range the paths are drawn in.
 *
 * Without this a reader can see a shape but not read a magnitude — the whole
 * point of the axis.
 */
function ChartScale({
  max,
  metric,
  height,
  children,
  format,
}: {
  max: number;
  metric: MetricKey;
  height: number;
  children: ReactNode;
  /** Overrides the metric formatter for the tick labels. */
  format?: (value: number) => string;
}): ReactNode {
  // Fractions match the 25/50/75 gridlines the charts already draw, plus the
  // top and the zero baseline.
  const ticks = [1, 0.75, 0.5, 0.25, 0];
  return (
    <div style={{ display: 'flex', gap: 6, alignItems: 'stretch' }}>
      <div
        aria-hidden="true"
        style={{
          position: 'relative',
          height,
          minWidth: 34,
          flex: '0 0 auto',
          fontSize: 'var(--janus-text-2xs, 10px)',
          color: 'var(--janus-color-text-muted)',
          fontVariantNumeric: 'tabular-nums',
        }}
      >
        {ticks.map((fraction) => (
          <span
            key={fraction}
            style={{
              position: 'absolute',
              right: 0,
              // The plot area occupies 92% of the viewBox height (the paths
              // reserve 8% of headroom), so labels track that same band.
              top: `${(1 - fraction) * 92}%`,
              transform: 'translateY(-50%)',
              lineHeight: 1,
              whiteSpace: 'nowrap',
            }}
            title={format ? undefined : metricTitle(max * fraction, metric)}
          >
            {format ? format(max * fraction) : formatMetric(max * fraction, metric)}
          </span>
        ))}
      </div>
      <div style={{ flex: 1, minWidth: 0 }}>{children}</div>
    </div>
  );
}

/**
 * Area chart for a usage time series. Rendered as inline SVG so it inherits
 * design tokens, needs no charting dependency, and prints correctly.
 *
 * Two modes, discriminated by the shape of `series`:
 * - `TimePoint[]` (the historical contract) — single-series render, unchanged.
 * - `AreaSeries[]` — stacked mode: layers are drawn bottom-up as cumulative
 *   areas summing to the total, each boundary gets a distinct color AND a
 *   distinct dash pattern, and an inline legend (swatch + dash sample + label)
 *   is rendered under the chart.
 */
export function AreaChart({
  series,
  metric,
  height = 180,
  label,
  format,
  buckets,
}: {
  series: TimePoint[] | AreaSeries[];
  metric: MetricKey;
  height?: number;
  label?: string;
  /** Stacked mode only: formats axis and totals instead of the metric formatter. */
  format?: (value: number) => string;
  /** Stacked mode only: one label per point, shown as evenly spaced x-axis labels. */
  buckets?: string[];
}): ReactNode {
  if (isStackedSeries(series)) {
    return <StackedAreaChart series={series} metric={metric} height={height} label={label} format={format} buckets={buckets} />;
  }
  return <SingleAreaChart series={series} metric={metric} height={height} label={label} />;
}

// The pre-stacking implementation, verbatim: when callers pass TimePoint[]
// (Dashboard, Explore, Team, admin Overview, and the admin People user-detail
// drawer for the Requests/Spend metrics; Team's sparklines) the rendered
// markup is byte-identical to the single-series chart that shipped before
// stacked mode. Token time-series charts instead build AreaSeries[] via
// tokenDirectionSeries() in routes/shared.tsx, whose In/Out modes render a
// single stacked layer and whose Total mode stacks tokens-in under tokens-out.
function SingleAreaChart({
  series,
  metric,
  height,
  label,
}: {
  series: TimePoint[];
  metric: MetricKey;
  height: number;
  label?: string;
}): ReactNode {
  const gradientId = useId();
  const points = useMemo(() => series.map((point) => metricValue(point, metric)), [series, metric]);
  const peak = Math.max(1, ...points);
  // Paths are drawn against a rounded axis top, so the gridline labels the
  // scale renders are round numbers rather than an arbitrary peak.
  const max = niceAxisMax(peak);
  const width = 100;

  const path = useMemo(() => {
    if (points.length === 0) return '';
    return points
      .map((value, index) => {
        const x = points.length === 1 ? 0 : (index / (points.length - 1)) * width;
        const y = 100 - (value / max) * 92;
        return `${index === 0 ? 'M' : 'L'}${x.toFixed(2)},${y.toFixed(2)}`;
      })
      .join(' ');
  }, [points, max]);

  const area = path ? `${path} L${width},100 L0,100 Z` : '';
  const total = points.reduce((sum, value) => sum + value, 0);

  if (series.length === 0) {
    return (
      <div className="state" style={{ padding: 'var(--janus-space-8)' }}>
        <p className="state-body small">No activity in this range yet.</p>
      </div>
    );
  }

  return (
    <figure style={{ margin: 0 }}>
      <figcaption className="sr-only">
        {label ?? METRIC_LABEL[metric]} over time. Total {formatMetric(total, metric)} across {series.length} buckets.
      </figcaption>
      <ChartScale max={max} metric={metric} height={height}>
        <svg
          viewBox={`0 0 ${width} 100`}
          preserveAspectRatio="none"
          style={{ width: '100%', height, display: 'block' }}
          role="img"
          aria-label={`${label ?? METRIC_LABEL[metric]} trend`}
        >
          <defs>
            <linearGradient id={gradientId} x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" stopColor="var(--janus-chart-1)" stopOpacity="0.42" />
              <stop offset="100%" stopColor="var(--janus-chart-1)" stopOpacity="0" />
            </linearGradient>
          </defs>
          {[25, 50, 75].map((y) => (
            <line key={y} x1="0" y1={y} x2={width} y2={y} stroke="var(--janus-chart-grid)" strokeWidth="0.3" />
          ))}
          {area ? <path d={area} fill={`url(#${gradientId})`} /> : null}
          {path ? (
            <path d={path} fill="none" stroke="var(--janus-chart-1)" strokeWidth="0.8" vectorEffect="non-scaling-stroke" />
          ) : null}
        </svg>
      </ChartScale>
      <div className="row-between small muted" style={{ marginTop: 6 }}>
        <span title={metricTitle(peak, metric)}>peak {formatMetric(peak, metric)}</span>
        <span title={metricTitle(total, metric)}>total {formatMetric(total, metric)}</span>
      </div>
    </figure>
  );
}

// Stacked mode: cumulative areas drawn bottom-up. Layer i's top boundary is
// sum(values[0..i]); the last layer's boundary is the grand total, so the
// stack visually sums to the same line a single-series chart of the totals
// would draw. No path animation, so reduced-motion needs no extra gate here
// (matches the existing chart transitions, which only animate QuotaRing).
function StackedAreaChart({
  series,
  metric,
  height,
  label,
  format,
  buckets,
}: {
  series: AreaSeries[];
  metric: MetricKey;
  height: number;
  label?: string;
  format?: (value: number) => string;
  buckets?: string[];
}): ReactNode {
  const show = (value: number) => (format ? format(value) : formatMetric(value, metric));
  const width = 100;
  const bucketCount = series.reduce((longest, layer) => Math.max(longest, layer.values.length), 0);

  const layers = useMemo(() => {
    const running = new Array<number>(bucketCount).fill(0);
    return series.map((layer, index) => {
      const bases = [...running];
      const tops = bases.map((base, x) => base + (layer.values[x] ?? 0));
      tops.forEach((top, x) => {
        running[x] = top;
      });
      return {
        key: layer.key,
        label: layer.label,
        color: layer.color,
        dash: normalizeDash(layer.dash ?? seriesDash(index)),
        bases,
        tops,
      };
    });
  }, [series, bucketCount]);

  const totals = layers.length > 0 ? layers[layers.length - 1]!.tops : [];
  const peak = Math.max(1, ...totals);
  // Rounded axis top so the scale labels read as round numbers.
  const max = niceAxisMax(peak);
  const total = totals.reduce((sum, value) => sum + value, 0);

  const x = (index: number): number => (bucketCount === 1 ? 0 : (index / (bucketCount - 1)) * width);
  const y = (value: number): number => 100 - (value / max) * 92;
  const boundaryPath = (values: number[]): string =>
    values.map((value, index) => `${index === 0 ? 'M' : 'L'}${x(index).toFixed(2)},${y(value).toFixed(2)}`).join(' ');
  const bandPath = (tops: number[], bases: number[]): string => {
    const forward = boundaryPath(tops);
    const back = [...bases]
      .reverse()
      .map((value, index) => `L${x(bases.length - 1 - index).toFixed(2)},${y(value).toFixed(2)}`)
      .join(' ');
    return `${forward} ${back} Z`;
  };

  if (bucketCount === 0) {
    return (
      <div className="state" style={{ padding: 'var(--janus-space-8)' }}>
        <p className="state-body small">No activity in this range yet.</p>
      </div>
    );
  }

  return (
    <figure style={{ margin: 0 }}>
      <figcaption className="sr-only">
        {label ?? METRIC_LABEL[metric]} over time, split by {layers.map((layer) => layer.label).join(', ')}. Total {show(total)}{' '}
        across {bucketCount} buckets.
      </figcaption>
      <ChartScale max={max} metric={metric} height={height} format={format}>
        <svg
          viewBox={`0 0 ${width} 100`}
          preserveAspectRatio="none"
          style={{ width: '100%', height, display: 'block' }}
          role="img"
          aria-label={`${label ?? METRIC_LABEL[metric]} trend`}
        >
          {[25, 50, 75].map((gridY) => (
            <line key={gridY} x1="0" y1={gridY} x2={width} y2={gridY} stroke="var(--janus-chart-grid)" strokeWidth="0.3" />
          ))}
          {layers.map((layer) => (
            <path key={`${layer.key}-fill`} d={bandPath(layer.tops, layer.bases)} fill={layer.color} fillOpacity="0.28" />
          ))}
          {layers.map((layer) => (
            <path
              key={`${layer.key}-line`}
              data-series={layer.key}
              d={boundaryPath(layer.tops)}
              fill="none"
              stroke={layer.color}
              strokeWidth="0.8"
              strokeDasharray={layer.dash === '0' ? undefined : layer.dash}
              vectorEffect="non-scaling-stroke"
            />
          ))}
        </svg>
        {buckets && buckets.length === bucketCount && (
          <XAxisLabels
            labels={shortBucketLabels(buckets)}
            titles={buckets}
            at={(i) => (bucketCount === 1 ? 0 : i / (bucketCount - 1))}
          />
        )}
      </ChartScale>
      <ul
        className="row small"
        aria-label="Chart series"
        style={{ listStyle: 'none', margin: '6px 0 0', padding: 0, gap: 'var(--janus-space-4)', flexWrap: 'wrap' }}
      >
        {layers.map((layer) => (
          <li key={layer.key} className="row" style={{ gap: 6, alignItems: 'center' }}>
            <span aria-hidden="true" style={{ width: 10, height: 10, borderRadius: 3, background: layer.color, flex: 'none' }} />
            <svg width="24" height="8" viewBox="0 0 24 8" aria-hidden="true" style={{ flex: 'none' }}>
              <line
                x1="1"
                y1="4"
                x2="23"
                y2="4"
                stroke={layer.color}
                strokeWidth="2"
                strokeDasharray={layer.dash === '0' ? undefined : layer.dash}
              />
            </svg>
            <span className="truncate">{layer.label}</span>
          </li>
        ))}
      </ul>
      <div className="row-between small muted" style={{ marginTop: 6 }}>
        <span title={format ? undefined : metricTitle(peak, metric)}>peak {show(peak)}</span>
        <span title={format ? undefined : metricTitle(total, metric)}>total {show(total)}</span>
      </div>
    </figure>
  );
}

/** One line of a LineChart. `null` values are gaps (nothing measured). */
export interface LineSeries {
  key: string;
  label: string;
  values: (number | null)[];
  /** Shown after the label in the legend, e.g. the range average. */
  summary?: string;
}

/**
 * Overlaid (NOT stacked) lines for per-model averages, where adding the series
 * up would be meaningless. Each line gets a palette color and a distinct dash
 * so hue is never the only encoding; null buckets break the line instead of
 * dropping it to zero; a bucket with a single point gets a dot so it is seen.
 */
export function LineChart({
  series,
  height = 160,
  label,
  format = (value) => formatNumber(value, { compact: true }),
  emptyLabel = 'No activity in this range yet.',
}: {
  series: LineSeries[];
  height?: number;
  label: string;
  format?: (value: number) => string;
  emptyLabel?: string;
}): ReactNode {
  const width = 100;
  const bucketCount = series.reduce((longest, line) => Math.max(longest, line.values.length), 0);
  const peak = Math.max(0, ...series.flatMap((line) => line.values.filter((v): v is number => v !== null)));
  if (bucketCount === 0 || series.length === 0 || peak <= 0) {
    return (
      <div className="state" style={{ padding: 'var(--janus-space-6)' }}>
        <p className="state-body small">{emptyLabel}</p>
      </div>
    );
  }
  const max = niceAxisMax(peak);
  const x = (index: number): number => (bucketCount === 1 ? width / 2 : (index / (bucketCount - 1)) * width);
  const y = (value: number): number => 100 - (value / max) * 92;
  const paths = series.map((line, index) => {
    let d = '';
    let open = false;
    const dots: Array<[number, number]> = [];
    line.values.forEach((value, i) => {
      if (value === null) {
        open = false;
        return;
      }
      const prevNull = i === 0 || line.values[i - 1] === null;
      const nextNull = i === line.values.length - 1 || line.values[i + 1] === null;
      if (prevNull && nextNull) dots.push([x(i), y(value)]);
      d += `${open ? 'L' : 'M'}${x(i).toFixed(2)},${y(value).toFixed(2)} `;
      open = true;
    });
    return { key: line.key, d: d.trim(), dots, color: seriesColor(index), dash: DASH_PATTERNS[index % DASH_PATTERNS.length]! };
  });
  return (
    <figure style={{ margin: 0 }}>
      <figcaption className="sr-only">
        {label}: {series.map((line) => `${line.label}${line.summary ? ` ${line.summary}` : ''}`).join('; ')}.
      </figcaption>
      <ChartScale max={max} metric="requests" height={height} format={format}>
        <svg
          viewBox={`0 0 ${width} 100`}
          preserveAspectRatio="none"
          style={{ width: '100%', height, display: 'block' }}
          role="img"
          aria-label={label}
        >
          {[25, 50, 75].map((gridY) => (
            <line key={gridY} x1="0" y1={gridY} x2={width} y2={gridY} stroke="var(--janus-chart-grid)" strokeWidth="0.3" />
          ))}
          {paths.map((p) => (
            <g key={p.key} data-series={p.key}>
              {p.d ? (
                <path
                  d={p.d}
                  fill="none"
                  stroke={p.color}
                  strokeWidth="1.4"
                  strokeLinejoin="round"
                  strokeDasharray={p.dash === '0' ? undefined : p.dash}
                  vectorEffect="non-scaling-stroke"
                />
              ) : null}
              {p.dots.map(([cx, cy], i) => (
                <line
                  key={i}
                  x1={cx}
                  y1={cy}
                  x2={cx}
                  y2={cy}
                  stroke={p.color}
                  strokeWidth="5"
                  strokeLinecap="round"
                  vectorEffect="non-scaling-stroke"
                />
              ))}
            </g>
          ))}
        </svg>
      </ChartScale>
      <ul className="line-legend small" aria-label="Chart series">
        {series.map((line, index) => (
          <li key={line.key}>
            <svg width="22" height="8" viewBox="0 0 22 8" aria-hidden="true" style={{ flex: 'none' }}>
              <line
                x1="1"
                y1="4"
                x2="21"
                y2="4"
                stroke={seriesColor(index)}
                strokeWidth="2.4"
                strokeDasharray={paths[index]!.dash === '0' ? undefined : paths[index]!.dash}
              />
            </svg>
            <span className="truncate" title={line.label}>
              {line.label}
            </span>
            {line.summary ? <span className="muted num line-legend-value">{line.summary}</span> : null}
          </li>
        ))}
      </ul>
    </figure>
  );
}

/**
 * A word-sized trend line with no axis, for a figure shown beside its value
 * (the model pop-up). Null points are gaps; a point between two gaps is a
 * dot; fewer than two measured points draw nothing. Decorative:
 * the value next to it carries the meaning, so it is hidden from screen
 * readers unless a label is given.
 */
export function Sparkline({
  values,
  width = 72,
  height = 18,
  label,
}: {
  values: (number | null)[];
  width?: number;
  height?: number;
  label?: string;
}): ReactNode {
  const measured = values.filter((v): v is number => v !== null);
  // One measured point is not a trend; the value beside it says it all.
  if (measured.length < 2) return null;
  const peak = Math.max(...measured);
  const low = Math.min(0, ...measured);
  const span = peak - low || 1;
  const x = (i: number): number => (values.length === 1 ? width / 2 : (i / (values.length - 1)) * (width - 4) + 2);
  const y = (v: number): number => height - 2 - ((v - low) / span) * (height - 4);
  let d = '';
  const dots: Array<[number, number]> = [];
  values.forEach((v, i) => {
    if (v === null) return;
    const prevNull = i === 0 || values[i - 1] === null;
    const nextNull = i === values.length - 1 || values[i + 1] === null;
    if (prevNull && nextNull) dots.push([x(i), y(v)]);
    d += `${prevNull ? 'M' : 'L'}${x(i).toFixed(1)},${y(v).toFixed(1)} `;
  });
  return (
    <svg
      className="sparkline"
      width={width}
      height={height}
      viewBox={`0 0 ${width} ${height}`}
      role={label ? 'img' : undefined}
      aria-label={label}
      aria-hidden={label ? undefined : true}
      data-points={measured.length}
    >
      <path d={d.trim()} fill="none" stroke={seriesColor(0)} strokeWidth="1.5" strokeLinejoin="round" />
      {dots.map(([cx, cy], i) => (
        <circle key={i} cx={cx} cy={cy} r="2.2" fill={seriesColor(0)} />
      ))}
    </svg>
  );
}

/** Horizontal ranked bars — the readable default for categorical breakdowns. */
export function BarList({
  items,
  metric,
  emptyLabel = 'Nothing recorded yet.',
  max: maxItems = 8,
}: {
  items: Breakdown[];
  metric: MetricKey;
  emptyLabel?: string;
  max?: number;
}): ReactNode {
  const ordered = sortCollection(items, (row) => breakdownValue(row, metric), false);
  const rows = ordered.slice(0, maxItems);
  const values = rows.map((row) => breakdownValue(row, metric));
  const max = Math.max(1, ...values);

  if (rows.length === 0) {
    return <p className="small muted">{emptyLabel}</p>;
  }

  return (
    <div className="stack">
      <p className="small muted">
        Top {rows.length} of {items.length} returned categories by {METRIC_LABEL[metric].toLowerCase()}, ranked within the
        returned server summary — not the full inventory.
      </p>
      <ul className="stack" style={{ listStyle: 'none', margin: 0, padding: 0, gap: 'var(--janus-space-3)' }}>
        {rows.map((row, index) => {
          const value = values[index] ?? 0;
          return (
            <li key={row.key || row.label || index}>
              <div className="row-between small" style={{ marginBottom: 4 }}>
                <span className="truncate" title={row.label}>
                  {row.label || '—'}
                </span>
                <span className="num muted" title={metricTitle(value, metric)}>
                  {formatMetric(value, metric)}
                </span>
              </div>
              <div className="meter" aria-hidden="true">
                <div
                  className="meter-fill"
                  style={{ width: `${Math.max(2, (value / max) * 100)}%`, background: seriesColor(index) }}
                />
              </div>
            </li>
          );
        })}
      </ul>
      <BreakdownDetails
        key={metric}
        rows={ordered.map((row) => ({ key: row.key, label: row.label, value: breakdownValue(row, metric) }))}
        metricLabel={METRIC_LABEL[metric]}
        format={(value) => formatMetric(value, metric)}
        title={(value) => metricTitle(value, metric)}
      />
    </div>
  );
}

/** Donut used for modality mix; every slice is also labeled in the legend. */
export function DonutChart({ items, metric }: { items: Breakdown[]; metric: MetricKey }): ReactNode {
  const ordered = sortCollection(items, (row) => breakdownValue(row, metric), false);
  // Preserve the denominator instead of making the displayed subset look like 100%.
  const rows =
    ordered.length <= 8
      ? ordered
      : [
          ...ordered.slice(0, 7),
          {
            key: '__other_returned',
            label: 'Other returned categories',
            totals: ordered.slice(7).reduce(
              (a, row) => ({
                request_count: a.request_count + row.totals.request_count,
                tokens_in: a.tokens_in + row.totals.tokens_in,
                tokens_out: a.tokens_out + row.totals.tokens_out,
                tokens_cached: a.tokens_cached + row.totals.tokens_cached,
                tokens_cache_write_5m: a.tokens_cache_write_5m + row.totals.tokens_cache_write_5m,
                tokens_cache_write_1h: a.tokens_cache_write_1h + row.totals.tokens_cache_write_1h,
                cost_nanousd: a.cost_nanousd + row.totals.cost_nanousd,
                error_count: a.error_count + row.totals.error_count,
              }),
              {
                request_count: 0,
                tokens_in: 0,
                tokens_out: 0,
                tokens_cached: 0,
                tokens_cache_write_5m: 0,
                tokens_cache_write_1h: 0,
                cost_nanousd: 0,
                error_count: 0,
              },
            ),
          },
        ];
  const values = rows.map((row) => breakdownValue(row, metric));
  const total = values.reduce((sum, value) => sum + value, 0);

  if (total === 0) {
    return <p className="small muted">No breakdown available yet.</p>;
  }

  const radius = 42;
  const circumference = 2 * Math.PI * radius;
  let offset = 0;

  return (
    <div className="stack">
      <p className="small muted">
        Ranked within the returned server summary by {METRIC_LABEL[metric].toLowerCase()}. Percentages cover the returned summary,
        not the full inventory.
      </p>
      <div className="row" style={{ gap: 'var(--janus-space-5)', alignItems: 'center', flexWrap: 'wrap' }}>
        <svg width="132" height="132" viewBox="0 0 120 120" role="img" aria-label="Usage by category">
          <circle cx="60" cy="60" r={radius} fill="none" stroke="var(--janus-color-bg-surface-active)" strokeWidth="14" />
          {rows.map((row, index) => {
            const value = values[index] ?? 0;
            const length = (value / total) * circumference;
            const dash = `${length} ${circumference - length}`;
            const element = (
              <circle
                key={row.key || row.label || index}
                cx="60"
                cy="60"
                r={radius}
                fill="none"
                stroke={seriesColor(index)}
                strokeWidth="14"
                strokeDasharray={dash}
                strokeDashoffset={-offset}
                transform="rotate(-90 60 60)"
              />
            );
            offset += length;
            return element;
          })}
        </svg>
        <ul className="stack" style={{ listStyle: 'none', margin: 0, padding: 0, gap: 6, flex: 1, minWidth: 160 }}>
          {rows.map((row, index) => (
            <li key={row.key || row.label || index} className="row-between small">
              <span className="row" style={{ gap: 8 }}>
                <span
                  aria-hidden="true"
                  style={{
                    width: 10,
                    height: 10,
                    borderRadius: 3,
                    background: seriesColor(index),
                    border: `1px dashed ${DASH_PATTERNS[index] === '0' ? 'transparent' : 'var(--janus-color-bg-canvas)'}`,
                  }}
                />
                <span className="truncate">{row.label || '—'}</span>
              </span>
              <span className="num muted">{Math.round(((values[index] ?? 0) / total) * 100)}%</span>
            </li>
          ))}
        </ul>
      </div>
      <BreakdownDetails
        key={metric}
        rows={ordered.map((row) => ({ key: row.key, label: row.label, value: breakdownValue(row, metric) }))}
        metricLabel={METRIC_LABEL[metric]}
        format={(value) => formatMetric(value, metric)}
        title={(value) => metricTitle(value, metric)}
      />
    </div>
  );
}

/** Circular quota gauge with 80% / 95% / breach coloring. */
export function QuotaRing({
  percent,
  label,
  caption,
  captionTitle,
}: {
  percent: number;
  label: string;
  caption?: string;
  /** Hover text for the caption, e.g. the exact amounts behind "<$0.01". */
  captionTitle?: string;
}): ReactNode {
  const clamped = Math.max(0, Math.min(100, percent));
  const radius = 34;
  const circumference = 2 * Math.PI * radius;
  const filled = (clamped / 100) * circumference;
  const tone = percent >= 100 ? 'danger' : percent >= 80 ? 'warning' : 'success';
  const stroke =
    tone === 'danger'
      ? 'var(--janus-color-danger-solid)'
      : tone === 'warning'
        ? 'var(--janus-color-warning-solid)'
        : 'var(--janus-color-success-solid)';

  return (
    <div className="row" style={{ gap: 'var(--janus-space-3)' }}>
      <svg width="88" height="88" viewBox="0 0 88 88" role="img" aria-label={`${label}: ${Math.round(percent)}% used`}>
        <circle cx="44" cy="44" r={radius} fill="none" stroke="var(--janus-color-bg-surface-active)" strokeWidth="9" />
        <circle
          cx="44"
          cy="44"
          r={radius}
          fill="none"
          stroke={stroke}
          strokeWidth="9"
          strokeLinecap="round"
          strokeDasharray={`${filled} ${circumference - filled}`}
          transform="rotate(-90 44 44)"
          style={{ transition: 'stroke-dasharray var(--janus-duration-slower) var(--janus-ease-decelerate)' }}
        />
        <text
          x="44"
          y="49"
          textAnchor="middle"
          fill="var(--janus-color-text-primary)"
          fontSize="17"
          fontFamily="var(--janus-font-mono)"
        >
          {Math.round(clamped)}%
        </text>
      </svg>
      <div>
        <div style={{ fontWeight: 600 }}>{label}</div>
        {caption ? (
          <div className="small muted" title={captionTitle}>
            {caption}
          </div>
        ) : null}
      </div>
    </div>
  );
}

/**
 * The rendered width of an element, kept current with a ResizeObserver.
 * Zero until measured (and always in environments without ResizeObserver),
 * so callers must treat 0 as "unknown" and render their wide layout.
 */
export function useElementWidth<T extends HTMLElement>(): [(el: T | null) => void, number] {
  const [width, setWidth] = useState(0);
  const observer = useRef<ResizeObserver | null>(null);
  const ref = useCallback((el: T | null) => {
    observer.current?.disconnect();
    observer.current = null;
    if (!el || typeof ResizeObserver === 'undefined') return;
    observer.current = new ResizeObserver(([entry]) => {
      if (entry) setWidth(Math.round(entry.contentRect.width));
    });
    observer.current.observe(el);
  }, []);
  useEffect(() => () => observer.current?.disconnect(), []);
  return [ref, width];
}

const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

/**
 * Shorter axis labels for date buckets: "Feb 3" for days within one year,
 * "Feb 2026" for months. Anything else is shown as it is.
 */
export function shortBucketLabels(buckets: readonly string[]): string[] {
  const day = /^(\d{4})-(\d{2})-(\d{2})$/;
  const month = /^(\d{4})-(\d{2})$/;
  if (buckets.length > 0 && buckets.every((b) => day.test(b))) {
    const oneYear = new Set(buckets.map((b) => b.slice(0, 4))).size === 1;
    return buckets.map((b) => {
      const [, y, m, d] = day.exec(b)!;
      const short = `${MONTHS[Number(m) - 1]} ${Number(d)}`;
      return oneYear ? short : `${short}, ${y}`;
    });
  }
  const hour = /^(\d{4})-(\d{2})-(\d{2})[T ](\d{2}:\d{2})/;
  if (buckets.length > 0 && buckets.every((b) => hour.test(b))) {
    return buckets.map((b) => {
      const [, , m, d, hm] = hour.exec(b)!;
      return `${MONTHS[Number(m) - 1]} ${Number(d)} ${hm}`;
    });
  }
  if (buckets.length > 0 && buckets.every((b) => month.test(b))) {
    return buckets.map((b) => {
      const [, y, m] = month.exec(b)!;
      return `${MONTHS[Number(m) - 1]} ${y}`;
    });
  }
  return [...buckets];
}

/**
 * Which labels fit along an axis `width` px wide: always the first and the
 * last, plus evenly spaced ones in between that keep `gap` px apart.
 */
export function axisTickIndexes(count: number, width: number, labelWidth: number, gap = 8): number[] {
  if (count <= 0) return [];
  if (count === 1) return [0];
  const per = labelWidth + gap;
  const fit = width > 0 ? Math.max(2, Math.floor((width + gap) / per)) : 2;
  if (fit >= count) return Array.from({ length: count }, (_, i) => i);
  const step = Math.ceil((count - 1) / (fit - 1));
  const picked: number[] = [];
  for (let i = 0; i < count - 1; i += step) picked.push(i);
  // Keep the last label; drop the one before it when the two would touch.
  const last = picked[picked.length - 1]!;
  if (picked.length > 1 && (count - 1 - last) * (width / count) < per) picked.pop();
  picked.push(count - 1);
  return picked;
}

/**
 * X-axis labels under a chart. `at(i)` is the label's centre as a fraction
 * of the plot width; labels at the edges align to the edge so none spill
 * out of the chart.
 */
export function XAxisLabels({
  labels,
  titles,
  at,
}: {
  labels: string[];
  titles?: string[];
  at: (index: number) => number;
}): ReactNode {
  const [ref, width] = useElementWidth<HTMLDivElement>();
  // Approximate label width from the longest label at the small text size.
  const labelWidth = Math.max(...labels.map((l) => l.length), 1) * 7 + 4;
  const ticks = axisTickIndexes(labels.length, width, labelWidth);
  if (!width) {
    return (
      <div ref={ref} className="row-between small muted chart-x-axis" style={{ marginTop: 6 }}>
        <span title={titles?.[0]}>{labels[0]}</span>
        {labels.length > 1 && <span title={titles?.[labels.length - 1]}>{labels[labels.length - 1]}</span>}
      </div>
    );
  }
  return (
    <div ref={ref} className="small muted chart-x-axis" style={{ position: 'relative', height: '1.5em', marginTop: 6 }}>
      {ticks.map((i) => {
        const centre = at(i) * width;
        const left = centre - labelWidth / 2;
        const align = left < 0 ? 'left' : left + labelWidth > width ? 'right' : 'center';
        return (
          <span
            key={i}
            data-tick={i}
            title={titles?.[i]}
            style={{
              position: 'absolute',
              top: 0,
              whiteSpace: 'nowrap',
              ...(align === 'left'
                ? { left: 0 }
                : align === 'right'
                  ? { right: 0 }
                  : { left: centre, transform: 'translateX(-50%)' }),
            }}
          >
            {labels[i]}
          </span>
        );
      })}
    </div>
  );
}

const LEGEND_STYLE = {
  listStyle: 'none',
  margin: '8px 0 0',
  padding: 0,
  display: 'flex',
  flexWrap: 'wrap',
  gap: '6px 16px',
} as const;
const LEGEND_ITEM = { display: 'flex', alignItems: 'center', gap: 6, minWidth: 0, maxWidth: '100%' } as const;

/** One stacked layer of a StackedBarChart or one part of a ShareBar. */
export interface BarLayer {
  key: string;
  label: string;
  /** One value per bucket (StackedBarChart) or a single value (ShareBar). */
  values: number[];
}

// Fill patterns pair with color so neighbouring parts differ without hue.
const PATTERNS = ['', 'diagonal', 'dots', 'cross', 'vertical', 'horizontal', 'back', 'grid'];

function patternCss(index: number): string | undefined {
  const ink = 'color-mix(in srgb, var(--janus-color-bg-canvas) 55%, transparent)';
  switch (PATTERNS[index % PATTERNS.length]) {
    case 'diagonal':
      return `repeating-linear-gradient(45deg, ${ink} 0 2px, transparent 2px 6px)`;
    case 'dots':
      return `radial-gradient(${ink} 1.2px, transparent 1.4px) 0 0 / 6px 6px`;
    case 'cross':
      return `repeating-linear-gradient(45deg, ${ink} 0 1px, transparent 1px 6px), repeating-linear-gradient(-45deg, ${ink} 0 1px, transparent 1px 6px)`;
    case 'vertical':
      return `repeating-linear-gradient(90deg, ${ink} 0 2px, transparent 2px 6px)`;
    case 'horizontal':
      return `repeating-linear-gradient(0deg, ${ink} 0 2px, transparent 2px 6px)`;
    case 'back':
      return `repeating-linear-gradient(-45deg, ${ink} 0 2px, transparent 2px 6px)`;
    case 'grid':
      return `repeating-linear-gradient(0deg, ${ink} 0 1px, transparent 1px 6px), repeating-linear-gradient(90deg, ${ink} 0 1px, transparent 1px 6px)`;
    default:
      return undefined;
  }
}

/** A legend swatch with the layer's color and pattern. */
export function LayerSwatch({ index }: { index: number }): ReactNode {
  return (
    <span
      aria-hidden="true"
      data-pattern={PATTERNS[index % PATTERNS.length] || 'solid'}
      style={{
        width: 14,
        height: 14,
        borderRadius: 3,
        flex: 'none',
        backgroundColor: seriesColor(index),
        backgroundImage: patternCss(index),
      }}
    />
  );
}

/**
 * Stacked bars over time buckets: each bucket's bar is split into its
 * layers, bottom-up in array order. Every layer has a color and a fill
 * pattern; exact values are in each part's tooltip and in the table view.
 */
export function StackedBarChart({
  buckets,
  layers,
  label,
  height = 200,
  format = (value) => formatNumber(value, { compact: true }),
}: {
  /** Bucket labels along the x axis, in order. */
  buckets: string[];
  layers: BarLayer[];
  label: string;
  height?: number;
  format?: (value: number) => string;
}): ReactNode {
  const patternBase = useId().replace(/:/g, '');
  const totals = buckets.map((_, i) => layers.reduce((sum, layer) => sum + Math.max(0, layer.values[i] ?? 0), 0));
  const peak = Math.max(0, ...totals);
  if (buckets.length === 0 || layers.length === 0 || peak <= 0) {
    return <p className="small muted">Nothing to chart for this period.</p>;
  }
  const max = niceAxisMax(peak);
  const slot = 100 / buckets.length;
  const barWidth = slot * (buckets.length > 40 ? 0.9 : 0.7);
  const svgPattern = (index: number) => {
    const kind = PATTERNS[index % PATTERNS.length];
    if (!kind) return null;
    const id = `${patternBase}-p${index}`;
    const line = { stroke: 'var(--janus-color-bg-canvas)', strokeOpacity: 0.55, strokeWidth: 1 };
    return (
      <pattern key={id} id={id} patternUnits="userSpaceOnUse" width="6" height="6">
        <rect width="6" height="6" fill={seriesColor(index)} />
        {kind === 'dots' ? (
          <circle cx="3" cy="3" r="1.2" fill="var(--janus-color-bg-canvas)" fillOpacity="0.55" />
        ) : kind === 'vertical' ? (
          <line x1="3" y1="0" x2="3" y2="6" {...line} />
        ) : kind === 'horizontal' ? (
          <line x1="0" y1="3" x2="6" y2="3" {...line} />
        ) : kind === 'back' ? (
          <line x1="0" y1="0" x2="6" y2="6" {...line} />
        ) : kind === 'grid' || kind === 'cross' ? (
          <>
            <line x1="0" y1="0" x2="6" y2="6" {...line} />
            <line x1="6" y1="0" x2="0" y2="6" {...line} />
          </>
        ) : (
          <line x1="0" y1="6" x2="6" y2="0" {...line} />
        )}
      </pattern>
    );
  };
  return (
    <figure style={{ margin: 0 }} className="stacked-bar-chart">
      <figcaption className="sr-only">
        {label}: {buckets.length} periods, split by {layers.map((l) => l.label).join(', ')}. Largest period total {format(peak)}.
      </figcaption>
      <ChartScale max={max} metric="requests" height={height} format={format}>
        <svg
          viewBox="0 0 100 100"
          preserveAspectRatio="none"
          style={{ width: '100%', height, display: 'block' }}
          role="img"
          aria-label={label}
        >
          <defs>{layers.map((_, i) => svgPattern(i))}</defs>
          {[25, 50, 75].map((y) => (
            <line key={y} x1="0" y1={y} x2="100" y2={y} stroke="var(--janus-chart-grid)" strokeWidth="0.3" />
          ))}
          {buckets.map((bucket, i) => {
            let base = 100;
            return (
              <g key={bucket} data-bucket={bucket}>
                {layers.map((layer, j) => {
                  const value = Math.max(0, layer.values[i] ?? 0);
                  if (value <= 0) return null;
                  const h = (value / max) * 92;
                  base -= h;
                  const kind = PATTERNS[j % PATTERNS.length];
                  return (
                    <rect
                      key={layer.key}
                      data-series={layer.key}
                      x={i * slot + (slot - barWidth) / 2}
                      y={base}
                      width={barWidth}
                      height={h}
                      fill={kind ? `url(#${patternBase}-p${j})` : seriesColor(j)}
                    >
                      <title>
                        {bucket} · {layer.label}: {format(value)}
                      </title>
                    </rect>
                  );
                })}
              </g>
            );
          })}
        </svg>
        <XAxisLabels labels={shortBucketLabels(buckets)} titles={buckets} at={(i) => (i + 0.5) / buckets.length} />
      </ChartScale>
      <ul className="chart-legend small" aria-label="Chart series" style={LEGEND_STYLE}>
        {layers.map((layer, i) => (
          <li key={layer.key} style={LEGEND_ITEM}>
            <LayerSwatch index={i} />
            <span className="truncate" title={layer.label}>
              {layer.label}
            </span>
          </li>
        ))}
      </ul>
    </figure>
  );
}

/**
 * Share of the total: one 100% bar split into parts, with every part's share
 * and value written out in the legend.
 */
export function ShareBar({
  parts,
  label,
  format = (value) => formatNumber(value, { compact: true }),
}: {
  parts: { key: string; label: string; value: number }[];
  label: string;
  format?: (value: number) => string;
}): ReactNode {
  const positive = parts.filter((p) => p.value > 0);
  const total = positive.reduce((sum, p) => sum + p.value, 0);
  if (total <= 0) return <p className="small muted">Nothing to chart for this period.</p>;
  const percent = (value: number) => {
    const p = (value / total) * 100;
    return `${p > 0 && p < 1 ? '<1' : new Intl.NumberFormat('en-US', { maximumFractionDigits: 0 }).format(p)}%`;
  };
  return (
    <figure style={{ margin: 0 }} className="share-bar">
      <div
        role="img"
        aria-label={`${label}: ${positive.map((p) => `${p.label} ${percent(p.value)}`).join(', ')}`}
        style={{ display: 'flex', height: 28, borderRadius: 6, overflow: 'hidden', background: 'var(--janus-color-bg-sunken)' }}
      >
        {positive.map((p, i) => (
          <span
            key={p.key}
            data-share={p.key}
            title={`${p.label}: ${percent(p.value)} (${format(p.value)})`}
            style={{
              width: `${(p.value / total) * 100}%`,
              backgroundColor: seriesColor(i),
              backgroundImage: patternCss(i),
              borderRight: i < positive.length - 1 ? '1px solid var(--janus-color-bg-canvas)' : undefined,
            }}
          />
        ))}
      </div>
      <ul className="chart-legend small" aria-label={`${label} parts`} style={LEGEND_STYLE}>
        {positive.map((p, i) => (
          <li key={p.key} style={LEGEND_ITEM}>
            <LayerSwatch index={i} />
            <span className="truncate" title={p.label}>
              {p.label}
            </span>
            <span className="num muted">
              {percent(p.value)} · {format(p.value)}
            </span>
          </li>
        ))}
      </ul>
    </figure>
  );
}
