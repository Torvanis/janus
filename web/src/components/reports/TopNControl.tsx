/**
 * "Show only the top N groups by <metric>": writes top_n.main and
 * top_n_metric. The rest of the groups are combined into one "Other" row.
 */
import { useEffect, useState } from 'react';
import type { ReportDefinition } from '../../lib/reports';
import type { ChipOption } from './ChipSelect';
import './builder.css';

export const TOP_N_DEFAULT = 10;
export const TOP_N_MAX = 10000;
const MAIN = 'main';

type TopNFields = Pick<ReportDefinition, 'top_n' | 'top_n_metric' | 'metrics'>;

/** The main table's cap: its own entry, else the all-tables entry. */
export function mainTopN(d: Pick<ReportDefinition, 'top_n'>): number | undefined {
  return d.top_n?.[MAIN] ?? d.top_n?.['*'];
}

function withMain(d: TopNFields, n: number | undefined): Partial<ReportDefinition> {
  const next: Record<string, number> = { ...(d.top_n ?? {}) };
  delete next[MAIN];
  delete next['*'];
  if (n !== undefined) next[MAIN] = n;
  const empty = Object.keys(next).length === 0;
  return { top_n: empty ? undefined : next, ...(n === undefined && empty ? { top_n_metric: undefined } : {}) };
}

export function TopNControl({
  value,
  metrics,
  onChange,
}: {
  value: TopNFields;
  metrics: ChipOption[];
  onChange: (patch: Partial<ReportDefinition>) => void;
}) {
  const n = mainTopN(value);
  const on = n !== undefined;
  const chosen = value.metrics;
  const [text, setText] = useState(n === undefined ? '' : String(n));
  useEffect(() => {
    setText((t) => (Number(t) === n || n === undefined ? t : String(n)));
  }, [n]);
  const ranking = value.top_n_metric && chosen.includes(value.top_n_metric) ? value.top_n_metric : (chosen[0] ?? '');
  const label = (id: string) => metrics.find((m) => m.id === id)?.label ?? id;
  return (
    <fieldset className="report-top-n">
      <legend className="sr-only">Limit groups</legend>
      <label className="row">
        <input
          type="checkbox"
          checked={on}
          onChange={(e) => {
            setText(String(TOP_N_DEFAULT));
            onChange(withMain(value, e.target.checked ? TOP_N_DEFAULT : undefined));
          }}
        />
        Show only the top groups
      </label>
      {on && (
        <div className="report-top-n-inputs">
          <label className="report-inline-field">
            <span className="field-label">Show the top</span>
            <input
              className="input report-top-n-count"
              type="number"
              inputMode="numeric"
              min={1}
              max={TOP_N_MAX}
              aria-label="Number of groups"
              value={text}
              onChange={(e) => {
                setText(e.target.value);
                const v = Math.round(Number(e.target.value));
                if (e.target.value.trim() && Number.isFinite(v) && v >= 1) onChange(withMain(value, Math.min(v, TOP_N_MAX)));
              }}
              onBlur={() => setText(String(n))}
            />
          </label>
          <label className="report-inline-field">
            <span className="field-label">by</span>
            <select
              className="input"
              aria-label="Rank groups by"
              value={ranking}
              onChange={(e) => onChange({ top_n_metric: e.target.value })}
            >
              {chosen.map((m) => (
                <option key={m} value={m}>
                  {label(m)}
                </option>
              ))}
            </select>
          </label>
        </div>
      )}
      {on && <p className="field-hint">Smaller groups are combined into one “Other” row.</p>}
    </fieldset>
  );
}
