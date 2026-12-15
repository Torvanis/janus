import {
  Children,
  cloneElement,
  isValidElement,
  useState,
  useEffect,
  useRef,
  useSyncExternalStore,
  type ComponentProps,
  type ReactNode,
} from 'react';
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Link, useSearchParams } from 'react-router-dom';
import { ReportResultView } from './ReportResultView';
import { useMe, useLocalOnly } from '../app/session';
import { api, ApiError } from '../lib/api';
import { AsyncSection, Field as BaseField } from '../components/ui';
import {
  activeRun,
  durationSeconds,
  fixLabel,
  formatDuration,
  formatEstimate,
  exactPrecisionAllowed,
  formatRowsRead,
  formatTimeLeft,
  progressPercent,
  runPhase,
  runPollInterval,
  runProgressText,
  runStatusLabel,
  type ReportEstimate,
  type ReportFix,
  type ReportRunPage,
  type ReportBudget,
  type ReportSchedule,
  type ReportRun,
  isCostMetric,
  type Catalog,
  type ReportDefinition,
  type SavedReport,
  type ReportOptions,
  type ReportParameterValues,
} from '../lib/reports';
import { compareProblem } from '../lib/reportCompare';
import { CompareControls } from '../components/reports/CompareControls';
import {
  ParameterControls,
  ParameterFields,
  ParameterPrompt,
  describeParameterValues,
  initialParameterValues,
  parameterValuesProblem,
  parametersProblem,
} from '../components/reports/ParameterPrompt';
import './reports.css';
import { ConfirmAction } from '../components/ConfirmAction';
import { SavedReportActions } from '../components/reports/SavedReportActions';
import { Collection } from '../components/Collection';
import { ChipSelect, GroupingChips } from '../components/reports/ChipSelect';
import { PeriodPicker, retimePatch } from '../components/reports/PeriodPicker';
import { ReportPreview, useReportPreview } from '../components/reports/ReportPreview';
import { FilterPicker } from '../components/reports/FilterPicker';
import { DeliveryFields, ScheduleDeliveryPanel } from '../components/reports/ScheduleDelivery';
import { SharedRunNote, SharedWithMe, ShareRunButton } from '../components/reports/ShareRun';
import { DrillCrumbs } from '../components/reports/DrillActions';
import { nextDimensionChoices, requestLogLink, type DrillTarget } from '../lib/reportDrill';
import {
  deliveryKey,
  describeDelivery,
  emptyDelivery,
  getDeliveryOptions,
  normalizeDelivery,
  normalizeOptions,
  type ReportShare,
} from '../lib/reportDelivery';
import { TopNControl } from '../components/reports/TopNControl';
import { CalculatedColumns, PivotDefault, useCalcCheck } from '../components/reports/CalculatedColumns';
import { FinanceControls, financeProblem } from '../components/reports/FinanceControls';
import { OpsSettings, opsProblem, reportFamilies } from '../components/reports/OpsSettings';
import { PublishTemplateDialog, TemplateGallery, type TemplateStart } from '../components/reports/TemplateGallery';
import { duplicateDefinition, type OrgTemplate } from '../lib/reportGallery';
// Keep native control names independent of wrapped options and hint text.
function Field({ children, label, ...props }: ComponentProps<typeof BaseField>) {
  return (
    <BaseField {...props} label={label}>
      {Children.map(children, (child) =>
        typeof label === 'string' &&
        isValidElement<{ 'aria-label'?: string }>(child) &&
        (child.type === 'select' || child.type === 'input' || child.type === 'textarea') &&
        child.props['aria-label'] === undefined
          ? cloneElement(child, { 'aria-label': label })
          : child,
      )}
    </BaseField>
  );
}
const ROOT = '/api/v1/reports';
const runStatus = runStatusLabel;
function readableDate(value?: string) {
  return value && Number.isFinite(Date.parse(value))
    ? new Date(value).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' })
    : 'Date unavailable';
}
const zone = () => Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
function localDate(iso?: string) {
  if (!iso) return '';
  const d = new Date(iso);
  if (!Number.isFinite(d.getTime())) return '';
  return new Date(d.getTime() - d.getTimezoneOffset() * 60000).toISOString().slice(0, 16);
}
function errorMessage(error: unknown) {
  return error instanceof ApiError
    ? `${error.message}${error.payload.reason ? ` — ${error.payload.reason}` : ''}`
    : error instanceof Error
      ? error.message
      : 'Request failed. Please try again.';
}
function Timezone({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  return (
    <Field label="Timezone">
      <input className="input" list="report-timezones" value={value} onChange={(e) => onChange(e.target.value)} />
      <datalist id="report-timezones">
        {[
          'UTC',
          'America/New_York',
          'America/Chicago',
          'America/Los_Angeles',
          'Europe/London',
          'Europe/Paris',
          'Asia/Tokyo',
          'Asia/Kolkata',
          'Australia/Sydney',
        ].map((z) => (
          <option key={z} value={z} />
        ))}
      </datalist>
    </Field>
  );
}
function validateDefinition(d: ReportDefinition) {
  if (!d.name.trim()) throw new Error('Enter a report name.');
  if (!d.metrics.length) throw new Error('Select at least one metric.');
  if (d.dimensions.length > 3) throw new Error('Choose at most three groupings.');
  try {
    new Intl.DateTimeFormat('en', { timeZone: d.timezone });
  } catch {
    throw new Error('Enter a valid IANA timezone.');
  }
  if (
    d.period === 'custom' &&
    (!d.start ||
      !d.end ||
      !Number.isFinite(Date.parse(d.start)) ||
      !Number.isFinite(Date.parse(d.end)) ||
      Date.parse(d.start) >= Date.parse(d.end))
  )
    throw new Error('Choose a start date on or before the end date.');
  if (!Number.isFinite(d.scenario_discount_percent) || d.scenario_discount_percent < 0 || d.scenario_discount_percent > 100)
    throw new Error('Hypothetical discount must be between 0 and 100.');
  if (d.precision === 'exact' && !exactPrecisionAllowed(d))
    throw new Error('Exact precision works only for periods up to 7 days. Choose Fast or a shorter period.');
  const comparison = compareProblem(d);
  if (comparison) throw new Error(comparison);
  const parameters = parametersProblem(d);
  if (parameters) throw new Error(parameters);
  const finance = financeProblem(d);
  if (finance) throw new Error(finance);
  for (const [i, f] of (d.calculated ?? []).entries()) {
    if (!f.label.trim()) throw new Error(`Calculated column ${i + 1}: enter a name.`);
    if (!f.expression.trim()) throw new Error(`Calculated column ${i + 1}: write a formula.`);
  }
  const ops = opsProblem(d);
  if (ops) throw new Error(ops);
  const pivot = d.pivot?.main;
  if (pivot && (d.dimensions.length !== 2 || !d.dimensions.includes(pivot.rows) || !d.dimensions.includes(pivot.columns)))
    throw new Error('A pivot table needs exactly two groupings. Add a grouping or turn off the pivot table.');
  if (pivot && !d.metrics.includes(pivot.metric) && !(d.calculated ?? []).some((f) => f.key === pivot.metric))
    throw new Error('Choose a value for the pivot table from the report’s metrics.');
}
function useReportTeams() {
  const me = useMe();
  const admin = me?.role === 'admin';
  const query = useQuery({
    queryKey: ['reports', 'admin-teams'],
    queryFn: () => api.get<{ teams: { id: string; name: string }[] }>('/api/v1/admin/teams'),
    enabled: admin,
  });
  const permitted = (me?.teams ?? []).filter((t) => admin || t.my_role === 'leader');
  const teams = admin
    ? Array.from(new Map([...permitted, ...(query.data?.teams ?? [])].map((t) => [t.id, t])).values())
    : permitted;
  return { teams, error: query.error, reload: query.refetch };
}
function nanoToDollars(value: number) {
  const n = BigInt(value);
  return `${n / 1000000000n}.${(n % 1000000000n).toString().padStart(9, '0')}`;
}
function dollarsToNano(value: string) {
  if (!/^\d+(?:\.\d{1,9})?$/.test(value)) throw new Error('Enter a non-negative USD amount with at most 9 decimal places.');
  const [whole, fraction = ''] = value.split('.');
  const nano = BigInt(whole!) * 1000000000n + BigInt(fraction.padEnd(9, '0'));
  if (nano > BigInt(Number.MAX_SAFE_INTEGER)) throw new Error('Amount exceeds the safely supported budget limit.');
  return Number(nano);
}
function Budgets() {
  const me = useMe();
  const admin = me?.role === 'admin';
  const { teams, error: teamError, reload: reloadTeams } = useReportTeams();
  const client = useQueryClient();
  const [editing, setEditing] = useState('');
  const [form, setForm] = useState({
    name: '',
    scope: 'user' as ReportBudget['scope'],
    subject_id: me?.id ?? '',
    amount: '',
    start: '',
    end: '',
  });
  const [notice, setNotice] = useState('');
  const query = useQuery({
    queryKey: ['reports', 'budgets'],
    queryFn: () => api.get<{ budgets: ReportBudget[] }>(`${ROOT}/budgets`),
  });
  const write = useMutation({
    mutationFn: async () => {
      if (!form.name.trim()) throw new Error('Enter a budget name.');
      const amount_nanousd = dollarsToNano(form.amount);
      if (
        !form.start ||
        !form.end ||
        !Number.isFinite(Date.parse(form.start)) ||
        !Number.isFinite(Date.parse(form.end)) ||
        Date.parse(form.start) >= Date.parse(form.end)
      )
        throw new Error('Budget start must be before budget end.');
      if (form.scope === 'organization' && !admin) throw new Error('Organization budgets require an administrator.');
      if (form.scope === 'team' && !teams.some((t) => t.id === form.subject_id)) throw new Error('Choose a team you lead.');
      const body = {
        name: form.name.trim(),
        scope: form.scope,
        subject_id: form.scope === 'user' ? (me?.id ?? '') : form.scope === 'organization' ? '' : form.subject_id,
        amount_nanousd,
        start: new Date(form.start).toISOString(),
        end: new Date(form.end).toISOString(),
      };
      return editing
        ? api.put<{ budget: ReportBudget }>(`${ROOT}/budgets/${encodeURIComponent(editing)}`, body)
        : api.post<{ budget: ReportBudget }>(`${ROOT}/budgets`, body);
    },
    onSuccess: () => {
      setNotice('Budget saved.');
      setEditing('');
      void client.invalidateQueries({ queryKey: ['reports', 'budgets'] });
    },
  });
  const remove = useMutation({
    mutationFn: (id: string) => api.del(`${ROOT}/budgets/${encodeURIComponent(id)}`),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: ['reports', 'budgets'] });
    },
  });
  return (
    <section className="card stack">
      <h2>Budgets</h2>
      {teamError && (
        <div role="alert">
          {errorMessage(teamError)}
          <button className="btn" onClick={() => void reloadTeams()}>
            Reload teams
          </button>
        </div>
      )}
      <p className="secondary">
        Non-enforcing planning targets, independent of quotas. Budgets do not block requests or change billing.
      </p>
      <form
        className="stack"
        onSubmit={(e) => {
          e.preventDefault();
          write.mutate();
        }}
      >
        <fieldset disabled={write.isPending} className="report-form-grid">
          <Field label="Budget name">
            <input className="input" value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} />
          </Field>
          <Field label="Budget scope">
            <select
              className="input"
              value={form.scope}
              onChange={(e) =>
                setForm({
                  ...form,
                  scope: e.target.value as ReportBudget['scope'],
                  subject_id: e.target.value === 'user' ? (me?.id ?? '') : '',
                })
              }
            >
              <option value="user">Only me</option>
              {teams.length > 0 && <option value="team">Team</option>}
              {admin && <option value="organization">Organization</option>}
            </select>
          </Field>
          {form.scope === 'team' && (
            <Field label="Budget team">
              <select
                className="input"
                value={form.subject_id}
                onChange={(e) => setForm({ ...form, subject_id: e.target.value })}
              >
                <option value="">Choose a team</option>
                {teams.map((t) => (
                  <option key={t.id} value={t.id}>
                    {t.name}
                  </option>
                ))}
                {form.subject_id && !teams.some((t) => t.id === form.subject_id) && (
                  <option value={form.subject_id} disabled>
                    Unavailable team
                  </option>
                )}
              </select>
            </Field>
          )}
          <Field label="Amount (USD)">
            <input
              className="input"
              inputMode="decimal"
              value={form.amount}
              onChange={(e) => setForm({ ...form, amount: e.target.value })}
            />
          </Field>
          <Field label="Budget start">
            <input
              className="input"
              type="datetime-local"
              value={form.start}
              onChange={(e) => setForm({ ...form, start: e.target.value })}
            />
          </Field>
          <Field label="Budget end">
            <input
              className="input"
              type="datetime-local"
              value={form.end}
              onChange={(e) => setForm({ ...form, end: e.target.value })}
            />
          </Field>
        </fieldset>
        <p className="field-hint">Date inputs use your device timezone ({zone()}).</p>
        {(write.error || remove.error) && <p role="alert">{errorMessage(write.error || remove.error)}</p>}
        {notice && <p role="status">{notice}</p>}
        <div className="row">
          <button className="btn btn-primary" disabled={write.isPending}>
            {editing ? 'Update budget' : 'Create budget'}
          </button>
          {editing && (
            <button
              className="btn"
              type="button"
              onClick={() => {
                setEditing('');
                setForm({ ...form, name: '', amount: '' });
              }}
            >
              Cancel budget edit
            </button>
          )}
        </div>
      </form>
      <AsyncSection query={query}>
        {(data) => (
          <>
            {!data.budgets.length && <p>No budgets yet.</p>}
            <Collection
              name="Planning budgets"
              rows={data.budgets}
              rowKey={(b) => b.id}
              columns={[
                {
                  id: 'name',
                  label: 'Name / details',
                  value: (b) => b.name,
                  render: (b) => (
                    <div>
                      <h3>{b.name}</h3>
                      <p>
                        {b.scope === 'user'
                          ? 'Personal'
                          : b.scope === 'organization'
                            ? 'Organization'
                            : (teams.find((t) => t.id === b.subject_id)?.name ?? 'Unavailable team')}{' '}
                        ·{' '}
                        {(b.amount_nanousd / 1e9).toLocaleString(undefined, {
                          style: 'currency',
                          currency: 'USD',
                          maximumFractionDigits: 9,
                        })}
                      </p>
                      <p>
                        {b.start} — {b.end}
                      </p>
                    </div>
                  ),
                },
                {
                  id: 'amount',
                  label: 'Amount (USD)',
                  value: (b) => b.amount_nanousd,
                  render: (b) => nanoToDollars(b.amount_nanousd),
                },
                {
                  id: 'actions',
                  label: 'Actions',
                  render: (b) => (
                    <div className="row wrap">
                      <div className="row">
                        <button
                          className="btn"
                          disabled={write.isPending}
                          onClick={() => {
                            setEditing(b.id);
                            setNotice('');
                            setForm({
                              name: b.name,
                              scope: b.scope,
                              subject_id: b.subject_id,
                              amount: nanoToDollars(b.amount_nanousd),
                              start: localDate(b.start),
                              end: localDate(b.end),
                            });
                          }}
                        >
                          Edit budget
                        </button>
                        <ConfirmAction
                          consequence="Delete this planning budget? This does not change quotas."
                          busy={remove.isPending}
                          onConfirm={() => remove.mutate(b.id)}
                        >
                          Delete budget
                        </ConfirmAction>
                      </div>
                    </div>
                  ),
                },
              ]}
            />
          </>
        )}
      </AsyncSection>
    </section>
  );
}
type ScheduleInput = Pick<ReportSchedule, 'report_id' | 'frequency' | 'timezone' | 'at' | 'weekday' | 'monthday' | 'enabled'>;
function scheduleInput(s: ScheduleInput): ScheduleInput {
  return {
    report_id: s.report_id,
    frequency: s.frequency,
    timezone: s.timezone,
    at: s.at,
    weekday: s.weekday,
    monthday: s.monthday,
    enabled: s.enabled,
  };
}
function Schedules({
  reports,
  timezone,
  initialReport = '',
  onOpenRun,
}: {
  reports: SavedReport[];
  timezone: string;
  initialReport?: string;
  onOpenRun?: (id: string) => void;
}) {
  const client = useQueryClient();
  const [editing, setEditing] = useState('');
  const [form, setForm] = useState<ScheduleInput>({
    report_id: initialReport,
    frequency: 'daily',
    timezone,
    at: '09:00',
    weekday: 1,
    monthday: 1,
    enabled: true,
  });
  const [notice, setNotice] = useState('');
  const { teams } = useReportTeams();
  // Answers to the chosen report's run-time questions (null: the report's
  // own starting answers). Every scheduled run uses them.
  const [answers, setAnswers] = useState<ReportParameterValues | null>(null);
  const chosen = reports.find((r) => r.id === form.report_id);
  const asks = !!chosen?.definition.parameters?.length;
  const formAnswers = chosen && asks ? (answers ?? initialParameterValues(chosen.definition)) : null;
  const answersProblem = chosen && formAnswers ? parameterValuesProblem(chosen.definition, formAnswers) : '';
  // Delivery plan of the form, and the saved plan it started from: the plan
  // is sent only when it changed (the server keeps it otherwise).
  const [delivery, setDelivery] = useState(emptyDelivery());
  const [deliveryBase, setDeliveryBase] = useState(deliveryKey(emptyDelivery()));
  const deliveryOptions = useQuery({ queryKey: ['reports', 'delivery-options'], queryFn: getDeliveryOptions });
  const query = useQuery({
    queryKey: ['reports', 'schedules'],
    queryFn: () => api.get<{ schedules: ReportSchedule[] }>(`${ROOT}/schedules`),
  });
  const webhookNames = Object.fromEntries((deliveryOptions.data?.webhooks ?? []).map((h) => [h.id, h.name]));
  const write = useMutation({
    mutationFn: async ({
      id,
      value,
      plan,
      parameters,
    }: {
      id?: string;
      value: ScheduleInput;
      plan?: ReturnType<typeof emptyDelivery>;
      /** Omitted: the server keeps the schedule's current answers. */
      parameters?: ReportParameterValues;
    }) => {
      const report = reports.find((r) => r.id === value.report_id);
      if (!report) throw new Error('Choose a saved report that you own.');
      if (parameters) {
        const problem = parameterValuesProblem(report.definition, parameters);
        if (problem) throw new Error(problem);
      }
      try {
        new Intl.DateTimeFormat('en', { timeZone: value.timezone });
      } catch {
        throw new Error('Enter a valid IANA timezone.');
      }
      if (!/^([01]\d|2[0-3]):[0-5]\d$/.test(value.at)) throw new Error('Choose a valid schedule time.');
      if (
        !Number.isInteger(value.weekday) ||
        value.weekday < 0 ||
        value.weekday > 6 ||
        !Number.isInteger(value.monthday) ||
        value.monthday < 1 ||
        value.monthday > 28
      )
        throw new Error('Choose a weekday or a month day from 1 to 28.');
      if (plan && (plan.in_app || plan.email) && !plan.recipients.length)
        throw new Error('Add at least one person, team or group to tell, or turn off in-app and email.');
      const body = {
        ...scheduleInput(value),
        ...(plan ? { delivery: plan } : {}),
        ...(parameters ? { parameters } : {}),
      };
      return id
        ? api.put<{ schedule: ReportSchedule }>(`${ROOT}/schedules/${encodeURIComponent(id)}`, body)
        : api.post<{ schedule: ReportSchedule }>(`${ROOT}/schedules`, body);
    },
    onSuccess: (_data, vars) => {
      setNotice('Schedule saved.');
      setEditing('');
      if (vars.parameters) setAnswers(null);
      if (vars.plan) {
        setDelivery(emptyDelivery());
        setDeliveryBase(deliveryKey(emptyDelivery()));
      }
      void client.invalidateQueries({ queryKey: ['reports', 'schedules'] });
    },
  });
  const remove = useMutation({
    mutationFn: (id: string) => api.del(`${ROOT}/schedules/${encodeURIComponent(id)}`),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: ['reports', 'schedules'] });
    },
  });
  return (
    <section className="card stack report-schedules">
      <h2>Schedules</h2>
      <p className="secondary">
        You are always told in the app when a scheduled report is ready. You can also tell other people, send email and post to
        team channels. Only saved reports you own can be scheduled.
      </p>
      <form
        className="stack"
        onSubmit={(e) => {
          e.preventDefault();
          write.mutate({
            id: editing || undefined,
            value: form,
            plan: deliveryKey(delivery) !== deliveryBase ? delivery : undefined,
            parameters: formAnswers ?? undefined,
          });
        }}
      >
        <fieldset disabled={write.isPending} className="report-form-grid">
          <Field label="Saved report">
            <select
              className="input"
              value={form.report_id}
              onChange={(e) => {
                setForm({ ...form, report_id: e.target.value });
                setAnswers(null);
              }}
            >
              <option value="">Choose a report</option>
              {reports.map((r) => (
                <option key={r.id} value={r.id}>
                  {r.definition.name}
                </option>
              ))}
              {form.report_id && !reports.some((r) => r.id === form.report_id) && (
                <option value={form.report_id}>Unavailable report</option>
              )}
            </select>
          </Field>
          <Field label="Frequency">
            <select
              className="input"
              value={form.frequency}
              onChange={(e) => setForm({ ...form, frequency: e.target.value as ReportSchedule['frequency'] })}
            >
              {['daily', 'weekly', 'monthly'].map((f) => (
                <option key={f} value={f}>
                  {f}
                </option>
              ))}
            </select>
          </Field>
          <Timezone value={form.timezone} onChange={(v) => setForm({ ...form, timezone: v })} />
          <Field label="At time">
            <input className="input" type="time" value={form.at} onChange={(e) => setForm({ ...form, at: e.target.value })} />
          </Field>
          {form.frequency === 'weekly' && (
            <Field label="Weekday">
              <select
                className="input"
                value={form.weekday}
                onChange={(e) => setForm({ ...form, weekday: Number(e.target.value) })}
              >
                {['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday'].map((d, i) => (
                  <option key={d} value={i}>
                    {d}
                  </option>
                ))}
              </select>
            </Field>
          )}
          {form.frequency === 'monthly' && (
            <Field label="Month day">
              <input
                className="input"
                type="number"
                min="1"
                max="28"
                value={form.monthday}
                onChange={(e) => setForm({ ...form, monthday: Number(e.target.value) })}
              />
            </Field>
          )}
          <label className="row">
            <input type="checkbox" checked={form.enabled} onChange={(e) => setForm({ ...form, enabled: e.target.checked })} />
            Enabled
          </label>
          {chosen && formAnswers && (
            <fieldset className="stack report-schedule-answers">
              <legend>Answers for every run</legend>
              <p className="field-hint">
                {chosen.definition.name} asks these questions each time it runs. Scheduled runs use these answers, checked against
                your access before each run.
              </p>
              <ParameterFields definition={chosen.definition} teams={teams} values={formAnswers} onChange={setAnswers} />
              {answersProblem && <p className="secondary">{answersProblem}</p>}
            </fieldset>
          )}
          <DeliveryFields
            value={delivery}
            onChange={setDelivery}
            options={deliveryOptions.data ?? normalizeOptions()}
            disabled={write.isPending}
          />
        </fieldset>
        {(write.error || remove.error) && <p role="alert">{errorMessage(write.error || remove.error)}</p>}
        {notice && <p role="status">{notice}</p>}
        <div className="row">
          <button className="btn btn-primary" disabled={write.isPending || !reports.length || !!answersProblem}>
            {editing ? 'Update schedule' : 'Create schedule'}
          </button>
          {editing && (
            <button
              type="button"
              className="btn"
              onClick={() => {
                setEditing('');
                setForm({ ...form, report_id: '' });
                setAnswers(null);
                setDelivery(emptyDelivery());
                setDeliveryBase(deliveryKey(emptyDelivery()));
              }}
            >
              Cancel schedule edit
            </button>
          )}
        </div>
        {!reports.length && <p>Save a report you own to create a schedule.</p>}
      </form>
      <AsyncSection query={query}>
        {(data) => (
          <>
            {!data.schedules.length && <p>No schedules yet.</p>}
            <Collection
              name="Report schedules"
              rows={data.schedules}
              rowKey={(s) => s.id}
              columns={[
                {
                  id: 'name',
                  label: 'Name / details',
                  value: (s) => reports.find((r) => r.id === s.report_id)?.definition.name ?? 'Unavailable report',
                  render: (s) => (
                    <div>
                      <h3>{reports.find((r) => r.id === s.report_id)?.definition.name ?? 'Unavailable report'}</h3>
                      <p>
                        {s.frequency} at {s.at} ({s.timezone}) · {scheduleState(s)}
                      </p>
                      {(() => {
                        const def = reports.find((r) => r.id === s.report_id)?.definition;
                        const bound = def ? describeParameterValues(def, s.parameters, teams) : '';
                        return bound ? <p className="report-schedule-bound">{bound}</p> : null;
                      })()}
                      <p className="secondary">{describeDelivery(normalizeDelivery(s.delivery), webhookNames)}</p>
                      <p>Next run: {s.next_run_at ? readableDate(s.next_run_at) : 'Not scheduled'}</p>
                      <p className="secondary">{scheduleLastRun(s)}</p>
                      {s.last_status === 'failed' && s.last_error && <p className="report-run-problem">{s.last_error}</p>}
                      <ScheduleDeliveryPanel
                        scheduleID={s.id}
                        name={reports.find((r) => r.id === s.report_id)?.definition.name ?? 'this schedule'}
                        paused={!!s.paused_at}
                        pausedReason={s.paused_reason}
                        onOpenRun={onOpenRun}
                      />
                    </div>
                  ),
                },
                {
                  id: 'status',
                  label: 'Status',
                  value: (s) => scheduleState(s),
                  render: (s) => scheduleState(s),
                },
                {
                  id: 'next',
                  label: 'Next run',
                  value: (s) => s.next_run_at,
                  render: (s) => (s.next_run_at ? readableDate(s.next_run_at) : '—'),
                },
                {
                  id: 'actions',
                  label: 'Actions',
                  render: (s) => (
                    <div className="row wrap">
                      <div className="row">
                        {s.last_run_id && onOpenRun && (
                          <button
                            className="btn btn-ghost"
                            aria-label={`Open last run of ${reports.find((r) => r.id === s.report_id)?.definition.name ?? 'this schedule'}`}
                            onClick={() => onOpenRun(s.last_run_id!)}
                          >
                            Open last run
                          </button>
                        )}
                        <button
                          className="btn"
                          disabled={write.isPending}
                          onClick={() => write.mutate({ id: s.id, value: { ...scheduleInput(s), enabled: !s.enabled } })}
                        >
                          {s.enabled ? 'Pause schedule' : 'Resume schedule'}
                        </button>
                        <button
                          className="btn"
                          disabled={write.isPending}
                          onClick={() => {
                            setEditing(s.id);
                            setForm(scheduleInput(s));
                            setAnswers(s.parameters ?? null);
                            setDelivery(normalizeDelivery(s.delivery));
                            setDeliveryBase(deliveryKey(normalizeDelivery(s.delivery)));
                            setNotice('');
                          }}
                        >
                          Edit schedule
                        </button>
                        <ConfirmAction
                          consequence="Delete this schedule? Future automatic runs will stop."
                          busy={remove.isPending}
                          onConfirm={() => remove.mutate(s.id)}
                        >
                          Delete schedule
                        </ConfirmAction>
                      </div>
                    </div>
                  ),
                },
              ]}
            />
          </>
        )}
      </AsyncSection>
    </section>
  );
}
function scheduleState(s: ReportSchedule) {
  if (s.paused_at)
    return s.paused_reason?.startsWith("Paused because a question's answer")
      ? 'Paused: answers no longer allowed'
      : 'Paused after failures';
  return s.enabled ? 'Enabled' : 'Paused';
}
function scheduleLastRun(s: ReportSchedule) {
  if (!s.last_run_at && !s.last_status) return 'Last run: not run yet';
  const when = s.last_run_at ? readableDate(s.last_run_at) : 'Date unavailable';
  return `Last run: ${when}${s.last_status ? ` · ${runStatus[s.last_status]}` : ''}`;
}
/** A one-second clock, only while `on`. */
function useNow(on: boolean) {
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    if (!on) return;
    setNow(Date.now());
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [on]);
  return now;
}
/** Queue position, running clock or saving phase; never a clock without a real start time. */
function RunStatusLine({ run, clock = true }: { run: ReportRun; clock?: boolean }) {
  const ticking = clock && run.status === 'running' && runPhase(run) !== 'saving';
  const now = useNow(ticking);
  const elapsed = ticking ? durationSeconds(run.started_at, now) : null;
  // The ticking clock stays out of the live region so screen readers are not
  // interrupted every second; the status word itself is still announced.
  return (
    <>
      {runProgressText(run, null)}
      {elapsed !== null && <span aria-hidden="true"> · {formatDuration(elapsed)}</span>}
    </>
  );
}
/**
 * Progress of a running run: a bar only when the server knows the total work,
 * time left only as the server estimates it, and the rows read so far.
 */
function RunProgress({ run }: { run: ReportRun }) {
  if (run.status !== 'running') return null;
  const percent = progressPercent(run);
  const rows = formatRowsRead(run.rows_scanned);
  const saving = runPhase(run) === 'saving';
  return (
    <div className="report-run-progress">
      {percent !== null && (
        <div className="report-run-progress-bar">
          <div
            className="meter"
            role="progressbar"
            aria-label="Report progress"
            aria-valuenow={percent}
            aria-valuemin={0}
            aria-valuemax={100}
            aria-valuetext={`${percent}% done`}
          >
            <div className="meter-fill" style={{ width: `${percent}%` }} />
          </div>
          <span className="report-run-progress-percent" aria-hidden="true">
            {percent}%
          </span>
        </div>
      )}
      {(!saving || rows) && (
        <p className="secondary report-run-progress-facts">
          {!saving && <span>{formatTimeLeft(run.eta_seconds)}</span>}
          {rows && <span>{rows}</span>}
        </p>
      )}
    </div>
  );
}
function ScheduledTag({ run }: { run: ReportRun }) {
  return run.lane === 'schedule' ? <span className="badge badge-neutral report-run-tag">Scheduled</span> : null;
}
/** How long a run took (finished) or has taken so far (running). */
function RunDuration({ run }: { run: ReportRun }) {
  const running = run.status === 'running';
  const now = useNow(running);
  const seconds = durationSeconds(run.started_at, running ? now : run.completed_at);
  return <>{seconds === null ? '—' : formatDuration(seconds)}</>;
}
const terminalRun = (run: ReportRun) => run.status === 'failed' || run.status === 'cancelled' || run.status === 'expired';
/**
 * The next step after a run did not finish: the server's suggested fix as the
 * primary action, Retry only when the same settings can succeed.
 */
function RunFixActions({
  run,
  busy,
  onRetry,
  onRunWithoutCompare,
  onEdit,
}: {
  run: ReportRun;
  busy: boolean;
  onRetry: () => void;
  onRunWithoutCompare: () => void;
  onEdit: (fix: ReportFix) => void;
}) {
  if (!terminalRun(run)) return null;
  const fix = run.suggested_fix ?? '';
  const retryable = run.retryable === true;
  const buttons: ReactNode[] = [];
  if (fix === 'turn_off_compare' && run.definition.compare) {
    buttons.push(
      <button key="compare" className="btn btn-primary" disabled={busy} onClick={onRunWithoutCompare}>
        {fixLabel.turn_off_compare}
      </button>,
    );
  } else if (fix && fix !== 'retry' && fix !== 'turn_off_compare') {
    buttons.push(
      <button key="edit" className="btn btn-primary" disabled={busy} onClick={() => onEdit(fix)}>
        {fixLabel[fix]}
      </button>,
    );
  }
  if (retryable) {
    buttons.push(
      <button key="retry" className={`btn ${buttons.length ? '' : 'btn-primary'}`} disabled={busy} onClick={onRetry}>
        Retry
      </button>,
    );
  }
  const opensBuilder = buttons.length > 0 && fix !== 'retry' && fix !== 'turn_off_compare';
  if (!opensBuilder) {
    buttons.push(
      <button key="settings" className="btn btn-ghost" disabled={busy} onClick={() => onEdit('')}>
        Change report settings
      </button>,
    );
  }
  return <div className="row wrap report-fix-actions">{buttons}</div>;
}
interface ReportRefusal {
  code?: string;
  suggested_fix?: ReportFix;
  estimate?: ReportEstimate;
  limit?: number;
}
/** Pre-flight refusals (too large, too many active) the Generate button reports inline. */
function refusal(error: unknown): (ReportRefusal & { message: string; status: number }) | null {
  if (!(error instanceof ApiError)) return null;
  if (!((error.status === 422 && error.code === 'too_large') || error.status === 429)) return null;
  return { ...(error.payload as ReportRefusal), message: error.message, status: error.status };
}
/** What to change in the builder for each fix that is not a one-click rerun. */
const builderAdvice: Partial<Record<ReportFix, string>> = {
  shorten_period: 'Open it in the builder to choose a shorter period.',
  narrow_filters: 'Open it in the builder to add filters that narrow it.',
  fewer_groupings: 'Open it in the builder to use fewer groupings.',
  review_access: 'Open it in the builder to check who it covers.',
  edit_report: 'Open it in the builder to change its settings.',
};
/**
 * A calm, inline refusal (the report was not queued) with the next step.
 * The builder fixes its own draft in place; the library (`onOpenBuilder`)
 * reruns the saved report without comparison or opens it in the builder.
 */
function PreflightNotice({
  error,
  compare,
  busy,
  title,
  onRunWithoutCompare,
  onFix,
  onOpenBuilder,
  onShowRuns,
  onDismiss,
}: {
  error: NonNullable<ReturnType<typeof refusal>>;
  compare: boolean;
  busy: boolean;
  title?: string;
  onRunWithoutCompare: () => void;
  onFix?: (fix: ReportFix) => void;
  onOpenBuilder?: (fix: ReportFix) => void;
  onShowRuns: () => void;
  onDismiss?: () => void;
}) {
  const estimate = formatEstimate(error.estimate);
  const fix = error.suggested_fix ?? '';
  const library = !!onOpenBuilder;
  const offCompare = error.status !== 429 && fix === 'turn_off_compare' && compare;
  const advice = library && error.status !== 429 && !offCompare ? builderAdvice[fix] : undefined;
  return (
    <div className="report-preflight" aria-live="polite" data-fix={fix || undefined}>
      {title && <h3 className="report-preflight-title">{title}</h3>}
      <p>{error.message}</p>
      {estimate && <p className="secondary">This report would read {estimate}.</p>}
      {advice && <p className="secondary">{advice}</p>}
      <div className="row wrap report-fix-actions">
        {error.status === 429 ? (
          <button className="btn" onClick={onShowRuns}>
            See your runs
          </button>
        ) : offCompare ? (
          <button className="btn btn-primary" disabled={busy} onClick={onRunWithoutCompare}>
            {library ? 'Turn off comparison and run' : fixLabel.turn_off_compare}
          </button>
        ) : !library && onFix && fix && fix !== 'retry' && fix !== 'turn_off_compare' ? (
          <button className="btn" onClick={() => onFix(fix)}>
            {fixLabel[fix]}
          </button>
        ) : null}
        {library && error.status !== 429 && (
          <button className={`btn ${offCompare ? '' : 'btn-primary'}`} disabled={busy} onClick={() => onOpenBuilder(fix)}>
            Open in builder
          </button>
        )}
        {onDismiss && (
          <button className="btn btn-ghost" onClick={onDismiss}>
            Dismiss
          </button>
        )}
      </div>
    </div>
  );
}
const RUN_PAGE = 25;
function runsQuery(params: Record<string, string>, all: boolean) {
  return `${ROOT}/runs?${new URLSearchParams({ ...params, ...(all ? { all: 'true' } : {}) })}`;
}
/**
 * Paged run history plus a light poll of active runs only. When a run leaves
 * the active list its finished row is re-read; polling stops once nothing is
 * active (and slows down while the browser tab is hidden).
 */
function subscribeVisibility(onChange: () => void) {
  document.addEventListener('visibilitychange', onChange);
  return () => document.removeEventListener('visibilitychange', onChange);
}
/** True while the browser tab is hidden; re-renders when that changes. */
function usePageHidden() {
  return useSyncExternalStore(
    subscribeVisibility,
    () => document.visibilityState === 'hidden',
    () => false,
  );
}
/**
 * Poll options for a query that follows queued or running report runs: fast
 * at first, slower for long runs, slow (not stopped) while the tab is hidden,
 * an immediate re-read when the tab is shown again, and nothing at all once
 * every run it follows has finished. `key` restarts the fast phase.
 */
function useRunPolling(key: string) {
  const hidden = usePageHidden();
  const watch = useRef({ key: '', since: 0 });
  const watchedFor = () => {
    if (watch.current.key !== key) watch.current = { key, since: Date.now() };
    return Date.now() - watch.current.since;
  };
  return {
    interval: (active: boolean) => runPollInterval(active, watchedFor(), hidden),
    // React Query skips interval ticks in a hidden tab unless told otherwise;
    // the interval above already slows down there.
    refetchIntervalInBackground: true,
  };
}
function useReportRuns(enabled: boolean, all: boolean) {
  const client = useQueryClient();
  const poll = useRunPolling(`list:${all}`);
  const history = useInfiniteQuery({
    queryKey: ['reports', 'runs', 'history', all],
    queryFn: ({ pageParam }) =>
      api.get<ReportRunPage>(runsQuery({ limit: String(RUN_PAGE), ...(pageParam ? { cursor: pageParam } : {}) }, all)),
    initialPageParam: '',
    getNextPageParam: (last) => (last?.has_more && last.next_cursor ? last.next_cursor : undefined),
    enabled,
  });
  const active = useQuery({
    queryKey: ['reports', 'runs', 'active', all],
    queryFn: () => api.get<ReportRunPage>(runsQuery({ status: 'active', limit: '50' }, all)),
    enabled,
    refetchInterval: (q) => poll.interval(!!q.state.data?.runs?.some(activeRun)),
    refetchIntervalInBackground: poll.refetchIntervalInBackground,
    refetchOnWindowFocus: (q) => (q.state.data?.runs?.some(activeRun) ? 'always' : true),
  });
  const activeRuns = (active.data?.runs ?? []).filter(activeRun);
  const activeKey = activeRuns
    .map((r) => r.id)
    .sort()
    .join(',');
  const previous = useRef<string | null>(null);
  useEffect(() => {
    if (!active.data) return;
    const before = previous.current === null ? null : new Set(previous.current ? previous.current.split(',') : []);
    previous.current = activeKey;
    if (!before) return;
    const now = new Set(activeKey ? activeKey.split(',') : []);
    const left = [...before].filter((id) => !now.has(id));
    const arrived = [...now].some((id) => !before.has(id));
    for (const id of left) void client.invalidateQueries({ queryKey: ['reports', 'run', id] });
    if (left.length || arrived) void client.invalidateQueries({ queryKey: ['reports', 'runs', 'history', all] });
  }, [activeKey, active.data, all, client]);
  const latest = new Map(activeRuns.map((r) => [r.id, r]));
  const seen = new Set<string>();
  const rows: ReportRun[] = [];
  for (const page of history.data?.pages ?? []) {
    for (const r of page?.runs ?? []) {
      if (seen.has(r.id)) continue;
      seen.add(r.id);
      rows.push(latest.get(r.id) ?? r);
    }
  }
  const missing = activeRuns.filter((r) => !seen.has(r.id));
  return { history, active, rows: [...missing, ...rows] };
}
function RunHistory({
  admin,
  everyone,
  setEveryone,
  runs,
  busy,
  onOpen,
  onRetry,
}: {
  admin: boolean;
  everyone: boolean;
  setEveryone: (v: boolean) => void;
  runs: ReturnType<typeof useReportRuns>;
  busy: boolean;
  onOpen: (id: string) => void;
  onRetry: (run: ReportRun) => void;
}) {
  const { history, rows } = runs;
  return (
    <section className="card stack">
      <div className="row-between report-runs-heading">
        <h2>Run history</h2>
        {admin && (
          <div className="row report-owner-toggle" role="group" aria-label="Whose runs">
            <button
              className={`btn ${everyone ? 'btn-ghost' : 'btn-primary'}`}
              aria-pressed={!everyone}
              onClick={() => setEveryone(false)}
            >
              Mine
            </button>
            <button
              className={`btn ${everyone ? 'btn-primary' : 'btn-ghost'}`}
              aria-pressed={everyone}
              onClick={() => setEveryone(true)}
            >
              Everyone
            </button>
          </div>
        )}
      </div>
      <p className="secondary">Reports run on the server, so you can leave and come back. Retrying starts a new run.</p>
      <AsyncSection query={{ ...history, refetch: () => void history.refetch() }}>
        {() => (
          <>
            {!rows.length && <p>No report runs yet. Run a template to get started.</p>}
            {!!rows.length && (
              <ul className="report-run-list" aria-label="Report runs">
                {rows.map((r) => (
                  <li key={r.id} className="report-run-row">
                    <div className="report-run-main">
                      <h3>
                        {r.definition.name} <ScheduledTag run={r} />
                      </h3>
                      <p className={`report-run-state report-run-state-${r.status}`}>
                        <RunStatusLine run={r} clock={false} />
                      </p>
                      {terminalRun(r) && r.error && (
                        <p className="secondary report-run-reason" title={r.error}>
                          {r.error}
                        </p>
                      )}
                    </div>
                    <dl className="report-run-facts">
                      <div>
                        <dt>Started</dt>
                        <dd>{r.started_at ? readableDate(r.started_at) : 'Not started'}</dd>
                      </div>
                      <div>
                        <dt>Duration</dt>
                        <dd>
                          <RunDuration run={r} />
                        </dd>
                      </div>
                    </dl>
                    <div className="row wrap report-run-actions">
                      <button
                        className="btn"
                        aria-label={`Open report: ${r.definition.name} · ${readableDate(r.created_at)}`}
                        onClick={() => onOpen(r.id)}
                      >
                        Open report
                      </button>
                      {terminalRun(r) && r.retryable === true && (
                        <button
                          className="btn btn-ghost"
                          aria-label={`Retry ${r.definition.name} · ${readableDate(r.created_at)}`}
                          disabled={busy}
                          onClick={() => onRetry(r)}
                        >
                          Retry
                        </button>
                      )}
                    </div>
                  </li>
                ))}
              </ul>
            )}
            {history.hasNextPage && (
              <button className="btn" disabled={history.isFetchingNextPage} onClick={() => void history.fetchNextPage()}>
                {history.isFetchingNextPage ? 'Loading…' : 'Load more'}
              </button>
            )}
          </>
        )}
      </AsyncSection>
    </section>
  );
}
export default function Reports() {
  const me = useMe();
  const localOnly = useLocalOnly() || me?.local_only === true;
  const client = useQueryClient();
  const [params, setParams] = useSearchParams();
  const runID = params.get('run') ?? '';
  const openRun = (id: string) => {
    setParams((p) => {
      const next = new URLSearchParams(p);
      if (id) next.set('run', id);
      else next.delete('run');
      return next;
    });
  };
  const requestedTab = params.get('tab') ?? 'Library';
  const tab = ['Library', 'Builder', 'Runs', 'Schedules', ...(!localOnly ? ['Budgets'] : [])].includes(requestedTab)
    ? requestedTab
    : 'Library';
  const setTab = (next: string) =>
    setParams((current) => {
      const p = new URLSearchParams(current);
      p.set('tab', next);
      return p;
    });
  const [scheduleReport, setScheduleReport] = useState('');
  const [draft, setDraft] = useState<ReportDefinition>();
  const [addedFilters, setAddedFilters] = useState<string[]>([]);
  const visibleFilters = Array.from(
    new Set([
      ...(draft?.dimensions ?? []),
      ...Object.keys(draft?.filters ?? {}).filter((id) => draft?.filters[id]?.length),
      ...addedFilters,
    ]),
  );
  const [editing, setEditing] = useState<SavedReport>();
  const [shared, setShared] = useState(false);
  const [message, setMessage] = useState('');
  const catalog = useQuery({ queryKey: ['reports', 'catalog', localOnly], queryFn: () => api.get<Catalog>(`${ROOT}/catalog`) });
  const saved = useQuery({ queryKey: ['reports', 'library'], queryFn: () => api.get<{ reports: SavedReport[] }>(ROOT) });
  const orgTemplates = useQuery({
    queryKey: ['reports', 'org-templates', localOnly],
    queryFn: () => api.get<{ templates?: OrgTemplate[] }>(`${ROOT}/org-templates`),
    enabled: tab === 'Library' && !runID,
  });
  const [publishing, setPublishing] = useState<SavedReport>();
  const [startNotice, setStartNotice] = useState('');
  const optionScope = draft?.scope ?? 'self';
  const optionTeam = optionScope === 'team' ? (draft?.team_id ?? '') : '';
  const options = useQuery({
    queryKey: ['reports', 'options', optionScope, optionTeam],
    queryFn: () =>
      api.get<ReportOptions>(
        `${ROOT}/options?${new URLSearchParams({ scope: optionScope, ...(optionTeam ? { team_id: optionTeam } : {}) })}`,
      ),
    enabled: tab === 'Builder' && !!draft && (optionScope !== 'team' || !!optionTeam),
  });
  const admin = me?.role === 'admin';
  const { teams, error: teamError, reload: reloadTeams } = useReportTeams();
  const metrics = (catalog.data?.metrics ?? []).filter((m) => !localOnly || !isCostMetric(m.id, m.unit));
  const change = (patch: Partial<ReportDefinition>) => {
    setDraft((d) => (d ? { ...d, ...patch } : d));
    setMessage('');
  };
  const openDefinition = (d: ReportDefinition, report?: SavedReport, note = '') => {
    setAddedFilters([]);
    setStartNotice(note);
    setDraft({
      ...d,
      dimensions: [...d.dimensions],
      metrics: d.metrics.filter((id) => !localOnly || !isCostMetric(id, catalog.data?.metrics.find((m) => m.id === id)?.unit)),
      filters: { ...d.filters },
      sections: [...(d.sections ?? [])],
      scenario_discount_percent: localOnly ? 0 : (d.scenario_discount_percent ?? 0),
      ...(d.top_n ? { top_n: { ...d.top_n } } : {}),
      ...(d.calculated ? { calculated: d.calculated.map((f) => ({ ...f })) } : {}),
      ...(d.pivot ? { pivot: { ...d.pivot } } : {}),
      ...(d.finance ? { finance: { ...d.finance } } : {}),
      ...(d.sla ? { sla: { ...d.sla } } : {}),
      ...(d.migration ? { migration: { ...d.migration } } : {}),
      ...(d.credentials ? { credentials: { ...d.credentials } } : {}),
    });
    setEditing(report?.owner_user_id === me?.id ? report : undefined);
    setShared(report && report.owner_user_id === me?.id ? report.shared : false);
    setMessage('');
    setParams((current) => {
      const p = new URLSearchParams(current);
      p.set('tab', 'Builder');
      p.delete('run');
      return p;
    });
  };
  const payload = () => {
    if (!draft) throw new Error('Choose a template first.');
    const d = {
      ...draft,
      name: draft.name.trim(),
      filters: Object.fromEntries(Object.entries(draft.filters).filter(([, values]) => values.length > 0)),
      metrics: draft.metrics.filter(
        (id) => !localOnly || !isCostMetric(id, catalog.data?.metrics.find((m) => m.id === id)?.unit),
      ),
      scenario_discount_percent: localOnly ? 0 : draft.scenario_discount_percent,
    };
    // Settings of sections the report no longer includes are not sent.
    const families = reportFamilies(d);
    if (!families.includes('provider_sla')) delete d.sla;
    if (!families.includes('migration')) delete d.migration;
    if (!families.includes('credentials')) delete d.credentials;
    validateDefinition(d);
    if (d.scope === 'organization' && !admin)
      throw new Error('Organization scope requires an administrator. Choose an authorized scope.');
    if (d.scope === 'team' && !teams.some((t) => t.id === d.team_id)) throw new Error('Choose a team you lead.');
    return d;
  };
  const exactAllowed = draft ? exactPrecisionAllowed(draft) : false;
  const calcCheck = useCalcCheck(draft?.calculated, draft?.metrics ?? []);
  let validationError = '';
  let checked: ReportDefinition | null = null;
  if (draft) {
    try {
      checked = payload();
    } catch (error) {
      validationError = errorMessage(error);
    }
    if (!validationError && calcCheck.problem) {
      validationError = calcCheck.problem;
      checked = null;
    }
  }
  // Live size check of the valid draft while the builder is open.
  // The name never changes the size, so typing one does not re-check.
  const preview = useReportPreview(!runID && tab === 'Builder' && checked ? { ...checked, name: 'Size check' } : null);
  const save = useMutation({
    mutationFn: async () => {
      const definition = payload();
      return editing
        ? api.put<{ report: SavedReport }>(`${ROOT}/${encodeURIComponent(editing.id)}`, {
            definition,
            shared,
            revision: editing.revision,
          })
        : api.post<{ report: SavedReport }>(ROOT, { definition, shared });
    },
    onSuccess: ({ report }) => {
      setEditing(report);
      setMessage('Report saved.');
      void client.invalidateQueries({ queryKey: ['reports', 'library'] });
    },
  });
  const removeReport = useMutation({
    mutationFn: (id: string) => api.del(`${ROOT}/${encodeURIComponent(id)}`),
    onSuccess: (_data, id) => {
      if (editing?.id === id) setEditing(undefined);
      void client.invalidateQueries({ queryKey: ['reports', 'library'] });
      void client.invalidateQueries({ queryKey: ['reports', 'schedules'] });
    },
  });
  const [everyone, setEveryone] = useState(false);
  const runs = useReportRuns(!runID && (tab === 'Runs' || tab === 'Library'), admin && everyone && tab === 'Runs');
  const latestRuns = new Map<string, ReportRun>();
  for (const item of runs.rows) {
    if (item.owner_user_id && me?.id && item.owner_user_id !== me.id) continue;
    if (!item.report_id) continue;
    const previous = latestRuns.get(item.report_id);
    if (!previous || Date.parse(item.created_at) > Date.parse(previous.created_at)) latestRuns.set(item.report_id, item);
  }
  // However the run view was opened (a just-started run seeded from the POST
  // response, the run list, a schedule, a direct link or back navigation), it
  // re-reads the run until it reaches a final state.
  const runPoll = useRunPolling(`run:${runID}`);
  const currentRun = useQuery({
    queryKey: ['reports', 'run', runID],
    queryFn: () => api.get<{ run: ReportRun; share?: ReportShare }>(`${ROOT}/runs/${encodeURIComponent(runID)}`),
    enabled: !!runID,
    retry: false,
    refetchInterval: (q) =>
      runPoll.interval(
        !(q.state.error instanceof ApiError && [401, 403, 404].includes(q.state.error.status)) && activeRun(q.state.data?.run),
      ),
    refetchIntervalInBackground: runPoll.refetchIntervalInBackground,
    refetchOnWindowFocus: (q) => (activeRun(q.state.data?.run) ? 'always' : true),
  });
  const run = useMutation({
    mutationFn: async (patch?: Partial<ReportDefinition>) =>
      api.post<{ run: ReportRun }>(`${ROOT}/runs`, {
        definition: { ...payload(), ...patch },
        // A report with run-time questions runs the draft as it is; the
        // saved report's questions apply to runs from the library.
        ...(editing && !draft?.parameters?.length ? { report_id: editing.id } : {}),
      }),
    onSuccess: ({ run }) => {
      client.setQueryData(['reports', 'run', run.id], { run });
      openRun(run.id);
      void client.invalidateQueries({ queryKey: ['reports', 'runs'] });
    },
  });
  const runSaved = useMutation({
    mutationFn: (report: Pick<SavedReport, 'definition'> & { id?: string; parameters?: ReportParameterValues }) => {
      // A saved report with run-time questions runs with answers: the ones
      // given, else the answers a previous run of it used.
      const asks = !!report.id && !!saved.data?.reports.find((item) => item.id === report.id)?.definition.parameters?.length;
      return api.post<{ run: ReportRun }>(`${ROOT}/runs`, {
        definition: report.definition,
        ...(report.id ? { report_id: report.id } : {}),
        ...(asks ? { parameters: report.parameters ?? initialParameterValues(report.definition) } : {}),
      });
    },
    onSuccess: ({ run }) => {
      setAsking(undefined);
      client.setQueryData(['reports', 'run', run.id], { run });
      openRun(run.id);
      void client.invalidateQueries({ queryKey: ['reports', 'runs'] });
    },
  });
  const [asking, setAsking] = useState<SavedReport>();
  const startSaved = (r: SavedReport) => {
    if (r.definition.parameters?.length) {
      runSaved.reset();
      setAsking(r);
    } else runSaved.mutate(r);
  };
  const runAction = useMutation({
    mutationFn: ({ id, action }: { id: string; action: 'cancel' | 'retry' }) =>
      api.post<{ run: ReportRun }>(`${ROOT}/runs/${encodeURIComponent(id)}/${action}`, {}),
    onSuccess: ({ run }) => {
      if (run) {
        client.setQueryData(['reports', 'run', run.id], { run });
        openRun(run.id);
      }
      void client.invalidateQueries({ queryKey: ['reports', 'run'] });
      void client.invalidateQueries({ queryKey: ['reports', 'runs'] });
    },
  });
  // Run again: a run of a saved report runs the report as it is saved now;
  // other runs run their frozen definition again. A drill level keeps its
  // breadcrumbs unless the saved report's current settings rule it out, in
  // which case the whole report runs and the reader says why.
  const [rerunNote, setRerunNote] = useState<{ runID: string; text: string }>();
  const rerun = useMutation({
    mutationFn: (id: string) =>
      api.post<{ run: ReportRun; rerun?: { source: string; drill_dropped?: boolean } }>(
        `${ROOT}/runs/${encodeURIComponent(id)}/rerun`,
        {},
      ),
    onSuccess: ({ run, rerun: how }) => {
      setRerunNote(
        how?.drill_dropped
          ? {
              runID: run.id,
              text: "This drill-down doesn't fit the saved report's current settings, so the whole report ran again with them.",
            }
          : undefined,
      );
      client.setQueryData(['reports', 'run', run.id], { run });
      openRun(run.id);
      void client.invalidateQueries({ queryKey: ['reports', 'runs'] });
    },
  });
  // Drill-down: a new run of this run narrowed to one row value, owned by the
  // viewer and checked against their access like any run.
  const drill = useMutation({
    mutationFn: ({ runID, target, next }: { runID: string; target: DrillTarget; next: string }) =>
      api.post<{ run: ReportRun }>(`${ROOT}/runs/${encodeURIComponent(runID)}/drill`, {
        table: target.table,
        dimension: target.dimension,
        value: target.value,
        next_dimension: next,
      }),
    onSuccess: ({ run }) => {
      client.setQueryData(['reports', 'run', run.id], { run });
      openRun(run.id);
      void client.invalidateQueries({ queryKey: ['reports', 'runs'] });
    },
  });
  const dimensionLabel = (id: string) =>
    catalog.data?.dimensions.find((item) => item.id === id)?.label ?? id.replaceAll('_', ' ');
  const reload = async () => {
    const result = await saved.refetch();
    const fresh = result.data?.reports.find((r) => r.id === editing?.id);
    if (fresh && window.confirm('Reload the saved definition? This replaces your draft edits.')) {
      openDefinition(fresh.definition, fresh);
      save.reset();
    }
  };
  // Fix actions for a finished run: open the builder on the run's frozen
  // settings (attached to its saved report when there is one) with a hint.
  const fixHints: Partial<Record<ReportFix, string>> = {
    shorten_period: 'Choose a shorter period, then generate the report again.',
    narrow_filters: 'Add filters under Customize report to narrow it, then generate it again.',
    fewer_groupings: 'Remove a grouping under Customize report, then generate it again.',
    review_access: 'Your access changed since this report ran. Check who it covers, then generate it again.',
    edit_report: 'Update the report settings, then generate it again.',
  };
  const editFromRun = (r: ReportRun, fix: ReportFix) => {
    const report = saved.data?.reports.find((item) => item.id === r.report_id);
    const current = (fix === 'edit_report' || fix === 'review_access') && report ? report.definition : r.definition;
    openDefinition(current, report);
    if (fixHints[fix]) setMessage(fixHints[fix]!);
  };
  const focusFix = (fix: ReportFix) => {
    if (fix === 'shorten_period') {
      document.getElementById('report-period')?.focus();
    } else {
      const details = document.getElementById('report-customize') as HTMLDetailsElement | null;
      if (details) {
        details.open = true;
        details.scrollIntoView?.({ block: 'start' });
      }
    }
    if (fixHints[fix]) setMessage(fixHints[fix]!);
  };
  // A library refusal opens the builder first; point at the fix once it renders.
  const [pendingFix, setPendingFix] = useState<ReportFix>('');
  useEffect(() => {
    if (!pendingFix || tab !== 'Builder' || !draft || runID) return;
    setPendingFix('');
    focusFix(pendingFix);
    // focusFix only reads the DOM and sets the hint, so it is not a dependency.
  }, [pendingFix, tab, draft, runID]);
  const refused = refusal(run.error);
  const savedRefusal = refusal(runSaved.error);
  const refusedReport = savedRefusal ? runSaved.variables : undefined;
  const openRefusedInBuilder = (fix: ReportFix) => {
    if (!refusedReport) return;
    const report = saved.data?.reports.find((item) => item.id === refusedReport.id);
    openDefinition(report?.definition ?? refusedReport.definition, report);
    runSaved.reset();
    if (fix && fix !== 'retry' && fix !== 'turn_off_compare') setPendingFix(fix);
  };
  // Tabs scroll sideways on a phone; keep the active one in view.
  const tabsRef = useRef<HTMLElement>(null);
  useEffect(() => {
    const nav = tabsRef.current;
    const active = nav?.querySelector<HTMLElement>('[aria-pressed="true"]');
    if (!nav || !active || nav.scrollWidth <= nav.clientWidth) return;
    const left = active.offsetLeft - nav.offsetLeft;
    const right = left + active.offsetWidth;
    if (left < nav.scrollLeft) nav.scrollLeft = Math.max(0, left - 8);
    else if (right > nav.scrollLeft + nav.clientWidth) nav.scrollLeft = right - nav.clientWidth + 8;
  }, [tab, runID]);
  const feedback = (error: unknown): ReactNode =>
    error ? (
      <div role="alert" className="banner banner-danger">
        {errorMessage(error)}
      </div>
    ) : null;
  return (
    <section className="reports-workspace stack">
      {!runID && (
        <header>
          <p className="overline">Analytics workspace</p>
          <div className="row-between">
            <h1>Reports</h1>
            {admin && (
              <Link className="btn" to="/reports/classifications">
                Model labels
              </Link>
            )}
          </div>
          <p className="secondary">Start from a template, refine your scope, and keep a reproducible report.</p>
        </header>
      )}
      {!runID && (
        <nav className="report-tabs" aria-label="Report workspace" ref={tabsRef}>
          {['Library', 'Builder', 'Runs', 'Schedules', ...(!localOnly ? ['Budgets'] : [])].map((t) => (
            <button
              key={t}
              className={`btn ${tab === t ? 'btn-primary' : 'btn-ghost'}`}
              aria-pressed={tab === t}
              onClick={() => setTab(t)}
            >
              {t}
            </button>
          ))}
        </nav>
      )}
      {!!runID && (
        <section className="stack report-run" aria-label="Current run">
          <div className="row-between report-reader-toolbar">
            <button className="btn btn-ghost" onClick={() => openRun('')}>
              Back to reports
            </button>
            <div className="row">
              {currentRun.data && (
                <button
                  className="btn btn-ghost"
                  onClick={() => {
                    openDefinition(currentRun.data.run.definition);
                  }}
                >
                  Open run definition
                </button>
              )}
              <button className="btn btn-ghost" disabled={currentRun.isFetching} onClick={() => void currentRun.refetch()}>
                Refresh run details
              </button>
              {currentRun.data?.run && (
                <ShareRunButton
                  runID={currentRun.data.run.id}
                  complete={currentRun.data.run.status === 'complete' && !!currentRun.data.run.result}
                  canShare={!currentRun.data.share && (admin || currentRun.data.run.owner_user_id === me?.id)}
                />
              )}
            </div>
          </div>
          {currentRun.data && feedback(currentRun.error)}
          <AsyncSection query={currentRun}>
            {({ run: r, share }) => (
              <>
                <SharedRunNote share={share} />
                {rerunNote?.runID === r.id && (
                  <p className="secondary" role="note">
                    {rerunNote.text}
                  </p>
                )}
                <DrillCrumbs
                  drill={r.drill}
                  dimensionLabel={dimensionLabel}
                  onOpen={(id) => {
                    drill.reset();
                    rerun.reset();
                    openRun(id);
                  }}
                />
                <div className="report-reader-meta">
                  <p role="status" className="report-run-status">
                    <RunStatusLine run={r} />
                  </p>
                  <ScheduledTag run={r} />
                  <span className="secondary">Created {readableDate(r.created_at)}</span>
                  <details className="report-run-information">
                    <summary>Run information</summary>
                    <p>Attempt {r.attempts || 1}</p>
                    {r.started_at && <p>Started {readableDate(r.started_at)}</p>}
                    {r.completed_at && (
                      <p>
                        Finished {readableDate(r.completed_at)} · took <RunDuration run={r} />
                      </p>
                    )}
                    {r.expires_at && r.status !== 'expired' && <p>Result expires {readableDate(r.expires_at)}</p>}
                  </details>
                </div>
                {!(r.status === 'complete' && r.result) && <h1>{r.definition.name}</h1>}
                {activeRun(r) && (
                  <>
                    <RunProgress run={r} />
                    {(r.requeue_count ?? 0) > 0 && <p className="secondary">Moved to another server and continued.</p>}
                    <p>The report keeps running on the server. You can leave this page and come back to this address.</p>
                    <ConfirmAction
                      consequence="Cancel this report run?"
                      busy={runAction.isPending}
                      onConfirm={() => runAction.mutate({ id: r.id, action: 'cancel' })}
                    >
                      Cancel run
                    </ConfirmAction>
                  </>
                )}
                {terminalRun(r) && r.error && <p className="report-run-problem">{r.error}</p>}
                {r.status === 'expired' && (
                  <p>
                    This result is no longer stored.{' '}
                    {r.retryable ? 'Retry to run the same report again.' : 'Change the settings to run it again.'}
                  </p>
                )}
                <RunFixActions
                  run={r}
                  busy={runAction.isPending || runSaved.isPending}
                  onRetry={() => runAction.mutate({ id: r.id, action: 'retry' })}
                  onRunWithoutCompare={() =>
                    runSaved.mutate({ definition: { ...r.definition, compare: false }, id: r.report_id || undefined })
                  }
                  onEdit={(fix) => editFromRun(r, fix)}
                />
                {r.status === 'complete' &&
                  (r.result ? (
                    <ReportResultView
                      result={r.result}
                      runID={r.id}
                      reportID={r.report_id || undefined}
                      onRunAgain={() => rerun.mutate(r.id)}
                      rowActions={{
                        dimensions: catalog.data?.dimensions.map((item) => item.id) ?? [],
                        dimensionLabel,
                        depth: r.drill?.path.length ?? 0,
                        // Someone else's personal report would show the viewer's own usage.
                        canDrill: r.definition.scope !== 'self' || r.owner_user_id === me?.id,
                        choices: (dimension) => nextDimensionChoices(dimension, r.definition, catalog.data?.dimensions ?? []),
                        onDrill: (target, next) => drill.mutate({ runID: r.id, target, next }),
                        onOpenBuilder: (dimension, value) => {
                          openDefinition({ ...r.definition, filters: { ...r.definition.filters, [dimension]: [value] } });
                          setMessage('Report narrowed to the selected value. The original scope and period are preserved.');
                        },
                        // Request-level detail is for administrators only.
                        requestLink: admin
                          ? (target) =>
                              requestLogLink(
                                r,
                                target,
                                dimensionLabel,
                                [
                                  r.drill?.root_name ?? r.definition.name,
                                  ...(r.drill?.path ?? []).map(
                                    (step) => `${dimensionLabel(step.dimension)}: ${step.label || step.value}`,
                                  ),
                                  `${dimensionLabel(target.dimension)}: ${target.label}`,
                                ].join(' › '),
                              )
                          : undefined,
                        busy: drill.isPending,
                        error: drill.error ? errorMessage(drill.error) : '',
                      }}
                    />
                  ) : (
                    <p>No result was returned. Refresh run details or generate a new run.</p>
                  ))}
              </>
            )}
          </AsyncSection>
          {feedback(runAction.error)}
          {feedback(runSaved.error)}
          {feedback(rerun.error)}
        </section>
      )}
      {!runID && tab === 'Budgets' && !localOnly && <Budgets />}
      {!runID && tab === 'Schedules' && (
        <AsyncSection query={saved}>
          {(data) => (
            <Schedules
              initialReport={scheduleReport}
              reports={data.reports.filter((r) => r.owner_user_id === me?.id)}
              timezone={me?.timezone || zone()}
              onOpenRun={openRun}
            />
          )}
        </AsyncSection>
      )}
      {!runID && tab === 'Runs' && (
        <>
          {feedback(runAction.error)}
          <RunHistory
            admin={admin}
            everyone={everyone}
            setEveryone={setEveryone}
            runs={runs}
            busy={runAction.isPending}
            onOpen={openRun}
            onRetry={(r) => runAction.mutate({ id: r.id, action: 'retry' })}
          />
        </>
      )}
      {asking && (
        <ParameterPrompt
          report={asking}
          teams={teams}
          busy={runSaved.isPending}
          error={runSaved.error ? errorMessage(runSaved.error) : undefined}
          onClose={() => setAsking(undefined)}
          onRun={(parameters) => runSaved.mutate({ ...asking, parameters })}
        />
      )}
      {!runID && tab === 'Library' && (
        <>
          <section className="card stack">
            <h2>Saved reports</h2>
            {feedback(removeReport.error)}
            {!savedRefusal && feedback(runSaved.error)}
            {savedRefusal && refusedReport && (
              <PreflightNotice
                error={savedRefusal}
                title={`${refusedReport.definition.name} did not start`}
                compare={refusedReport.definition.compare}
                busy={runSaved.isPending}
                onRunWithoutCompare={() =>
                  runSaved.mutate({ ...refusedReport, definition: { ...refusedReport.definition, compare: false } })
                }
                onOpenBuilder={openRefusedInBuilder}
                onShowRuns={() => {
                  runSaved.reset();
                  setTab('Runs');
                }}
                onDismiss={() => runSaved.reset()}
              />
            )}
            <p className="secondary">Shared definitions do not share data. Each run checks your access.</p>
            <AsyncSection query={saved}>
              {(s) => (
                <>
                  {!s.reports.length && <p>No saved reports yet. Start with a template.</p>}
                  <Collection
                    name="Saved reports"
                    rows={s.reports}
                    rowKey={(r) => r.id}
                    columns={[
                      {
                        id: 'name',
                        label: 'Name / details',
                        value: (r) => r.definition.name,
                        render: (r) => (
                          <div>
                            <h3>{r.definition.name}</h3>
                            <p>
                              {r.definition.scope === 'self'
                                ? 'Only me'
                                : r.definition.scope === 'organization'
                                  ? 'Organization'
                                  : (teams.find((t) => t.id === r.definition.team_id)?.name ?? 'Unavailable team')}{' '}
                              · {r.definition.period.replaceAll('_', ' ')}
                            </p>
                            <p className="secondary">
                              {r.shared ? 'Shared definition' : 'Private definition'} · Revision {r.revision}
                            </p>
                            {latestRuns.has(r.id) && (
                              <p className="secondary">
                                Last report: {runStatus[latestRuns.get(r.id)!.status]} ·{' '}
                                {readableDate(latestRuns.get(r.id)!.created_at)}
                              </p>
                            )}
                          </div>
                        ),
                      },
                      {
                        id: 'actions',
                        label: 'Actions',
                        render: (r) => {
                          const latest = latestRuns.get(r.id);
                          const owner = r.owner_user_id === me?.id;
                          return (
                            <SavedReportActions
                              report={r}
                              canRestore={owner || admin}
                              running={!!latest && activeRun(latest)}
                              runDisabled={runSaved.isPending || (!!latest && activeRun(latest))}
                              onOpenLatest={latest?.status === 'complete' ? () => openRun(latest.id) : undefined}
                              onRun={() => startSaved(r)}
                              editLabel={owner ? 'Edit' : 'Use'}
                              onEdit={() => openDefinition(r.definition, r)}
                              onDuplicate={() => {
                                const copy = duplicateDefinition(r.definition, {
                                  admin,
                                  ledTeams: teams.map((t) => t.id),
                                  taken: s.reports.map((x) => x.definition.name),
                                });
                                openDefinition(
                                  copy.definition,
                                  undefined,
                                  copy.narrowed
                                    ? 'This copy covers only data you can report on. Check the scope before saving.'
                                    : '',
                                );
                              }}
                              onPublish={admin ? () => setPublishing(r) : undefined}
                              onSchedule={
                                owner
                                  ? () => {
                                      setScheduleReport(r.id);
                                      setTab('Schedules');
                                    }
                                  : undefined
                              }
                              onDelete={owner ? () => removeReport.mutate(r.id) : undefined}
                              deleting={removeReport.isPending}
                            />
                          );
                        },
                      },
                    ]}
                  />
                </>
              )}
            </AsyncSection>
          </section>
          <SharedWithMe onOpen={openRun} />
          <AsyncSection query={catalog}>
            {(c) => (
              <TemplateGallery
                catalog={c}
                orgTemplates={orgTemplates.data?.templates ?? []}
                orgError={orgTemplates.error}
                admin={admin}
                savedReports={(saved.data?.reports ?? []).filter((r) => r.owner_user_id === me?.id)}
                onStart={({ definition, notice }: TemplateStart) => openDefinition(definition, undefined, notice)}
              />
            )}
          </AsyncSection>
          {publishing && (
            <PublishTemplateDialog
              mode={{ kind: 'publish', report: publishing }}
              savedReports={[]}
              onClose={() => setPublishing(undefined)}
            />
          )}
        </>
      )}
      {!runID &&
        tab === 'Builder' &&
        (!draft ? (
          <section className="card">
            <h2>Choose a starting point</h2>
            <p>Select a template or a saved definition from your library.</p>
            <button className="btn" onClick={() => setTab('Library')}>
              Browse templates
            </button>
          </section>
        ) : (
          <section className="card stack report-builder">
            <div>
              <p className="overline">Set up your report</p>
              <h2>{draft.name || 'Untitled report'}</h2>
              <p className="secondary">Choose whose activity to include and a date range. Template settings are ready to use.</p>
            </div>
            {startNotice && (
              <p role="status" className="banner banner-info">
                {startNotice}
              </p>
            )}
            {teamError && (
              <div role="alert">
                {errorMessage(teamError)}
                <button className="btn" onClick={() => void reloadTeams()}>
                  Reload teams
                </button>
              </div>
            )}
            <div className="report-form-grid">
              <Field label="Report name">
                <input className="input" value={draft.name} onChange={(e) => change({ name: e.target.value })} />
              </Field>
              <Field label="Scope">
                <select
                  className="input"
                  value={draft.scope}
                  onChange={(e) => {
                    const scope = e.target.value as ReportDefinition['scope'];
                    change({
                      scope,
                      team_id: '',
                      // Only a team report can ask for its team.
                      ...(draft.parameters?.length
                        ? { parameters: draft.parameters.filter((p) => scope === 'team' || p !== 'team') }
                        : {}),
                    });
                  }}
                >
                  <option value="self">Only me</option>
                  {teams.length > 0 && <option value="team">Team</option>}
                  {admin && <option value="organization">Organization</option>}
                  {draft.scope === 'organization' && !admin && (
                    <option value="organization" disabled>
                      Unavailable scope — choose another
                    </option>
                  )}
                  {draft.scope === 'team' && !teams.length && (
                    <option value="team" disabled>
                      Unavailable scope — choose another
                    </option>
                  )}
                </select>
              </Field>
              {draft.scope === 'team' && (
                <Field label="Team">
                  <select className="input" value={draft.team_id ?? ''} onChange={(e) => change({ team_id: e.target.value })}>
                    <option value="">Choose a team</option>
                    {teams.map((t) => (
                      <option key={t.id} value={t.id}>
                        {t.name}
                      </option>
                    ))}
                    {draft.team_id && !teams.some((t) => t.id === draft.team_id) && (
                      <option value={draft.team_id} disabled>
                        Unavailable team — choose another
                      </option>
                    )}
                  </select>
                </Field>
              )}
              <PeriodPicker value={draft} onChange={change} />
            </div>
            {validationError && (
              <p role="alert" id="report-validation">
                {validationError}
              </p>
            )}
            {feedback(save.error)}
            {!refused && feedback(run.error)}
            {save.error instanceof ApiError && save.error.status === 409 && (
              <>
                <p>
                  Your draft is preserved. Reload the latest revision before saving again; it will not be overwritten
                  automatically.
                </p>
                <button className="btn" onClick={() => void reload()}>
                  Reload latest revision
                </button>
              </>
            )}
            {message && <p role="status">{message}</p>}
            {!validationError && (
              <ReportPreview id="report-preview" definition={draft} preview={preview} onApply={change} onFocus={focusFix} />
            )}
            <div className="row">
              <button
                className="btn btn-primary"
                disabled={!!validationError || preview.refused || run.isPending || save.isPending}
                aria-describedby={validationError ? 'report-validation' : preview.refused ? 'report-preview' : undefined}
                onClick={() => run.mutate(undefined)}
              >
                Generate report
              </button>
              <button
                className="btn"
                disabled={
                  !!validationError ||
                  run.isPending ||
                  save.isPending ||
                  (save.error instanceof ApiError && save.error.status === 409)
                }
                onClick={() => save.mutate()}
              >
                {editing ? 'Update report' : 'Save report'}
              </button>
            </div>
            {refused && (
              <PreflightNotice
                error={refused}
                compare={draft.compare}
                busy={run.isPending}
                onRunWithoutCompare={() => {
                  change({ compare: false });
                  run.mutate({ compare: false });
                }}
                onFix={focusFix}
                onShowRuns={() => setTab('Runs')}
              />
            )}
            <details className="report-customize" id="report-customize">
              <summary>Customize report</summary>
              <div className="stack report-customize-body">
                <h3>Timing and comparison</h3>
                <div className="report-form-grid">
                  <Timezone value={draft.timezone || zone()} onChange={(timezone) => change(retimePatch(draft, timezone))} />
                  <Field label="Group membership">
                    <select
                      className="input"
                      value={draft.group_mode}
                      onChange={(e) => change({ group_mode: e.target.value as ReportDefinition['group_mode'] })}
                    >
                      <option value="historical">Historical membership</option>
                      <option value="current">Current membership</option>
                    </select>
                  </Field>
                </div>
                <p className="secondary">
                  Historical membership uses attribution recorded at request time and may be unavailable for older data. Current
                  membership uses today's groups. Membership can overlap: group totals may not add up to the overall total.
                </p>
                <CompareControls value={draft} onChange={change} />
                <fieldset className="report-precision">
                  <legend>Precision</legend>
                  <label className="row">
                    <input
                      type="radio"
                      name="report-precision"
                      value="approximate"
                      checked={draft.precision !== 'exact'}
                      onChange={() => change({ precision: 'approximate' })}
                    />
                    Fast (estimated percentiles)
                  </label>
                  <label className="row">
                    <input
                      type="radio"
                      name="report-precision"
                      value="exact"
                      checked={draft.precision === 'exact'}
                      disabled={!exactAllowed}
                      aria-describedby="report-precision-hint"
                      onChange={() => change({ precision: 'exact' })}
                    />
                    Exact (periods up to 7 days)
                  </label>
                  <p className="field-hint" id="report-precision-hint">
                    {exactAllowed
                      ? 'Fast estimates percentiles such as median latency from hourly summaries and shows each range. Exact reads every request, so it takes longer.'
                      : 'Exact is available for periods of 7 days or less. Choose a shorter period to use it.'}
                  </p>
                </fieldset>
                <h3>Content and groupings</h3>
                <GroupingChips
                  options={catalog.data?.dimensions ?? []}
                  values={draft.dimensions}
                  onChange={(dimensions) => {
                    // A pivot table follows the two groupings; any other count drops it.
                    const main = draft.pivot?.main;
                    const keep =
                      main && dimensions.length === 2 && dimensions.includes(main.rows) && dimensions.includes(main.columns);
                    const rest = { ...(draft.pivot ?? {}) };
                    delete rest.main;
                    change({
                      dimensions,
                      ...(main && !keep ? { pivot: Object.keys(rest).length ? rest : undefined } : {}),
                    });
                  }}
                />
                <PivotDefault
                  value={draft}
                  dimensions={catalog.data?.dimensions ?? []}
                  values={[
                    ...metrics.filter((m) => draft.metrics.includes(m.id)),
                    ...(draft.calculated ?? []).map((f) => ({ id: f.key, label: f.label.trim() || 'Unnamed column' })),
                  ]}
                  onChange={change}
                />
                {draft.dimensions.length > 0 && <TopNControl value={draft} metrics={metrics} onChange={change} />}
                <ChipSelect
                  label="Metrics"
                  values={draft.metrics.filter(
                    (id) => !localOnly || !isCostMetric(id, catalog.data?.metrics.find((m) => m.id === id)?.unit),
                  )}
                  options={metrics}
                  onChange={(v) => change({ metrics: v })}
                />
                <CalculatedColumns
                  value={draft}
                  metrics={metrics}
                  errors={calcCheck.errors}
                  checking={calcCheck.checking}
                  onChange={change}
                />
                <ChipSelect
                  label="Report sections"
                  values={draft.sections}
                  options={(catalog.data?.templates ?? []).map((t) => ({ id: t.template, label: t.name }))}
                  onChange={(v) => change({ sections: v })}
                  hint="Extra analysis added after the main table."
                />
                {!localOnly && <FinanceControls value={draft} dimensions={catalog.data?.dimensions ?? []} onChange={change} />}
                <OpsSettings value={draft} options={options.data} scope={optionScope} teamId={optionTeam} onChange={change} />
                <h3 id="report-filters">Filters</h3>
                <p className="secondary">
                  An empty filter includes everything you can see. Choices that no longer exist stay selected until you remove
                  them.
                </p>
                <AsyncSection query={options}>
                  {(o) => (
                    <>
                      <Field label="Add filter">
                        <select
                          className="input"
                          value=""
                          onChange={(e) => {
                            if (e.target.value) setAddedFilters((ids) => [...ids, e.target.value]);
                          }}
                        >
                          <option value="">Choose what to filter by</option>
                          {(catalog.data?.dimensions ?? [])
                            .filter((d) => !visibleFilters.includes(d.id))
                            .map((d) => (
                              <option key={d.id} value={d.id}>
                                {d.label}
                              </option>
                            ))}
                        </select>
                      </Field>
                      <div className="report-form-grid report-filter-grid">
                        {visibleFilters.map((id) => {
                          const label = catalog.data?.dimensions.find((d) => d.id === id)?.label ?? id;
                          return (
                            <div className="stack" key={id}>
                              <FilterPicker
                                id={id}
                                label={label}
                                options={o}
                                scope={optionScope}
                                teamId={optionTeam}
                                values={draft.filters[id] ?? []}
                                onChange={(v) => {
                                  const filters = { ...draft.filters };
                                  if (v.length) filters[id] = v;
                                  else delete filters[id];
                                  change({ filters });
                                }}
                              />
                              <button
                                className="btn btn-ghost"
                                onClick={() => {
                                  const filters = { ...draft.filters };
                                  delete filters[id];
                                  change({ filters });
                                  setAddedFilters((ids) => ids.filter((value) => value !== id));
                                }}
                              >
                                Remove filter {label}
                              </button>
                            </div>
                          );
                        })}
                      </div>
                    </>
                  )}
                </AsyncSection>
                {!localOnly && (
                  <Field
                    label="Hypothetical discount (%)"
                    hint="Savings sensitivity only — not a billing price or an actual discount."
                  >
                    <input
                      className="input"
                      type="number"
                      min="0"
                      max="100"
                      value={draft.scenario_discount_percent}
                      onChange={(e) => change({ scenario_discount_percent: Number(e.target.value) })}
                    />
                  </Field>
                )}
                <ParameterControls value={draft} onChange={change} />
                <label className="row">
                  <input type="checkbox" checked={shared} onChange={(e) => setShared(e.target.checked)} />
                  Share definition (not report data)
                </label>
              </div>
            </details>
          </section>
        ))}
    </section>
  );
}
