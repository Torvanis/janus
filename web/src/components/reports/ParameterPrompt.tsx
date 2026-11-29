/**
 * Run-time questions of a saved report: which fields the builder asks for at
 * each run, and the form a person fills in before the run is queued. The
 * server checks every answer against the runner's own access.
 */
import { useCallback, useId, useState } from 'react';
import { api } from '../../lib/api';
import type { ReportDefinition, ReportOptions, ReportParameter, ReportParameterValues, ReportPeriod } from '../../lib/reports';
import { LookupInput, type LookupOption } from '../LookupInput';
import { Modal } from '../ui';
import { PERIOD_PRESETS } from '../../lib/reportPeriods';
import { PeriodPicker } from './PeriodPicker';
import './builder.css';

const ROOT = '/api/v1/reports';

const PARAMETER_LABELS: Record<ReportParameter, string> = { team: 'The team', model: 'The models', period: 'The period' };

/** Builder checkboxes: which fields are asked for each time the saved report runs. */
export function ParameterControls({
  value,
  onChange,
}: {
  value: Pick<ReportDefinition, 'parameters' | 'scope'>;
  onChange: (patch: Partial<ReportDefinition>) => void;
}) {
  const hintId = useId();
  const chosen = value.parameters ?? [];
  const toggle = (p: ReportParameter, on: boolean) =>
    onChange({ parameters: on ? [...chosen.filter((x) => x !== p), p] : chosen.filter((x) => x !== p) });
  return (
    <fieldset className="report-parameters" aria-describedby={hintId}>
      <legend>Ask each time it runs</legend>
      {(['team', 'model', 'period'] as ReportParameter[]).map((p) => {
        const disabled = p === 'team' && value.scope !== 'team';
        return (
          <label className="row" key={p}>
            <input
              type="checkbox"
              checked={chosen.includes(p)}
              disabled={disabled && !chosen.includes(p)}
              onChange={(e) => toggle(p, e.target.checked)}
            />
            {PARAMETER_LABELS[p]}
            {disabled && <span className="secondary"> (choose Team scope first)</span>}
          </label>
        );
      })}
      <p className="field-hint" id={hintId}>
        One saved report can then serve many teams, models or periods. The values chosen here are the starting answers. A schedule
        keeps its own answers.
      </p>
    </fieldset>
  );
}

/** The problem with a run-time question setup, or ''. */
export function parametersProblem(d: Pick<ReportDefinition, 'parameters' | 'scope'>): string {
  if ((d.parameters ?? []).includes('team') && d.scope !== 'team') return 'Asking for a team needs Team scope.';
  return '';
}

/** Starting answers: the saved definition's own values. */
export function initialParameterValues(d: ReportDefinition): ReportParameterValues {
  const p = d.parameters ?? [];
  return {
    ...(p.includes('team') ? { team_id: d.team_id ?? '' } : {}),
    ...(p.includes('model') ? { models: [...(d.filters.model ?? [])] } : {}),
    ...(p.includes('period')
      ? {
          period: (d.source_period || d.period) as ReportPeriod,
          ...(d.period === 'custom' && !d.source_period ? { start: d.start, end: d.end } : {}),
        }
      : {}),
  };
}

/** What still needs an answer, in plain words, or ''. */
export function parameterValuesProblem(d: ReportDefinition, v: ReportParameterValues): string {
  const p = d.parameters ?? [];
  if (p.includes('team') && !v.team_id) return 'Choose a team.';
  if (p.includes('model') && !v.models?.length) return 'Choose at least one model.';
  if (p.includes('period')) {
    if (!v.period) return 'Choose a period.';
    if (v.period === 'custom' && !(v.start && v.end && Date.parse(v.start) < Date.parse(v.end)))
      return 'Choose a start date on or before the end date.';
  }
  return '';
}

/** Plain-words summary of bound answers, e.g. "Team: Platform · Period: Last month". */
export function describeParameterValues(
  d: Pick<ReportDefinition, 'parameters'>,
  v: ReportParameterValues | null | undefined,
  teams: { id: string; name: string }[],
): string {
  const asked = d.parameters ?? [];
  if (!asked.length || !v) return '';
  const parts: string[] = [];
  if (asked.includes('team') && v.team_id)
    parts.push(`Team: ${teams.find((t) => t.id === v.team_id)?.name ?? 'Unavailable team'}`);
  if (asked.includes('model') && v.models?.length)
    parts.push(`${v.models.length === 1 ? 'Model' : 'Models'}: ${v.models.join(', ')}`);
  if (asked.includes('period') && v.period) {
    const label = PERIOD_PRESETS.find((p) => p.id === v.period)?.label ?? v.period;
    parts.push(
      v.period === 'custom' && v.start && v.end ? `Period: ${v.start.slice(0, 10)} to ${v.end.slice(0, 10)}` : `Period: ${label}`,
    );
  }
  return parts.join(' · ');
}

/** The run-time questions themselves (team, models, period), for the run prompt and the schedule editor. */
export function ParameterFields({
  definition: d,
  teams,
  values,
  onChange,
}: {
  definition: ReportDefinition;
  teams: { id: string; name: string }[];
  values: ReportParameterValues;
  onChange: (values: ReportParameterValues) => void;
}) {
  const asked = d.parameters ?? [];
  const scope = d.scope;
  const teamId = asked.includes('team') ? (values.team_id ?? '') : (d.team_id ?? '');
  const searchModels = useCallback(
    async (query: string): Promise<LookupOption[]> => {
      if (scope === 'team' && !teamId) return [];
      const found = await api.get<ReportOptions>(
        `${ROOT}/options?${new URLSearchParams({
          scope,
          ...(teamId ? { team_id: teamId } : {}),
          dim: 'model',
          ...(query.trim() ? { q: query.trim() } : {}),
          limit: '50',
        })}`,
      );
      return found?.dimensions?.model ?? [];
    },
    [scope, teamId],
  );
  const resolve = useCallback(async (ids: string[]) => ids.map((id) => ({ id, label: id })), []);
  return (
    <>
      {asked.includes('team') && (
        <label className="field">
          <span className="field-label">Team</span>
          <select
            className="input"
            aria-label="Team"
            value={values.team_id ?? ''}
            onChange={(e) => onChange({ ...values, team_id: e.target.value })}
          >
            <option value="">Choose a team</option>
            {teams.map((t) => (
              <option key={t.id} value={t.id}>
                {t.name}
              </option>
            ))}
            {values.team_id && !teams.some((t) => t.id === values.team_id) && (
              <option value={values.team_id}>Unavailable team</option>
            )}
          </select>
        </label>
      )}
      {asked.includes('model') && (
        <div className="report-filter">
          <span className="field-label" aria-hidden="true">
            Models
          </span>
          <LookupInput
            label="Models"
            value={values.models ?? []}
            onChange={(models) => onChange({ ...values, models })}
            search={searchModels}
            resolve={resolve}
            placeholder="Type to search models"
            debounceMs={300}
          />
        </div>
      )}
      {asked.includes('period') && (
        <PeriodPicker
          value={{ period: values.period ?? 'last_30_days', start: values.start, end: values.end, timezone: d.timezone }}
          onChange={(patch) =>
            onChange({
              ...values,
              ...(patch.period ? { period: patch.period } : {}),
              ...(patch.start !== undefined ? { start: patch.start || undefined } : {}),
              ...(patch.end !== undefined ? { end: patch.end || undefined } : {}),
            })
          }
        />
      )}
    </>
  );
}

/** Form shown before a saved report with run-time questions is queued. */
export function ParameterPrompt({
  report,
  teams,
  busy,
  error,
  onRun,
  onClose,
}: {
  report: { id: string; definition: ReportDefinition };
  teams: { id: string; name: string }[];
  busy: boolean;
  error?: string;
  onRun: (values: ReportParameterValues) => void;
  onClose: () => void;
}) {
  const d = report.definition;
  const [values, setValues] = useState<ReportParameterValues>(() => initialParameterValues(d));
  const problem = parameterValuesProblem(d, values);
  const formId = useId();
  return (
    <Modal
      open
      onClose={onClose}
      title={`Run ${d.name}`}
      description="This report asks for a few choices before it runs. Your access decides what it can include."
      footer={
        <div className="row">
          <button className="btn btn-ghost" type="button" onClick={onClose}>
            Cancel
          </button>
          <button className="btn btn-primary" type="submit" form={formId} disabled={busy || !!problem}>
            {busy ? 'Starting…' : 'Run report'}
          </button>
        </div>
      }
    >
      <form
        id={formId}
        className="stack report-parameter-form"
        onSubmit={(e) => {
          e.preventDefault();
          if (!problem) onRun(values);
        }}
      >
        <ParameterFields definition={d} teams={teams} values={values} onChange={setValues} />
        {problem && <p className="secondary">{problem}</p>}
        {error && (
          <p role="alert" className="banner banner-danger">
            {error}
          </p>
        )}
      </form>
    </Modal>
  );
}
