/**
 * Report operations (admin): types, API calls and plain-language labels.
 * UI copy rule: no "cube", "lease" or "chunk" — say hourly summaries,
 * worker and part.
 */
import { api } from './api';

export interface ReportOpsProgress {
  done: number;
  total: number;
  percent: number;
  unit: string;
  chunks_done: number;
  chunks_total: number;
}

export interface ReportOpsQueued {
  run_id: string;
  report_name: string;
  owner_user_id: string;
  owner_name: string;
  lane: 'interactive' | 'schedule' | string;
  position: number | null;
  queued_at: string;
  waiting_seconds: number;
  resuming: boolean;
}

export interface ReportOpsRunning {
  run_id: string;
  report_name: string;
  owner_user_id: string;
  owner_name: string;
  lane: string;
  phase: string;
  progress: ReportOpsProgress;
  started_at: string | null;
  running_seconds: number;
  worker: string;
  heartbeat_at: string | null;
  heartbeat_age_seconds: number | null;
  attempts: number;
  stale: boolean;
  blocker: string;
}

export interface ReportOpsFailure {
  cause: string;
  count: number;
  latest_run_id: string;
  latest_message: string;
  latest_at: string;
  latest_retryable: boolean;
  latest_owner_name: string;
}

export interface ReportRetention {
  result_days: number;
  run_days: number;
  deleted_user_reports: 'transfer' | 'delete';
  transfer_to_user_id: string;
  audit_all_views: boolean;
}

export interface ReportOpsSnapshot {
  generated_at: string;
  slots: { max: number; schedule_slots: number; running: number };
  queue_by_lane: Record<string, number>;
  queue: ReportOpsQueued[];
  queue_blocker: string;
  running: ReportOpsRunning[];
  failure_window: string;
  failures_total: number;
  failures: ReportOpsFailure[];
  summaries: {
    initialized: boolean;
    complete_to: string | null;
    lag_seconds: number | null;
    backfill_done: boolean;
    hours_done: number;
    hours_total: number;
    stale: boolean;
    /** Hours of the last 30 days whose endpoint or app values were too many to summarize (read live instead). */
    capped_hours?: number;
    /** Hours re-summarized because requests arrived late; the latest repair. */
    late_repairs?: number;
    late_repaired_at?: string | null;
    /** When the late-request check last finished a pass over late_lookback_hours. */
    late_checked_at?: string | null;
    late_lookback_hours?: number;
  };
  retention: ReportRetention;
}

export const REPORT_OPS_PATH = '/api/v1/admin/reports/operations';
export const REPORT_RETENTION_PATH = '/api/v1/admin/reports/retention';

export const getReportOperations = () => api.get<ReportOpsSnapshot>(REPORT_OPS_PATH);
export const saveReportRetention = (v: ReportRetention) => api.put<{ retention: ReportRetention }>(REPORT_RETENTION_PATH, v);
export const cancelReportRun = (id: string) => api.post(`/api/v1/reports/runs/${encodeURIComponent(id)}/cancel`, {});
export const retryReportRunForOwner = (id: string) => api.post(`/api/v1/admin/reports/runs/${encodeURIComponent(id)}/retry`, {});

const causeLabels: Record<string, string> = {
  too_large: 'Too much data',
  timeout: 'Took too long',
  access_changed: 'Access changed',
  worker_lost: 'Worker stopped',
  canceled: 'Canceled',
  invalid_definition: 'Settings no longer valid',
  internal: 'Server error',
};

export const causeLabel = (cause: string) => causeLabels[cause] ?? 'Other problem';

const phaseLabels: Record<string, string> = {
  planning: 'Planning',
  scanning: 'Reading data',
  merging: 'Combining parts',
  saving: 'Saving',
};

export const phaseLabel = (phase: string) => phaseLabels[phase] ?? 'Working';

export const laneLabel = (lane: string) => (lane === 'schedule' ? 'Scheduled' : 'On demand');

/** "12 s", "3 min 5 s", "2 h 4 min", "3 d 2 h". */
export function formatSeconds(total: number | null | undefined): string {
  if (total === null || total === undefined || !Number.isFinite(total)) return '—';
  const s = Math.max(0, Math.round(total));
  if (s < 60) return `${s} s`;
  const m = Math.floor(s / 60);
  if (m < 60) return s % 60 ? `${m} min ${s % 60} s` : `${m} min`;
  const h = Math.floor(m / 60);
  if (h < 48) return m % 60 ? `${h} h ${m % 60} min` : `${h} h`;
  const d = Math.floor(h / 24);
  return h % 24 ? `${d} d ${h % 24} h` : `${d} d`;
}

/**
 * The end of the newest whole summarized hour, in plain words: "2:00 PM" on
 * the same day as now, "Nov 24" on an earlier one. Being an hour or so behind
 * is normal: summaries cover only finished hours, and reports read the newer
 * minutes live from the request log.
 */
export function summariesThrough(completeTo: string | null, now: Date = new Date()): string {
  const at = completeTo ? new Date(completeTo) : null;
  if (!at || !Number.isFinite(at.getTime())) return '—';
  // Within a day the hour alone is clear (11:00 PM is still "through 11 PM" just after midnight).
  const age = now.getTime() - at.getTime();
  if (age >= 0 && age < 24 * 3600 * 1000) return at.toLocaleTimeString('en-US', { hour: 'numeric', minute: '2-digit' });
  return at.toLocaleDateString('en-US', { month: 'short', day: 'numeric' });
}

/**
 * Plain-words notes on the hourly summaries' safeguards: hours whose endpoint
 * or app values were read live because there were too many to summarize, and
 * hours re-summarized after late requests. Empty when there is nothing to say.
 */
export function summariesGuardNotes(sum: ReportOpsSnapshot['summaries'], now: Date = new Date()): string[] {
  const out: string[] = [];
  const capped = sum.capped_hours ?? 0;
  if (capped > 0)
    out.push(
      `${capped} busy hour${capped === 1 ? '' : 's'} in the last 30 days had too many endpoints or apps to summarize; reports by endpoint or app read ${capped === 1 ? 'it' : 'them'} from the request log.`,
    );
  const late = sum.late_repairs ?? 0;
  if (late > 0)
    out.push(
      `${late} hour${late === 1 ? ' was' : 's were'} summarized again after late requests arrived (latest ${summariesThrough(sum.late_repaired_at ?? null, now)}).`,
    );
  return out;
}

/** Ranks what an admin should look at first; empty = all calm. */
export function reportOpsAttention(s: ReportOpsSnapshot): string[] {
  const out: string[] = [];
  const stale = s.running.filter((r) => r.stale).length;
  if (stale) out.push(`${stale} running report${stale === 1 ? ' has' : 's have'} not reported progress for over a minute.`);
  if (s.queue_blocker) out.push(s.queue_blocker);
  if (s.summaries.stale && s.summaries.lag_seconds !== null)
    out.push(`Hourly summaries are ${formatSeconds(s.summaries.lag_seconds)} behind, so reports read more raw data.`);
  if (s.failures_total) out.push(`${s.failures_total} report${s.failures_total === 1 ? '' : 's'} failed in the last 24 hours.`);
  return out;
}
