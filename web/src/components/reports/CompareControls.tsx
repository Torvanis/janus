/**
 * Comparison settings: on/off, what to compare with (the period just before,
 * the same period last year, or custom dates) and the size of change worth
 * marking. Custom dates are whole days in the report timezone, like the
 * period picker.
 */
import { useId } from 'react';
import type { CompareTo, ReportDefinition } from '../../lib/reports';
import { COMPARE_CHOICES } from '../../lib/reportCompare';
import { addDays, dayRange, rangeDays, safeZone, zonedDate } from '../../lib/reportPeriods';
import './builder.css';

type CompareFields = Pick<
  ReportDefinition,
  'compare' | 'compare_to' | 'compare_start' | 'compare_end' | 'compare_highlight_percent' | 'timezone' | 'start'
>;

/** The patch that switches the baseline; custom starts as the 7 days before the report. */
export function comparePatch(to: CompareTo, d: CompareFields, now = Date.now()): Partial<ReportDefinition> {
  if (to !== 'custom') return { compare_to: to === 'previous_period' ? '' : to, compare_start: '', compare_end: '' };
  const tz = safeZone(d.timezone);
  const anchor = d.start ? zonedDate(d.start, tz) : zonedDate(now, tz);
  return { compare_to: 'custom', ...renamed(dayRange(addDays(anchor, -7), addDays(anchor, -1), tz)) };
}

function renamed(r: { start: string; end: string }) {
  return { compare_start: r.start, compare_end: r.end };
}

export function CompareControls({
  value,
  onChange,
}: {
  value: CompareFields;
  onChange: (patch: Partial<ReportDefinition>) => void;
}) {
  const hintId = useId();
  const tz = safeZone(value.timezone);
  const to: CompareTo = (value.compare_to || 'previous_period') as CompareTo;
  const { from, to: until } = rangeDays(value.compare_start, value.compare_end, tz);
  const setDays = (a: string, b: string) => onChange(renamed(dayRange(a, b, tz)));
  return (
    <fieldset className="report-compare">
      <legend>Comparison</legend>
      <label className="row">
        <input
          type="checkbox"
          checked={value.compare}
          onChange={(e) =>
            onChange(
              e.target.checked ? { compare: true } : { compare: false, compare_to: '', compare_start: '', compare_end: '' },
            )
          }
        />
        Compare with another period
      </label>
      {value.compare && (
        <div className="report-compare-body">
          <label className="field">
            <span className="field-label">Compare with</span>
            <select
              className="input"
              aria-label="Compare with"
              value={to}
              onChange={(e) => onChange(comparePatch(e.target.value as CompareTo, value))}
            >
              {COMPARE_CHOICES.map((c) => (
                <option key={c.id} value={c.id}>
                  {c.label}
                </option>
              ))}
            </select>
          </label>
          {to === 'custom' && (
            <div className="report-date-range-inputs">
              <label className="field">
                <span className="field-label">Compare from</span>
                <input
                  className="input"
                  type="date"
                  aria-label="Compare from"
                  value={from}
                  max={until || undefined}
                  onChange={(e) => setDays(e.target.value, until)}
                />
              </label>
              <label className="field">
                <span className="field-label">Compare to</span>
                <input
                  className="input"
                  type="date"
                  aria-label="Compare to"
                  value={until}
                  min={from || undefined}
                  onChange={(e) => setDays(from, e.target.value)}
                />
              </label>
            </div>
          )}
          <label className="field report-compare-threshold">
            <span className="field-label">Mark changes of at least</span>
            <span className="report-compare-threshold-input">
              <input
                className="input"
                type="number"
                inputMode="decimal"
                min="0"
                max="10000"
                step="any"
                aria-describedby={hintId}
                aria-label="Mark changes of at least (%)"
                value={value.compare_highlight_percent || ''}
                placeholder="Off"
                onChange={(e) => onChange({ compare_highlight_percent: e.target.value === '' ? 0 : Number(e.target.value) })}
              />
              <span aria-hidden="true">%</span>
            </span>
          </label>
          <p className="field-hint" id={hintId}>
            {to === 'same_period_last_year'
              ? 'Uses the same dates one year earlier. February 29 is compared with February 28.'
              : to === 'custom'
                ? `Whole days in ${tz}, both days included.`
                : 'Uses the period just before, of the same length or calendar unit.'}{' '}
            Each table row shows the earlier value and the change. Rows that change by at least this much get an up or down mark.
          </p>
        </div>
      )}
    </fieldset>
  );
}
