/**
 * Options for the spend forecast and chargeback sections (definition.finance).
 * Shown only when the report includes one of those sections. Inputs keep
 * whatever the person types and write only valid values, so a half-typed
 * number never reaches the server.
 */
import { useEffect, useState } from 'react';
import { Field } from '../ui';
import type { FinanceOptions, ReportDefinition } from '../../lib/reports';
import type { ChipOption } from './ChipSelect';
import './finance.css';

export const FINANCE_TREND_DAYS = 7;
export const FINANCE_AT_RISK_PERCENT = 100;
export const FINANCE_BILL_TO_MAX = 120;
export const FINANCE_NOTE_MAX = 1000;
const ALLOCATIONS = ['cost_center', 'project', 'team'] as const;
const LINE_ITEMS = ['model', 'user', 'provider', 'model_family', 'client_app', 'service_token', 'project', 'cost_center', 'team'];
const FALLBACK_LABELS: Record<string, string> = {
  cost_center: 'Cost center',
  project: 'Project',
  team: 'Team',
  model: 'Model',
  user: 'Person',
  provider: 'Provider',
  model_family: 'Model family',
  client_app: 'Application',
  service_token: 'Service credential',
};

type FinanceFields = Pick<ReportDefinition, 'finance' | 'sections' | 'dimensions'>;

export function hasForecast(d: Pick<ReportDefinition, 'sections'>) {
  return d.sections.includes('forecast');
}
export function hasChargeback(d: Pick<ReportDefinition, 'sections'>) {
  return d.sections.includes('chargeback');
}
export function allocateBy(f?: FinanceOptions) {
  return f?.allocate_by || 'cost_center';
}
export function lineItems(f?: FinanceOptions) {
  return f?.line_items || 'model';
}

/** A plain sentence for an invalid finance option, or ''. */
export function financeProblem(d: FinanceFields): string {
  const f = d.finance;
  if (!f) return '';
  if (f.trend_days !== undefined && (!Number.isInteger(f.trend_days) || f.trend_days < 1 || f.trend_days > 90))
    return 'Recent trend must be between 1 and 90 days.';
  if (f.at_risk_percent !== undefined && !(f.at_risk_percent >= 1 && f.at_risk_percent <= 1000))
    return 'The at-risk level must be between 1% and 1000%.';
  if (f.line_items && f.line_items !== 'none' && f.line_items === allocateBy(f))
    return 'Choose line items that differ from how spend is allocated.';
  if ((f.bill_to ?? '').length > FINANCE_BILL_TO_MAX) return `“Bill to” can be at most ${FINANCE_BILL_TO_MAX} characters.`;
  if ((f.note ?? '').length > FINANCE_NOTE_MAX) return `The statement note can be at most ${FINANCE_NOTE_MAX} characters.`;
  return '';
}

function NumberField({
  label,
  hint,
  value,
  min,
  max,
  onValue,
}: {
  label: string;
  hint: string;
  value: number;
  min: number;
  max: number;
  onValue: (v: number) => void;
}) {
  const [text, setText] = useState(String(value));
  useEffect(() => {
    setText((t) => (Number(t) === value ? t : String(value)));
  }, [value]);
  return (
    <Field label={label} hint={hint}>
      <input
        className="input report-finance-number"
        type="number"
        inputMode="numeric"
        min={min}
        max={max}
        aria-label={label}
        value={text}
        onChange={(e) => {
          setText(e.target.value);
          const v = Math.round(Number(e.target.value));
          if (e.target.value.trim() && Number.isFinite(v) && v >= min && v <= max) onValue(v);
        }}
        onBlur={() => setText(String(value))}
      />
    </Field>
  );
}

export function FinanceControls({
  value,
  dimensions,
  onChange,
}: {
  value: FinanceFields;
  dimensions: ChipOption[];
  onChange: (patch: Partial<ReportDefinition>) => void;
}) {
  const forecast = hasForecast(value);
  const chargeback = hasChargeback(value);
  if (!forecast && !chargeback) return null;
  const f = value.finance ?? {};
  const set = (patch: Partial<FinanceOptions>, extra: Partial<ReportDefinition> = {}) =>
    onChange({ finance: { ...f, ...patch }, ...extra });
  const name = (id: string) => FALLBACK_LABELS[id] ?? dimensions.find((d) => d.id === id)?.label ?? id;
  const alloc = allocateBy(f);
  const line = lineItems(f);
  return (
    <div className="report-finance stack">
      {forecast && (
        <fieldset className="report-finance-group">
          <legend>Spend forecast</legend>
          <div className="report-finance-grid">
            <NumberField
              label="Recent trend (days)"
              hint="The high and low projections use the average so far and the rate over these last days."
              value={f.trend_days ?? FINANCE_TREND_DAYS}
              min={1}
              max={90}
              onValue={(v) => set({ trend_days: v })}
            />
            <NumberField
              label="Flag a budget at risk at (% of budget)"
              hint="A budget is at risk when the high projection reaches this share of it."
              value={f.at_risk_percent ?? FINANCE_AT_RISK_PERCENT}
              min={1}
              max={1000}
              onValue={(v) => set({ at_risk_percent: v })}
            />
          </div>
        </fieldset>
      )}
      {chargeback && (
        <fieldset className="report-finance-group">
          <legend>Chargeback</legend>
          <div className="report-finance-grid">
            <Field label="Allocate spend by">
              <select
                className="input"
                aria-label="Allocate spend by"
                value={alloc}
                onChange={(e) => {
                  const next = e.target.value as (typeof ALLOCATIONS)[number];
                  // The main table follows the allocation when it showed the old one.
                  const follow = value.dimensions.length === 1 && value.dimensions[0] === alloc;
                  set(
                    { allocate_by: next, ...(line === next ? { line_items: 'model' } : {}) },
                    follow ? { dimensions: [next] } : {},
                  );
                }}
              >
                {ALLOCATIONS.map((id) => (
                  <option key={id} value={id}>
                    {name(id)}
                  </option>
                ))}
              </select>
            </Field>
            <Field label="Line items">
              <select
                className="input"
                aria-label="Line items"
                value={line}
                onChange={(e) => set({ line_items: e.target.value })}
              >
                <option value="none">None (one line each)</option>
                {LINE_ITEMS.filter((id) => id !== alloc).map((id) => (
                  <option key={id} value={id}>
                    {name(id)}
                  </option>
                ))}
              </select>
            </Field>
          </div>
          <label className="row report-finance-check">
            <input type="checkbox" checked={!f.hide_unallocated} onChange={(e) => set({ hide_unallocated: !e.target.checked })} />
            Show spend with no {name(alloc).toLowerCase()} as its own line
          </label>
          <Field label="Bill to" hint="Printed at the top of the PDF statement.">
            <input
              className="input"
              aria-label="Bill to"
              maxLength={FINANCE_BILL_TO_MAX}
              value={f.bill_to ?? ''}
              onChange={(e) => set({ bill_to: e.target.value.replace(/[\r\n\t]/g, ' ') })}
            />
          </Field>
          <Field label="Note on the statement" hint="Printed under the totals, for example payment terms.">
            <textarea
              className="input"
              aria-label="Note on the statement"
              rows={3}
              maxLength={FINANCE_NOTE_MAX}
              value={f.note ?? ''}
              onChange={(e) => set({ note: e.target.value.replace(/\r\n?/g, '\n').replace(/\t/g, ' ') })}
            />
          </Field>
        </fieldset>
      )}
    </div>
  );
}
