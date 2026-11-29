/**
 * Settings of the operations report types: provider SLA targets, the
 * model migration (models and change date) and the unused-credentials
 * threshold. Shown only when the report includes the matching section.
 */
import type { ReportDefinition, ReportOptions } from '../../lib/reports';
import { zonedDate, zonedMidnight } from '../../lib/reportPeriods';
import { FilterPicker } from './FilterPicker';
import './builder.css';

/** Section families only administrators may run, for the whole organization. */
export const ADMIN_ONLY_SECTIONS = ['security', 'credentials'];
export const SLA_DEFAULTS = { availability_percent: 99.5, latency_p95_ms: 10000 };
export const STALE_DAYS_DEFAULT = 30;
export const STALE_DAYS_MAX = 3650;

type OpsFields = Pick<ReportDefinition, 'sections' | 'template' | 'scope' | 'timezone' | 'sla' | 'migration' | 'credentials'>;

/** The section families a definition runs: its sections, else its template. */
export function reportFamilies(d: Pick<ReportDefinition, 'sections' | 'template'>): string[] {
  return d.sections?.length ? d.sections : d.template ? [d.template] : [];
}

/** True when the definition includes an administrator-only section. */
export function adminOnly(d: Pick<ReportDefinition, 'sections' | 'template'>): boolean {
  return reportFamilies(d).some((f) => ADMIN_ONLY_SECTIONS.includes(f));
}

/** What keeps the operations settings from running ('' when nothing). */
export function opsProblem(d: OpsFields): string {
  const families = reportFamilies(d);
  if (adminOnly(d) && d.scope !== 'organization')
    return 'Security and credential reports cover the whole organization. Choose Organization scope.';
  if (families.includes('provider_sla') && d.sla) {
    const a = d.sla.availability_percent;
    const l = d.sla.latency_p95_ms;
    if (a !== undefined && !(Number.isFinite(a) && a > 0 && a <= 100))
      return 'Enter an availability target above 0 and up to 100%.';
    if (l !== undefined && !(Number.isFinite(l) && l > 0 && l <= 3_600_000)) return 'Enter a latency target above 0 ms.';
  }
  if (families.includes('migration')) {
    const m = d.migration;
    if (!m?.from_model || !m.to_model || !m.change_at)
      return 'Choose the model you moved from, the model you moved to and the change date.';
    if (m.from_model === m.to_model) return 'Choose two different models for the migration.';
  }
  if (families.includes('credentials') && d.credentials?.stale_days !== undefined) {
    const n = d.credentials.stale_days;
    if (!(Number.isInteger(n) && n >= 1 && n <= STALE_DAYS_MAX))
      return `Enter a whole number of days from 1 to ${STALE_DAYS_MAX.toLocaleString('en-US')}.`;
  }
  return '';
}

function numberOrUndefined(text: string): number | undefined {
  return text.trim() === '' ? undefined : Number(text);
}

export function OpsSettings({
  value,
  options,
  scope,
  teamId,
  onChange,
}: {
  value: OpsFields;
  options?: ReportOptions;
  scope: string;
  teamId: string;
  onChange: (patch: Partial<ReportDefinition>) => void;
}) {
  const families = reportFamilies(value);
  const sla = families.includes('provider_sla');
  const migration = families.includes('migration');
  const credentials = families.includes('credentials');
  if (!sla && !migration && !credentials) return null;
  const m = value.migration ?? { from_model: '', to_model: '', change_at: '' };
  const setMigration = (patch: Partial<typeof m>) => onChange({ migration: { ...m, ...patch } });
  const changeDate = m.change_at ? zonedDate(m.change_at, value.timezone) : '';
  return (
    <div className="stack report-ops-settings">
      {sla && (
        <fieldset className="report-ops-fieldset">
          <legend>Provider targets</legend>
          <div className="report-ops-inputs">
            <label className="field">
              <span className="field-label">Availability target (%)</span>
              <input
                className="input"
                type="number"
                inputMode="decimal"
                min={0}
                max={100}
                step="0.1"
                value={value.sla?.availability_percent ?? ''}
                placeholder={String(SLA_DEFAULTS.availability_percent)}
                onChange={(e) => onChange({ sla: { ...value.sla, availability_percent: numberOrUndefined(e.target.value) } })}
              />
            </label>
            <label className="field">
              <span className="field-label">95th-percentile latency target (ms)</span>
              <input
                className="input"
                type="number"
                inputMode="numeric"
                min={1}
                value={value.sla?.latency_p95_ms ?? ''}
                placeholder={String(SLA_DEFAULTS.latency_p95_ms)}
                onChange={(e) => onChange({ sla: { ...value.sla, latency_p95_ms: numberOrUndefined(e.target.value) } })}
              />
            </label>
          </div>
          <p className="field-hint">Providers that miss either target are flagged, overall and day by day.</p>
        </fieldset>
      )}
      {migration && (
        <fieldset className="report-ops-fieldset">
          <legend>Model change</legend>
          {options ? (
            <div className="report-ops-inputs">
              <FilterPicker
                id="model"
                label="Moved from"
                inputLabel="Model moved from"
                options={options}
                scope={scope}
                teamId={teamId}
                values={m.from_model ? [m.from_model] : []}
                onChange={(v) => setMigration({ from_model: v[v.length - 1] ?? '' })}
              />
              <FilterPicker
                id="model"
                label="Moved to"
                inputLabel="Model moved to"
                options={options}
                scope={scope}
                teamId={teamId}
                values={m.to_model ? [m.to_model] : []}
                onChange={(v) => setMigration({ to_model: v[v.length - 1] ?? '' })}
              />
            </div>
          ) : (
            <p className="field-hint">Loading models…</p>
          )}
          <label className="field">
            <span className="field-label">Change date</span>
            <input
              className="input"
              type="date"
              aria-label="Change date"
              value={changeDate}
              onChange={(e) => setMigration({ change_at: zonedMidnight(e.target.value, value.timezone) })}
            />
          </label>
          <p className="field-hint">
            The report period is split at the start of this day: before it for the old model, after it for the new one. Choose a
            period that includes the date.
          </p>
        </fieldset>
      )}
      {credentials && (
        <fieldset className="report-ops-fieldset">
          <legend>Unused credentials</legend>
          <label className="field">
            <span className="field-label">Not used in (days)</span>
            <input
              className="input report-top-n-count"
              type="number"
              inputMode="numeric"
              min={1}
              max={STALE_DAYS_MAX}
              value={value.credentials?.stale_days ?? ''}
              placeholder={String(STALE_DAYS_DEFAULT)}
              onChange={(e) => onChange({ credentials: { stale_days: numberOrUndefined(e.target.value) } })}
            />
          </label>
          <p className="field-hint">Credentials never used are always listed.</p>
        </fieldset>
      )}
    </div>
  );
}
