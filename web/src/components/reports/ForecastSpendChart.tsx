/**
 * The spend forecast's one time chart: spend per day as bars, spend to date
 * as a line and, when exactly one budget applies, the budget as a dashed
 * reference line. Reads only the frozen forecast_daily and forecast_budgets
 * rows; exact values are in its table view.
 */
import { useState, type ReactNode } from 'react';
import type { ReportRow } from '../../lib/reports';
import { XAxisLabels, niceAxisMax, seriesColor, shortBucketLabels } from '../charts';
import { usdSummaryFromDollars } from '../../lib/format';
import './finance.css';

// A summary: sub-cent amounts read "<$0.01"; the exact amount is the hover
// title (and the bar tooltip).
const shown = (v: number | null | undefined): { text: string; title?: string } =>
  typeof v === 'number' && Number.isFinite(v) ? usdSummaryFromDollars(v) : { text: 'Unknown' };
const money = (v: number | null | undefined) => shown(v).text;
const exactMoney = (v: number | null | undefined) => shown(v).title ?? shown(v).text;

/** The budget a forecast chart draws: only when exactly one applies. */
export function forecastBudgetLine(budgets: ReportRow[]): { name: string; amount: number } | null {
  if (budgets.length !== 1) return null;
  const row = budgets[0]!;
  const amount = row.values.amount_usd;
  if (typeof amount !== 'number' || !Number.isFinite(amount) || amount <= 0) return null;
  return { name: row.dimensions.budget || 'Budget', amount };
}

// The plot uses y 6..94 of its 0..100 view box, so the top label stays inside.
const TOP = 6;
const BOTTOM = 94;

export function ForecastSpendChart({
  title,
  placement,
  rows,
  budgets,
}: {
  title: string;
  placement: string;
  rows: ReportRow[];
  budgets: ReportRow[];
}): ReactNode {
  const [view, setView] = useState<'chart' | 'table'>('chart');
  const days = [...rows]
    .filter((r) => r.dimensions.day)
    .sort((a, b) => (a.dimensions.day! < b.dimensions.day! ? -1 : a.dimensions.day! > b.dimensions.day! ? 1 : 0));
  if (!days.length) return null;
  const spend = days.map((r) => (typeof r.values.cost_usd === 'number' ? r.values.cost_usd : null));
  const toDate = days.map((r) => (typeof r.values.cumulative_usd === 'number' ? r.values.cumulative_usd : null));
  const budget = forecastBudgetLine(budgets);
  const peak = Math.max(0, ...spend.map((v) => v ?? 0), ...toDate.map((v) => v ?? 0), budget?.amount ?? 0);
  const max = niceAxisMax(peak);
  const y = (v: number) => BOTTOM - (Math.max(0, v) / max) * (BOTTOM - TOP);
  const slot = 100 / days.length;
  const x = (i: number) => (i + 0.5) * slot;
  let line = '';
  toDate.forEach((v, i) => {
    if (v === null) return;
    line += `${line && toDate[i - 1] !== null ? 'L' : 'M'}${x(i).toFixed(2)},${y(v).toFixed(2)} `;
  });
  const last = [...toDate].reverse().find((v) => v !== null) ?? null;
  const buckets = days.map((r) => r.dimensions.day!);
  const label = `Spend per day and spend to date${budget ? `, with the budget ${budget.name}` : ''}`;
  return (
    <section className={`report-result-panel report-forecast-chart ${placement}`}>
      <h3>{title}</h3>
      <div className="report-result-controls">
        <div aria-label={`${title} display`}>
          <button type="button" aria-pressed={view === 'chart'} onClick={() => setView('chart')}>
            Chart
          </button>
          <button type="button" aria-pressed={view === 'table'} onClick={() => setView('table')}>
            Table
          </button>
        </div>
      </div>
      <p>
        Spend per day and spend to date · {days.length} {days.length === 1 ? 'day' : 'days'}
        {last !== null && ` · ${money(last)} so far`}
        {budget && ` · budget ${money(budget.amount)}`}
      </p>
      {view === 'chart' ? (
        <figure className="report-forecast-figure">
          <figcaption className="sr-only">
            {label}: {days.length} days, {money(last)} spent to date
            {budget ? `, budget ${budget.name} ${money(budget.amount)}` : ''}.
          </figcaption>
          <div className="report-forecast-plot">
            <div className="report-forecast-axis" aria-hidden="true">
              {[1, 0.75, 0.5, 0.25, 0].map((f) => (
                <span key={f} style={{ top: `${TOP + (1 - f) * (BOTTOM - TOP)}%` }} title={shown(max * f).title}>
                  {money(max * f)}
                </span>
              ))}
            </div>
            <svg viewBox="0 0 100 100" preserveAspectRatio="none" role="img" aria-label={label}>
              {[0.25, 0.5, 0.75].map((f) => (
                <line key={f} x1="0" x2="100" y1={y(max * f)} y2={y(max * f)} className="report-result-gridline" />
              ))}
              <line
                x1="0"
                x2="100"
                y1={BOTTOM}
                y2={BOTTOM}
                stroke="currentColor"
                opacity=".3"
                vectorEffect="non-scaling-stroke"
              />
              {spend.map((v, i) =>
                v === null || v <= 0 ? null : (
                  <rect
                    key={i}
                    data-day={buckets[i]}
                    x={x(i) - slot * 0.35}
                    width={slot * 0.7}
                    y={y(v)}
                    height={BOTTOM - y(v)}
                    fill={seriesColor(0)}
                  >
                    <title>
                      {buckets[i]}: {exactMoney(v)}
                    </title>
                  </rect>
                ),
              )}
              {line && (
                <path
                  data-series="spend-to-date"
                  d={line.trim()}
                  fill="none"
                  stroke={seriesColor(1)}
                  strokeWidth="2"
                  strokeLinejoin="round"
                  vectorEffect="non-scaling-stroke"
                />
              )}
              {budget && (
                <line
                  data-series="budget"
                  x1="0"
                  x2="100"
                  y1={y(budget.amount)}
                  y2={y(budget.amount)}
                  stroke="var(--janus-color-danger-fg)"
                  strokeWidth="1.5"
                  strokeDasharray="6 4"
                  vectorEffect="non-scaling-stroke"
                />
              )}
            </svg>
            <div className="report-forecast-x">
              <XAxisLabels labels={shortBucketLabels(buckets)} titles={buckets} at={(i) => (i + 0.5) / buckets.length} />
            </div>
          </div>
          <ul className="report-forecast-legend" aria-label="Chart series">
            <li>
              <span aria-hidden="true" className="report-forecast-key" style={{ background: seriesColor(0) }} />
              Spend per day
            </li>
            <li>
              <span
                aria-hidden="true"
                className="report-forecast-key report-forecast-key-line"
                style={{ borderColor: seriesColor(1) }}
              />
              Spend to date
            </li>
            {budget && (
              <li>
                <span aria-hidden="true" className="report-forecast-key report-forecast-key-budget" />
                Budget: {budget.name} ({money(budget.amount)})
              </li>
            )}
          </ul>
        </figure>
      ) : (
        <div className="report-result-table-scroll" role="region" aria-label={`${title} table`} tabIndex={0}>
          <table>
            <caption>{title}</caption>
            <thead>
              <tr>
                <th scope="col">Day</th>
                <th scope="col" className="report-result-numeric">
                  Spend
                </th>
                <th scope="col" className="report-result-numeric">
                  Spend to date
                </th>
              </tr>
            </thead>
            <tbody>
              {days.map((_, i) => (
                <tr key={buckets[i]}>
                  <th scope="row">{buckets[i]}</th>
                  <td className="report-result-numeric" title={shown(spend[i]).title}>
                    {money(spend[i])}
                  </td>
                  <td className="report-result-numeric" title={shown(toDate[i]).title}>
                    {money(toDate[i])}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      <details className="report-result-chart-notes">
        <summary>Chart notes</summary>
        <p>Each bar is one day. Days with no recorded requests are left out. Spend to date adds the days up.</p>
        {budget && (
          <p>
            The dashed line is the full amount of {budget.name}. A budget can cover a different audience or dates than this
            report; Budgets and spending limits compares it with its own spend.
          </p>
        )}
      </details>
    </section>
  );
}
