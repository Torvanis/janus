import type { ReportDrill } from './reportDrill';
import type { CalculatedField, PivotSpec } from './reportCalc';

/** Every period name the server accepts (internal/reporting Periods). */
export type ReportPeriod =
  | 'today'
  | 'yesterday'
  | 'last_7_days'
  | 'last_30_days'
  | 'last_90_days'
  | 'this_month'
  | 'previous_month'
  | 'this_quarter'
  | 'previous_quarter'
  | 'year_to_date'
  | 'custom';
export interface ReportDefinition {
  version: number;
  name: string;
  template: string;
  scope: 'self' | 'team' | 'organization';
  team_id?: string;
  start?: string;
  end?: string;
  period: ReportPeriod;
  source_period?: ReportPeriod;
  timezone: string;
  compare: boolean;
  group_mode: 'historical' | 'current';
  dimensions: string[];
  metrics: string[];
  filters: Record<string, string[]>;
  sections: string[];
  scenario_discount_percent: number;
  /** Percentiles: estimated from hourly summaries (default) or exact (periods up to 7 days). */
  precision?: 'approximate' | 'exact' | '';
  /** Keep only the N largest groups per table ('main', '*' or a section id); the rest become "Other". */
  top_n?: Record<string, number>;
  /** Metric that ranks the groups; empty uses the table's first metric. */
  top_n_metric?: string;
  /** Baseline when compare is on; empty means the previous period. */
  compare_to?: CompareTo | '';
  /** Custom baseline [compare_start, compare_end) (RFC 3339), with compare_to 'custom'. */
  compare_start?: string;
  compare_end?: string;
  /** Mark changes of at least this many percent, up or down (0 or absent: none). */
  compare_highlight_percent?: number;
  /** Fields asked for each time the saved report runs. */
  parameters?: ReportParameter[];
  /** Up to 10 columns computed from the metrics after the report runs. */
  calculated?: CalculatedField[];
  /** Pivot view per table ('main' or a section id); the reader opens it and spreadsheets add it. */
  pivot?: Record<string, PivotSpec>;
  /** Options for the spend forecast and chargeback sections. */
  finance?: FinanceOptions;
  /** Provider SLA targets (the provider_sla section); absent fields use 99.5% and 10,000 ms. */
  sla?: ReportSLATarget;
  /** The model change the migration section measures. */
  migration?: ReportMigration;
  /** Unused-credentials threshold (the credentials section); absent uses 30 days. */
  credentials?: { stale_days?: number };
}
/** Spend forecast and chargeback options; empty fields take the defaults. */
export interface FinanceOptions {
  /** Recent-trend window of the forecast, 1–90 days (default 7). */
  trend_days?: number;
  /** Flag a budget at risk when the high projection reaches this percent of it (default 100). */
  at_risk_percent?: number;
  /** Chargeback grouping (default cost_center). */
  allocate_by?: 'cost_center' | 'project' | 'team' | '';
  /** Chargeback line items: a grouping, or 'none' (default model). */
  line_items?: string;
  /** Leave spend with no allocation out of the chargeback table. */
  hide_unallocated?: boolean;
  /** Printed on the statement PDF. */
  bill_to?: string;
  note?: string;
}
export interface ReportSLATarget {
  availability_percent?: number;
  latency_p95_ms?: number;
}
export interface ReportMigration {
  from_model: string;
  to_model: string;
  /** RFC 3339 instant; the report period is split here into before and after. */
  change_at: string;
}
export type CompareTo = 'previous_period' | 'same_period_last_year' | 'custom';
export type ReportParameter = 'team' | 'model' | 'period';
/** Answers to a saved report's run-time questions. */
export interface ReportParameterValues {
  team_id?: string;
  models?: string[];
  period?: ReportPeriod;
  start?: string;
  end?: string;
}
/** The baseline of a compared result. */
export interface ReportComparison {
  compare_to: CompareTo | string;
  start: string;
  end: string;
  highlight_percent?: number;
}
export interface ReportColumn {
  key: string;
  label: string;
  unit: string;
  /**
   * A money column of amounts per request (or per token): an average or a
   * money/count ratio, not a total. It shows the exact amount (formatUSD),
   * where money totals read "<$0.01".
   */
  per_unit?: boolean;
}

/**
 * The unit a report column's values are formatted in: USD_PER_UNIT for a
 * per-request money column (exact amounts), otherwise the column's own unit.
 */
export const USD_PER_UNIT = 'usd_per_unit';
export function valueUnit(column: { unit?: string; per_unit?: boolean }): string {
  const unit = column.unit ?? '';
  return column.per_unit && /^USD$/i.test(unit.trim()) ? USD_PER_UNIT : unit;
}
export interface ReportRow {
  dimensions: Record<string, string>;
  values: Record<string, number | null>;
  /** Values that are estimates; the exact value lies between low and high. */
  approx?: Record<string, ReportApprox>;
}
export interface ReportApprox {
  low: number;
  high: number;
}
export interface ReportPlanPeriod {
  period: 'current' | 'previous' | string;
  start: string;
  end: string;
  cube_hours: number;
  cube_rows: number;
  raw_ranges: number;
  raw_rows: number;
  latest_event_at?: string | null;
}
/** Where a result's figures came from. */
export interface ReportPlan {
  engine: 'planner' | 'raw' | string;
  precision: 'approximate' | 'exact' | string;
  fallback?: string;
  cube_watermark?: string | null;
  periods: ReportPlanPeriod[];
}
export interface ReportSection {
  id: string;
  title: string;
  columns: ReportColumn[];
  rows: ReportRow[];
  notes: string[];
}
export interface ReportResult {
  version: number;
  definition: ReportDefinition;
  generated_at: string;
  data_cutoff: string;
  start: string;
  end: string;
  columns: ReportColumn[];
  rows: ReportRow[];
  totals: Record<string, number | null>;
  comparison_reliable?: boolean;
  comparison_warnings?: string[];
  previous_totals?: Record<string, number | null>;
  warnings: string[];
  sections: ReportSection[];
  source_rows: number;
  totals_approx?: Record<string, ReportApprox>;
  previous_totals_approx?: Record<string, ReportApprox>;
  /** Every request before this instant is included. */
  data_as_of?: string | null;
  plan?: ReportPlan | null;
  /** The baseline period, when the report compares. */
  comparison?: ReportComparison | null;
}
export type ReportRunStatus = 'queued' | 'running' | 'complete' | 'failed' | 'cancelled' | 'expired';
export type ReportErrorCode =
  '' | 'too_large' | 'timeout' | 'access_changed' | 'worker_lost' | 'canceled' | 'invalid_definition' | 'internal';
export type ReportFix =
  '' | 'turn_off_compare' | 'shorten_period' | 'narrow_filters' | 'fewer_groupings' | 'retry' | 'review_access' | 'edit_report';
export interface ReportRun {
  id: string;
  report_id?: string;
  owner_user_id: string;
  status: ReportRunStatus;
  /** Older runs may still report the legacy running/finishing phases. */
  phase?: ReportPhase | 'running' | 'finishing';
  /** Scheduled runs use their own capped lane. */
  lane?: 'interactive' | 'schedule';
  /** 1 = next to start. Only set while queued. */
  queue_position?: number | null;
  /** Seconds until a queued run is expected to start; null when unknown. */
  eta_start_seconds?: number | null;
  progress?: ReportProgress;
  /** Seconds left for a running run; null while the server is still estimating. */
  eta_seconds?: number | null;
  /** Source rows read so far. */
  rows_scanned?: number;
  data_as_of?: string | null;
  definition: ReportDefinition;
  result?: ReportResult;
  /** Plain-language failure message, or empty. */
  error?: string;
  error_code?: ReportErrorCode;
  suggested_fix?: ReportFix;
  /** Retrying the same frozen definition can succeed. */
  retryable?: boolean;
  created_at: string;
  started_at?: string | null;
  completed_at?: string | null;
  heartbeat_at?: string | null;
  result_purged_at?: string | null;
  expires_at?: string;
  attempts: number;
  /** Times a server shut down mid-run and another one continued it. */
  requeue_count?: number;
  schedule_id?: string;
  /** Drill-down path of a run derived from another run's row; absent otherwise. */
  drill?: ReportDrill | null;
}
export type ReportPhase = 'queued' | 'planning' | 'scanning' | 'merging' | 'saving' | 'done';
export interface ReportProgress {
  done: number;
  total: number;
  percent: number;
  unit: 'rows' | 'chunks' | string;
  chunks_done: number;
  chunks_total: number;
}
/** GET /reports/runs: one page, newest first. */
export interface ReportRunPage {
  runs: ReportRun[];
  next_cursor?: string | null;
  has_more?: boolean;
}
/** The size estimate a too_large pre-flight refusal carries. */
export interface ReportEstimate {
  known: boolean;
  current_requests: number;
  previous_requests?: number | null;
  limit: number;
}
/** GET/POST /reports/estimate: the size check the builder previews. */
export interface ReportPreflight {
  estimate: ReportEstimate & {
    engine?: string;
    /** Every matching request of the period (raw counts only when refused). */
    total_requests?: number;
    previous_total_requests?: number | null;
    estimated_seconds?: number | null;
    chunks?: number;
  };
  admitted: boolean;
  cause?: string;
  suggested_fix?: ReportFix;
  message?: string;
}
export interface SavedReport {
  id: string;
  owner_user_id: string;
  definition: ReportDefinition;
  shared: boolean;
  revision: number;
  created_at: string;
  updated_at: string;
}
export interface ReportSchedule {
  id: string;
  owner_user_id?: string;
  report_id: string;
  frequency: 'daily' | 'weekly' | 'monthly';
  timezone: string;
  at: string;
  weekday: number;
  monthday: number;
  enabled: boolean;
  next_run_at?: string;
  /** Latest run this schedule created; all empty/null before the first run. */
  last_run_id?: string;
  last_run_at?: string | null;
  last_status?: ReportRunStatus | '';
  last_error?: string;
  last_error_code?: ReportErrorCode;
  /** Who is told and how (people, teams, groups; in-app, email, webhooks). */
  delivery?: import('./reportDelivery').ReportScheduleDelivery;
  /** Failed runs in a row; at the limit the schedule pauses itself. */
  consecutive_failures?: number;
  /** Set while the schedule is paused after repeated failures. */
  paused_at?: string | null;
  paused_reason?: string;
  /** Answers to the report's run-time questions, used by every scheduled run. */
  parameters?: ReportParameterValues | null;
}
export interface ReportBudget {
  id: string;
  owner_user_id?: string;
  name: string;
  scope: 'user' | 'team' | 'organization';
  subject_id: string;
  amount_nanousd: number;
  start: string;
  end: string;
}
export interface Catalog {
  version: number;
  dimensions: { id: string; label: string; unit: string; description: string }[];
  metrics: { id: string; label: string; unit: string; description: string }[];
  templates: ReportDefinition[];
}
export interface ReportOptions {
  dimensions: Record<string, { id: string; label: string }[]>;
  /** More values exist than were returned: search with ?dim=&q=. */
  truncated?: Record<string, boolean>;
  /** Values came from recent traffic only and may omit older ones. */
  sampled?: Record<string, boolean>;
  /** Dimensions whose values could not be read right now. */
  unavailable?: string[];
  window_days?: number;
}
export const activeRun = (run?: ReportRun) => run?.status === 'queued' || run?.status === 'running';
/** How often an open run (and the active-run list) is re-read while a run is queued or running. */
export const RUN_POLL = {
  /** Every second for the first ten seconds after the view starts watching: most reports finish quickly. */
  fastMs: 1_000,
  fastForMs: 10_000,
  normalMs: 2_000,
  /** Long runs settle to every five seconds after the first minute. */
  slowAfterMs: 60_000,
  slowMs: 5_000,
  /**
   * A hidden tab still checks, slowly, so a tab left in the background (or
   * driven by automation) never shows a stale "Waiting in queue"; showing the
   * tab again re-reads at once.
   */
  hiddenMs: 15_000,
} as const;
/** Milliseconds until the next re-read of an active run, or false once nothing is active. */
export function runPollInterval(active: boolean, watchedForMs: number, hidden: boolean): number | false {
  if (!active) return false;
  if (hidden) return RUN_POLL.hiddenMs;
  if (watchedForMs < RUN_POLL.fastForMs) return RUN_POLL.fastMs;
  if (watchedForMs < RUN_POLL.slowAfterMs) return RUN_POLL.normalMs;
  return RUN_POLL.slowMs;
}
export const isCostMetric = (id: string, unit = '') => /cost|spend|saving|price|usd|discount/i.test(`${id} ${unit}`);

/** Milliseconds for a real timestamp; null for missing, unparsable or zero-value (year 1) times. */
export function timeMs(value?: string | null): number | null {
  if (!value) return null;
  const ms = Date.parse(value);
  // Anything before 2000 is a zero/placeholder time, never a real run time.
  return Number.isFinite(ms) && ms >= Date.UTC(2000, 0, 1) ? ms : null;
}
/** "under 1 s", "45 s", "1 min 12 s", "2 h 5 min", "3 d 4 h". Negative input reads as under 1 s; unknown as 0 s. */
export function formatDuration(seconds: number): string {
  if (!Number.isFinite(seconds)) return '0 s';
  // A run that took 0.4 s did not take "0 s".
  if (seconds < 1) return 'under 1 s';
  const s = Math.floor(seconds);
  if (s < 60) return `${s} s`;
  if (s < 3600) {
    const rest = s % 60;
    return rest ? `${Math.floor(s / 60)} min ${rest} s` : `${Math.floor(s / 60)} min`;
  }
  if (s < 86400) {
    const min = Math.floor((s % 3600) / 60);
    return min ? `${Math.floor(s / 3600)} h ${min} min` : `${Math.floor(s / 3600)} h`;
  }
  const h = Math.floor((s % 86400) / 3600);
  return h ? `${Math.floor(s / 86400)} d ${h} h` : `${Math.floor(s / 86400)} d`;
}
/** Seconds between two timestamps, or null when either is missing. */
export function durationSeconds(from?: string | null, to?: string | null | number): number | null {
  const start = timeMs(from);
  const end = typeof to === 'number' ? to : timeMs(to);
  if (start === null || end === null) return null;
  return Math.max(0, (end - start) / 1000);
}
/** The run's phase with legacy names mapped: running → scanning, finishing → saving. */
export function runPhase(run: Pick<ReportRun, 'status' | 'phase'>): ReportPhase {
  if (run.status === 'queued') return 'queued';
  if (run.status !== 'running') return 'done';
  switch (run.phase) {
    case 'planning':
    case 'scanning':
    case 'merging':
    case 'saving':
      return run.phase;
    case 'finishing':
      return 'saving';
    default:
      return 'scanning';
  }
}
export const phaseLabel: Record<Exclude<ReportPhase, 'queued' | 'done'>, string> = {
  planning: 'Planning…',
  scanning: 'Reading data',
  merging: 'Combining results',
  saving: 'Saving the result',
};
const SIX_HOURS = 6 * 3600;
/** "40 s", "3 min", "1 h 20 min": rounded so the estimate never looks more precise than it is. */
function roughDuration(seconds: number): string {
  const s = Math.max(0, seconds);
  if (s < 60) return `${Math.max(5, Math.round(s / 5) * 5)} s`;
  if (s < 3600) return `${Math.max(1, Math.round(s / 60))} min`;
  const minutes = Math.round(s / 300) * 5;
  const h = Math.floor(minutes / 60);
  const min = minutes % 60;
  return min ? `${h} h ${min} min` : `${h} h`;
}
/** Time left for a running run: null means the server is still estimating. */
export function formatTimeLeft(seconds?: number | null): string {
  if (seconds == null || !Number.isFinite(seconds)) return 'Estimating time left…';
  if (seconds > SIX_HOURS) return 'More than 6 hours left';
  if (seconds <= 2) return 'Almost done';
  return `About ${roughDuration(seconds)} left`;
}
/** "starts in about 1 min" for a queued run; empty when the server has no estimate. */
export function formatStartEstimate(seconds?: number | null): string {
  if (seconds == null || !Number.isFinite(seconds)) return '';
  if (seconds > SIX_HOURS) return 'starts in more than 6 hours';
  if (seconds <= 2) return 'starts soon';
  return `starts in about ${roughDuration(seconds)}`;
}
/** "1.2 million requests read", "3,412 requests read". */
export function formatRowsRead(rows?: number | null): string {
  if (rows == null || !Number.isFinite(rows) || rows <= 0) return '';
  const n = Math.round(rows);
  const big = (value: number, word: string) =>
    `${new Intl.NumberFormat('en-US', { maximumFractionDigits: 1 }).format(value)} ${word} requests read`;
  if (n >= 1e9) return big(n / 1e9, 'billion');
  if (n >= 1e6) return big(n / 1e6, 'million');
  return `${n.toLocaleString('en-US')} ${n === 1 ? 'request' : 'requests'} read`;
}
/** Progress percent 0–100, or null when the server has no work total yet. */
export function progressPercent(run: ReportRun): number | null {
  const p = run.progress;
  if (!p || !(p.total > 0) || !Number.isFinite(p.percent)) return null;
  return Math.min(100, Math.max(0, Math.round(p.percent)));
}
/** One calm status line for a run. `now` drives the running clock; null leaves the clock out. */
export function runProgressText(run: ReportRun, now: number | null): string {
  if (run.status === 'queued') {
    const parts = ['Waiting in queue'];
    if (run.queue_position && run.queue_position > 0) parts.push(`position ${run.queue_position.toLocaleString('en-US')}`);
    const start = formatStartEstimate(run.eta_start_seconds);
    if (start) parts.push(start);
    return parts.join(' · ');
  }
  if (run.status === 'running') {
    const phase = runPhase(run);
    if (phase === 'saving') return `${phaseLabel.saving}…`;
    const label = phaseLabel[phase as keyof typeof phaseLabel];
    const elapsed = now === null ? null : durationSeconds(run.started_at, now);
    return elapsed === null ? label : `${label} · ${formatDuration(elapsed)}`;
  }
  return runStatusLabel[run.status];
}
/** Exact precision is only accepted for periods of at most 7 days. */
export const EXACT_MAX_SECONDS = 7 * 24 * 3600;
export function exactPrecisionAllowed(d: Pick<ReportDefinition, 'period' | 'start' | 'end'>): boolean {
  if (d.period === 'today' || d.period === 'yesterday' || d.period === 'last_7_days') return true;
  if (d.period !== 'custom') return false;
  const start = Date.parse(d.start ?? '');
  const end = Date.parse(d.end ?? '');
  return Number.isFinite(start) && Number.isFinite(end) && end > start && end - start <= EXACT_MAX_SECONDS * 1000;
}
export const runStatusLabel: Record<ReportRunStatus, string> = {
  queued: 'Waiting in queue',
  running: 'Running',
  complete: 'Ready',
  failed: 'Failed',
  cancelled: 'Canceled',
  expired: 'Expired',
};
/** Button text for each suggested fix. */
export const fixLabel: Record<Exclude<ReportFix, ''>, string> = {
  turn_off_compare: 'Turn off comparison and run again',
  shorten_period: 'Choose a shorter period',
  narrow_filters: 'Add filters to narrow the report',
  fewer_groupings: 'Use fewer groupings',
  retry: 'Retry',
  review_access: 'Edit the report',
  edit_report: 'Edit the report',
};
/** "about 1,240,000 requests; limit 250,000" (adds the previous period when compared). */
export function formatEstimate(e?: ReportEstimate | null): string {
  if (!e || !e.known) return '';
  const n = (v: number) => Math.round(v).toLocaleString('en-US');
  const previous = typeof e.previous_requests === 'number' ? ` (previous period about ${n(e.previous_requests)})` : '';
  return `about ${n(e.current_requests)} requests${previous}; limit ${n(e.limit)}`;
}
