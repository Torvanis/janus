/**
 * "Calculated columns" in the report builder: up to ten columns computed from
 * the report's metrics with a short formula (cost_usd / requests). The
 * server checks each formula as you type and computes the values after the
 * report runs; nothing here evaluates a formula.
 *
 * Also the pivot default: a report grouped by exactly two things can open
 * its data table as a pivot table.
 */
import { useEffect, useId, useRef, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { ReportDefinition } from '../../lib/reports';
import {
  CALC_EXPRESSION_MAX,
  CALC_LABEL_MAX,
  CALC_MAX,
  CALC_UNITS,
  checkCalculated,
  fieldErrors,
  insertMetric,
  newCalculated,
  unitPreview,
  type CalcFieldError,
  type CalcUnit,
  type CalculatedField,
  type PivotSpec,
} from '../../lib/reportCalc';
import type { ChipOption } from './ChipSelect';
import './builder.css';

/** Wait this long after the last keystroke before asking the server. */
export const CALC_CHECK_DEBOUNCE_MS = 400;

type CalcFields = Pick<ReportDefinition, 'calculated' | 'metrics' | 'pivot' | 'dimensions'>;

/**
 * Checks the draft's calculated columns after edits settle. `problem` is a
 * one-line reason to hold Generate and Save while a column is invalid.
 */
export function useCalcCheck(calculated: CalculatedField[] | undefined, metrics: string[]) {
  const list = calculated ?? [];
  const key = list.length ? JSON.stringify([list, metrics]) : '';
  const [settled, setSettled] = useState(key);
  useEffect(() => {
    const t = window.setTimeout(() => setSettled(key), CALC_CHECK_DEBOUNCE_MS);
    return () => window.clearTimeout(t);
  }, [key]);
  const query = useQuery({
    queryKey: ['reports', 'calc-check', settled],
    queryFn: () => {
      const [c, m] = JSON.parse(settled) as [CalculatedField[], string[]];
      return checkCalculated(c, m);
    },
    enabled: !!settled,
    staleTime: 60_000,
    retry: false,
  });
  const current = !!key && settled === key && !!query.data;
  const errors: CalcFieldError[] = current ? (query.data?.field_errors ?? []) : [];
  const first = errors[0];
  return {
    errors,
    checking: !!key && (!current || query.isFetching),
    problem: first ? (first.index >= 0 ? `Calculated column ${first.index + 1}: ${first.message}` : first.message) : '',
  };
}

function Column({
  index,
  field,
  errors,
  metrics,
  chosen,
  onChange,
  onRemove,
  onAddMetric,
}: {
  index: number;
  field: CalculatedField;
  errors: Partial<Record<CalcFieldError['field'], string>>;
  metrics: ChipOption[];
  chosen: string[];
  onChange: (patch: Partial<CalculatedField>) => void;
  onRemove: () => void;
  onAddMetric: (id: string) => void;
}) {
  const id = useId();
  const formula = useRef<HTMLInputElement>(null);
  const n = index + 1;
  const describe = (...ids: (string | false)[]) => ids.filter(Boolean).join(' ') || undefined;
  return (
    <fieldset className="report-calc-column">
      <legend>Column {n}</legend>
      <label className="report-calc-field">
        <span className="field-label">Name</span>
        <input
          className="input"
          value={field.label}
          maxLength={CALC_LABEL_MAX}
          placeholder="Cost per request"
          aria-invalid={!!errors.label || undefined}
          aria-describedby={describe(!!errors.label && `${id}-label`)}
          onChange={(e) => onChange({ label: e.target.value })}
        />
      </label>
      {errors.label && (
        <p className="field-error" id={`${id}-label`}>
          {errors.label}
        </p>
      )}
      <label className="report-calc-field">
        <span className="field-label">Formula</span>
        <input
          ref={formula}
          className="input report-calc-formula"
          value={field.expression}
          maxLength={CALC_EXPRESSION_MAX}
          placeholder="cost_usd / requests"
          spellCheck={false}
          autoCapitalize="off"
          autoCorrect="off"
          inputMode="text"
          aria-invalid={!!errors.expression || undefined}
          aria-describedby={describe(`${id}-formula-hint`, !!errors.expression && `${id}-formula`)}
          onChange={(e) => onChange({ expression: e.target.value })}
        />
      </label>
      {errors.expression && (
        <p className="field-error" id={`${id}-formula`}>
          {errors.expression}
        </p>
      )}
      <p className="field-hint" id={`${id}-formula-hint`}>
        Use metric names, numbers, + - * / and parentheses. min, max and abs also work.
      </p>
      <div className="report-calc-row">
        <label className="report-calc-field">
          <span className="field-label">Insert metric</span>
          <select
            className="input"
            aria-label={`Insert a metric into the formula of column ${n}`}
            value=""
            onChange={(e) => {
              const metric = e.target.value;
              if (!metric) return;
              const el = formula.current;
              const start = el?.selectionStart ?? field.expression.length;
              const end = el?.selectionEnd ?? start;
              const next = insertMetric(field.expression, metric, start, end);
              onChange({ expression: next.text });
              if (!chosen.includes(metric)) onAddMetric(metric);
              window.requestAnimationFrame(() => {
                el?.focus();
                el?.setSelectionRange(next.cursor, next.cursor);
              });
            }}
          >
            <option value="">Choose…</option>
            {metrics.map((m) => (
              <option key={m.id} value={m.id}>
                {m.label} ({m.id}){chosen.includes(m.id) ? '' : ' — adds it to the report'}
              </option>
            ))}
          </select>
        </label>
        <label className="report-calc-field">
          <span className="field-label">Shows as</span>
          <select
            className="input"
            value={field.unit}
            aria-describedby={`${id}-unit`}
            onChange={(e) => onChange({ unit: e.target.value as CalcUnit })}
          >
            {CALC_UNITS.map((u) => (
              <option key={u.id} value={u.id}>
                {u.label}
              </option>
            ))}
          </select>
        </label>
      </div>
      <p className="field-hint" id={`${id}-unit`}>
        {errors.unit ?? unitPreview(field.unit)}
      </p>
      {errors.key && <p className="field-error">{errors.key}</p>}
      <button type="button" className="btn btn-ghost report-calc-remove" onClick={onRemove}>
        Remove column {n}
      </button>
    </fieldset>
  );
}

export function CalculatedColumns({
  value,
  metrics,
  errors,
  checking,
  onChange,
}: {
  value: CalcFields;
  /** Every metric the user may pick (catalog order, with labels). */
  metrics: ChipOption[];
  errors: CalcFieldError[];
  checking?: boolean;
  onChange: (patch: Partial<ReportDefinition>) => void;
}) {
  const list = value.calculated ?? [];
  const listError = errors.find((e) => e.index === -1)?.message;
  const set = (next: CalculatedField[]) => {
    const patch: Partial<ReportDefinition> = { calculated: next.length ? next : undefined };
    // A pivot of a removed column falls back to the first metric.
    const pivot = value.pivot?.main;
    if (pivot?.metric.startsWith('calc_') && !next.some((f) => f.key === pivot.metric))
      patch.pivot = { ...value.pivot, main: { ...pivot, metric: value.metrics[0] ?? '' } };
    onChange(patch);
  };
  return (
    <section className="report-calc" aria-labelledby="report-calc-title">
      <h3 id="report-calc-title">Calculated columns</h3>
      <p className="secondary">
        Add columns computed from this report&apos;s metrics, such as cost per request (cost_usd / requests). Values are computed
        after the report runs, on every row and on the totals. A value that cannot be computed, such as a division by zero, shows
        as —.
      </p>
      {list.map((field, i) => (
        <Column
          key={i}
          index={i}
          field={field}
          errors={fieldErrors(errors, i)}
          metrics={metrics}
          chosen={value.metrics}
          onChange={(patch) => {
            // The key stays fixed, so renaming keeps saved views and pivots.
            const next = [...list];
            next[i] = { ...field, ...patch };
            set(next);
          }}
          onRemove={() => set(list.filter((_, j) => j !== i))}
          onAddMetric={(id) => onChange({ metrics: [...value.metrics, id] })}
        />
      ))}
      {listError && <p className="field-error">{listError}</p>}
      <div className="row">
        <button
          type="button"
          className="btn"
          disabled={list.length >= CALC_MAX}
          onClick={() => set([...list, newCalculated(list)])}
        >
          Add calculated column
        </button>
        {checking && list.length > 0 && (
          <span className="secondary" role="status">
            Checking formulas…
          </span>
        )}
      </div>
      {list.length >= CALC_MAX && <p className="field-hint">Up to {CALC_MAX} calculated columns.</p>}
    </section>
  );
}

/**
 * "Open as a pivot table": for a report grouped by exactly two things, the
 * reader opens the data table as rows by columns of one value, and
 * spreadsheet downloads add a Pivot sheet.
 */
export function PivotDefault({
  value,
  dimensions,
  values,
  onChange,
}: {
  value: CalcFields;
  dimensions: ChipOption[];
  /** Metrics and calculated columns of the report. */
  values: ChipOption[];
  onChange: (patch: Partial<ReportDefinition>) => void;
}) {
  if (value.dimensions.length !== 2) return null;
  const [a, b] = value.dimensions as [string, string];
  const spec = value.pivot?.main;
  const label = (id: string) => dimensions.find((d) => d.id === id)?.label ?? id;
  const metric = spec && values.some((v) => v.id === spec.metric) ? spec.metric : (values[0]?.id ?? '');
  const write = (main: PivotSpec) => onChange({ pivot: { ...(value.pivot ?? {}), main } });
  return (
    <fieldset className="report-top-n report-pivot-default">
      <legend className="sr-only">Pivot table</legend>
      <label className="row">
        <input
          type="checkbox"
          checked={!!spec}
          onChange={(e) => {
            if (e.target.checked) write({ rows: a, columns: b, metric });
            else {
              const rest = { ...(value.pivot ?? {}) };
              delete rest.main;
              onChange({ pivot: Object.keys(rest).length ? rest : undefined });
            }
          }}
        />
        Open the data as a pivot table
      </label>
      {spec && (
        <div className="report-top-n-inputs">
          <label className="report-inline-field">
            <span className="field-label">Rows</span>
            <select
              className="input"
              aria-label="Pivot rows"
              value={spec.rows === b ? b : a}
              onChange={(e) => write({ ...spec, rows: e.target.value, columns: e.target.value === a ? b : a, metric })}
            >
              <option value={a}>{label(a)}</option>
              <option value={b}>{label(b)}</option>
            </select>
          </label>
          <label className="report-inline-field">
            <span className="field-label">Value</span>
            <select
              className="input"
              aria-label="Pivot value"
              value={metric}
              onChange={(e) => write({ ...spec, metric: e.target.value })}
            >
              {values.map((v) => (
                <option key={v.id} value={v.id}>
                  {v.label}
                </option>
              ))}
            </select>
          </label>
        </div>
      )}
      {spec && (
        <p className="field-hint">
          Columns show {label(spec.columns)}: the 10 largest, with the rest combined into Other. Spreadsheet downloads add a Pivot
          sheet.
        </p>
      )}
    </fieldset>
  );
}
