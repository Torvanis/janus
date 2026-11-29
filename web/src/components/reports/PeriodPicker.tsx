/**
 * Period presets plus one date-range control for custom dates. Custom dates
 * are whole days in the report timezone: "From" starts at its local
 * midnight and "To" is included, so the server gets [From 00:00, To+1 00:00).
 */
import { useId } from 'react';
import type { ReportDefinition, ReportPeriod } from '../../lib/reports';
import { PERIOD_PRESETS, addDays, dayRange, isZonedMidnight, rangeDays, safeZone, zonedDate } from '../../lib/reportPeriods';
import './builder.css';

type PeriodFields = Pick<ReportDefinition, 'period' | 'start' | 'end' | 'source_period' | 'timezone'>;

/** The patch that switches a definition to a period; Custom starts as the last 7 whole days. */
export function periodPatch(period: ReportPeriod, d: PeriodFields, now = Date.now()): Partial<ReportDefinition> {
  if (period !== 'custom') return { period, start: '', end: '', source_period: undefined };
  const tz = safeZone(d.timezone);
  const today = zonedDate(now, tz);
  return { period, source_period: undefined, ...dayRange(addDays(today, -6), today, tz) };
}

/** Keep custom whole days on the same calendar dates when the report timezone changes. */
export function retimePatch(d: PeriodFields, timezone: string): Partial<ReportDefinition> {
  const before = safeZone(d.timezone);
  const after = safeZone(timezone);
  if (d.period !== 'custom' || !d.start || !d.end || before === after) return { timezone };
  if (!isZonedMidnight(d.start, before) || !isZonedMidnight(d.end, before)) return { timezone };
  const { from, to } = rangeDays(d.start, d.end, before);
  return { timezone, ...dayRange(from, to, after) };
}

function readable(iso: string, tz: string) {
  return new Date(iso).toLocaleString('en-US', { timeZone: tz, dateStyle: 'medium', timeStyle: 'short' });
}

export function PeriodPicker({ value, onChange }: { value: PeriodFields; onChange: (patch: Partial<ReportDefinition>) => void }) {
  const hintId = useId();
  const tz = safeZone(value.timezone);
  const { from, to } = rangeDays(value.start, value.end, tz);
  // A frozen run interval may start or end mid-day; say so instead of rounding silently.
  const partial =
    value.period === 'custom' &&
    ((!!value.start && !isZonedMidnight(value.start, tz)) || (!!value.end && !isZonedMidnight(value.end, tz)));
  const setDays = (nextFrom: string, nextTo: string) => onChange({ ...dayRange(nextFrom, nextTo, tz), source_period: undefined });
  return (
    <div className="report-period">
      <label className="field">
        <span className="field-label">Period</span>
        <select
          id="report-period"
          className="input"
          aria-label="Period"
          value={value.period}
          onChange={(e) => onChange(periodPatch(e.target.value as ReportPeriod, value))}
        >
          {PERIOD_PRESETS.map((p) => (
            <option key={p.id} value={p.id}>
              {p.label}
            </option>
          ))}
          {!PERIOD_PRESETS.some((p) => p.id === value.period) && (
            <option value={value.period}>No longer available ({value.period})</option>
          )}
        </select>
      </label>
      {value.period === 'custom' && (
        <fieldset className="report-date-range" aria-describedby={hintId}>
          <legend>Dates</legend>
          <div className="report-date-range-inputs">
            <label className="field">
              <span className="field-label">From</span>
              <input
                className="input"
                type="date"
                aria-label="From"
                value={from}
                max={to || undefined}
                onChange={(e) => setDays(e.target.value, to)}
              />
            </label>
            <label className="field">
              <span className="field-label">To</span>
              <input
                className="input"
                type="date"
                aria-label="To"
                value={to}
                min={from || undefined}
                onChange={(e) => setDays(from, e.target.value)}
              />
            </label>
          </div>
          <p className="field-hint" id={hintId}>
            Whole days in {tz}, both days included.
            {partial && value.start && value.end
              ? ` This copy runs from ${readable(value.start, tz)} to ${readable(value.end, tz)}; changing a date uses whole days.`
              : ''}
          </p>
        </fieldset>
      )}
    </div>
  );
}
