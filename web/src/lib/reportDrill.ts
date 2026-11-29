/**
 * Report drill-down: breadcrumbs of a derived run, the next groupings to
 * offer, and the administrators' link from a report row to the request log
 * with the same period, scope and filters.
 */
import type { ReportDefinition } from './reports';

/** Deepest drill-down path the server accepts (levels below the starting report). */
export const DRILL_MAX_DEPTH = 5;

export interface ReportDrillStep {
  run_id: string;
  dimension: string;
  value: string;
  label: string;
  next_dimension: string;
}
/** A derived run's path from the report it started at; the last step is the run itself. */
export interface ReportDrill {
  parent_run_id: string;
  root_run_id: string;
  root_name: string;
  path: ReportDrillStep[];
}
/** The row value a person picked: dimension, raw value, display label and the table it came from. */
export interface DrillTarget {
  table: string;
  dimension: string;
  value: string;
  label: string;
}
export interface DrillChoice {
  id: string;
  label: string;
}
export interface Crumb {
  runID: string;
  text: string;
  current: boolean;
}

/** Report name, then one "Dimension: value" crumb per level; the last is the current run. */
export function drillCrumbs(drill: ReportDrill | null | undefined, dimensionLabel: (id: string) => string): Crumb[] {
  if (!drill?.path.length) return [];
  return [
    { runID: drill.root_run_id, text: drill.root_name || 'Report', current: false },
    ...drill.path.map((step, i) => ({
      runID: step.run_id,
      text: `${dimensionLabel(step.dimension)}: ${step.label || step.value}`,
      current: i === drill.path.length - 1,
    })),
  ];
}

/** Groupings offered first; the rest of the catalog goes under "another field". */
const SUGGESTED = ['user', 'model', 'team', 'day'];

/**
 * Next groupings after narrowing to one value of `dimension`: every catalog
 * dimension except that one and those the report already narrows to one
 * value (grouping by them would show a single row).
 */
export function nextDimensionChoices(
  dimension: string,
  definition: Pick<ReportDefinition, 'filters'>,
  catalog: DrillChoice[],
): { suggested: DrillChoice[]; more: DrillChoice[] } {
  const pinned = new Set([
    dimension,
    ...Object.entries(definition.filters ?? {})
      .filter(([, values]) => values?.length === 1)
      .map(([id]) => id),
  ]);
  const open = catalog.filter((item) => !pinned.has(item.id));
  const suggested = SUGGESTED.flatMap((id) => open.filter((item) => item.id === id));
  return { suggested, more: open.filter((item) => !suggested.includes(item)) };
}

/** Dimensions the request log filters by, and its URL parameter for each. */
const REQUEST_LOG_PARAMS: Record<string, string> = {
  user: 'user',
  team: 'team',
  model: 'model_id',
  status: 'status',
  modality: 'modality',
  service_token: 'service_token',
};
const TIME_DIMENSIONS = new Set(['day', 'week', 'month']);

/** Offset of timezone `zone` from UTC at instant `ms`, in milliseconds. */
function zoneOffset(ms: number, zone: string): number {
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: zone,
    hourCycle: 'h23',
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  }).formatToParts(new Date(ms));
  const part = (type: string) => Number(parts.find((p) => p.type === type)?.value);
  const wall = Date.UTC(part('year'), part('month') - 1, part('day'), part('hour'), part('minute'), part('second'));
  return wall - Math.floor(ms / 1000) * 1000;
}
/** The instant local midnight starts on a calendar date in `zone` (month and day may overflow). */
function zoneMidnight(year: number, month: number, day: number, zone: string): number {
  const wall = Date.UTC(year, month, day);
  const first = wall - zoneOffset(wall, zone);
  return wall - zoneOffset(first, zone);
}
/** [from, to) of a day ("2026-11-20"), week (its first day) or month ("2026-11") bucket in `zone`. */
export function bucketRange(dimension: string, value: string, zone: string): [number, number] | null {
  const match = dimension === 'month' ? /^(\d{4})-(\d{2})$/.exec(value) : /^(\d{4})-(\d{2})-(\d{2})$/.exec(value);
  if (!match) return null;
  const [year, month, day] = [Number(match[1]), Number(match[2]) - 1, Number(match[3] ?? 1)];
  try {
    if (dimension === 'month') return [zoneMidnight(year, month, 1, zone), zoneMidnight(year, month + 1, 1, zone)];
    return [zoneMidnight(year, month, day, zone), zoneMidnight(year, month, day + (dimension === 'week' ? 7 : 1), zone)];
  } catch {
    return null;
  }
}

export interface RequestLogLink {
  href: string;
  /** Labels of report filters the request log cannot apply. Never dropped silently. */
  notApplied: string[];
}

/**
 * The administrators' request log filtered like a report row: the run's
 * period (narrowed to a day, week or month value), its scope (person or
 * team), its filters and the picked value. Filters the log cannot express
 * (other dimensions, several values, "(unknown)") are listed in notApplied
 * and carried to the log as `unfiltered`, so both pages say so.
 */
export function requestLogLink(
  run: { owner_user_id: string; definition: ReportDefinition; result?: { start: string; end: string } | null },
  target: Pick<DrillTarget, 'dimension' | 'value'> | null,
  dimensionLabel: (id: string) => string,
  /** Where the link came from, in words (shown on the request log). */
  context = '',
): RequestLogLink {
  const d = run.definition;
  const params = new URLSearchParams();
  const notApplied: string[] = [];
  let from = Date.parse(run.result?.start ?? d.start ?? '');
  let to = Date.parse(run.result?.end ?? d.end ?? '');
  if (d.scope === 'self') params.set('user', run.owner_user_id);
  if (d.scope === 'team' && d.team_id) params.set('team', d.team_id);
  const filters: Record<string, string[]> = { ...d.filters };
  if (target) filters[target.dimension] = [target.value];
  for (const [dimension, values] of Object.entries(filters).sort(([a], [b]) => a.localeCompare(b))) {
    if (!values?.length) continue;
    const only = values.length === 1 ? values[0]! : '';
    const range = only && TIME_DIMENSIONS.has(dimension) ? bucketRange(dimension, only, d.timezone || 'UTC') : null;
    const param = REQUEST_LOG_PARAMS[dimension];
    if (range) {
      from = Number.isFinite(from) ? Math.max(from, range[0]) : range[0];
      to = Number.isFinite(to) ? Math.min(to, range[1]) : range[1];
    } else if (param && only && only !== '(unknown)') {
      params.set(param, only);
    } else {
      notApplied.push(dimensionLabel(dimension));
    }
  }
  if (Number.isFinite(from) && Number.isFinite(to)) {
    params.set('range', 'custom');
    params.set('start', new Date(from).toISOString());
    // The report's end is exclusive; the request log's is inclusive.
    params.set('end', new Date(Math.max(from, to - 1)).toISOString());
  }
  const unique = [...new Set(notApplied)];
  if (unique.length) params.set('unfiltered', listText(unique));
  if (context) params.set('report', context);
  return { href: `/admin/requests?${params.toString()}`, notApplied: unique };
}

/** "project", "project and endpoint", "project, endpoint and day". */
export function listText(items: string[]): string {
  const lower = items.map((item) => item.toLowerCase());
  if (lower.length < 2) return lower.join('');
  return `${lower.slice(0, -1).join(', ')} and ${lower.at(-1)}`;
}
