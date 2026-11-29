/**
 * Saved-report versions: API calls and the plain "What changed" comparison.
 * UI copy rule: versions, "What changed" and "Restore" — never git words.
 */
import { api } from './api';
import type { ReportDefinition } from './reports';

export interface ReportVersion {
  report_id: string;
  revision: number;
  definition: ReportDefinition;
  shared: boolean;
  author_user_id: string;
  author_name: string;
  restored_from: number | null;
  created_at: string;
  current: boolean;
}

export const listReportVersions = (id: string) =>
  api.get<{ revisions: ReportVersion[]; current_revision: number }>(`/api/v1/reports/${encodeURIComponent(id)}/revisions`);

export const restoreReportVersion = (id: string, n: number, current: number) =>
  api.post<{ report: { revision: number } }>(`/api/v1/reports/${encodeURIComponent(id)}/revisions/${n}/restore`, {
    revision: current,
  });

/** Display names for catalog ids (metrics, dimensions, sections). */
export type Labels = Record<string, string>;

const periodLabels: Record<string, string> = {
  today: 'Today',
  yesterday: 'Yesterday',
  last_7_days: 'Last 7 days',
  last_30_days: 'Last 30 days',
  last_90_days: 'Last 90 days',
  this_month: 'This month',
  previous_month: 'Last month',
  this_quarter: 'This quarter',
  previous_quarter: 'Last quarter',
  year_to_date: 'Year to date',
  custom: 'Custom dates',
};

const scopeLabels: Record<string, string> = { self: 'Only me', team: 'Team', organization: 'Organization' };
const groupModeLabels: Record<string, string> = { historical: 'At the time of each request', current: 'As of today' };

function humanize(id: string): string {
  const s = id.replaceAll('_', ' ').trim();
  return s ? s.charAt(0).toUpperCase() + s.slice(1) : id;
}

const label = (labels: Labels, id: string) => labels[id] ?? humanize(id);

function listChange(name: string, before: string[] = [], after: string[] = [], labels: Labels): string | null {
  const added = after.filter((x) => !before.includes(x)).map((x) => label(labels, x));
  const removed = before.filter((x) => !after.includes(x)).map((x) => label(labels, x));
  const parts: string[] = [];
  if (added.length) parts.push(`added ${added.join(', ')}`);
  if (removed.length) parts.push(`removed ${removed.join(', ')}`);
  if (!parts.length && before.join('\u0000') !== after.join('\u0000')) parts.push('order changed');
  return parts.length ? `${name}: ${parts.join('; ')}` : null;
}

function periodText(d: ReportDefinition): string {
  if (d.period === 'custom' && (d.start || d.end)) return `${d.start?.slice(0, 10) ?? '…'} to ${d.end?.slice(0, 10) ?? '…'}`;
  return periodLabels[d.period] ?? humanize(d.period);
}

const onOff = (v: boolean) => (v ? 'On' : 'Off');

/**
 * Field-level differences between two versions, one plain line per field,
 * e.g. "Period: Last 7 days → Last 30 days" or "Metrics: added Cost".
 */
export function describeChanges(before: ReportDefinition, after: ReportDefinition, labels: Labels = {}): string[] {
  const out: string[] = [];
  const scalar = (name: string, a: string, b: string) => {
    if (a !== b) out.push(`${name}: ${a || '(none)'} → ${b || '(none)'}`);
  };
  scalar('Name', before.name, after.name);
  if (before.scope !== after.scope)
    scalar('Who', scopeLabels[before.scope] ?? before.scope, scopeLabels[after.scope] ?? after.scope);
  else if (before.scope === 'team' && (before.team_id ?? '') !== (after.team_id ?? '')) out.push('Team: a different team');
  scalar('Period', periodText(before), periodText(after));
  scalar('Time zone', before.timezone, after.timezone);
  if (!!before.compare !== !!after.compare)
    out.push(`Compare with the previous period: ${onOff(!!before.compare)} → ${onOff(!!after.compare)}`);
  if (before.group_mode !== after.group_mode)
    scalar(
      'Team membership',
      groupModeLabels[before.group_mode] ?? before.group_mode,
      groupModeLabels[after.group_mode] ?? after.group_mode,
    );
  for (const line of [
    listChange('Group by', before.dimensions, after.dimensions, labels),
    listChange('Metrics', before.metrics, after.metrics, labels),
    listChange('Sections', before.sections, after.sections, labels),
  ])
    if (line) out.push(line);
  const dims = [...new Set([...Object.keys(before.filters ?? {}), ...Object.keys(after.filters ?? {})])].sort();
  for (const dim of dims) {
    const a = before.filters?.[dim] ?? [];
    const b = after.filters?.[dim] ?? [];
    const added = b.filter((x) => !a.includes(x));
    const removed = a.filter((x) => !b.includes(x));
    if (!added.length && !removed.length) continue;
    const parts: string[] = [];
    if (added.length) parts.push(`added ${added.join(', ')}`);
    if (removed.length) parts.push(`removed ${removed.join(', ')}`);
    out.push(`Filter ${label(labels, dim)}: ${parts.join('; ')}`);
  }
  if ((before.scenario_discount_percent ?? 0) !== (after.scenario_discount_percent ?? 0))
    out.push(`What-if discount: ${before.scenario_discount_percent ?? 0}% → ${after.scenario_discount_percent ?? 0}%`);
  return out;
}
