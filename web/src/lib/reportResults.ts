/**
 * Results v2 for the report reader: server-paged tables, the "Other" row of
 * a capped table, and saved downloads (exports) of a finished run.
 */
import { api } from './api';
import { formatNumber } from './format';
import type { ReportColumn, ReportResult, ReportRow, ReportSection } from './reports';

/** How a groups cap shaped one table: n kept, metric ranked by, groups before the cap, groups in Other. */
export interface ReportTopN {
  n: number;
  metric: string;
  groups: number;
  other_groups: number;
}
/** A table row; `other` marks the row combining the groups a cap left out. */
export type PagedRow = ReportRow & { other?: boolean };
export type PagedSection = Omit<ReportSection, 'rows'> & {
  rows: PagedRow[];
  top_n?: ReportTopN | null;
  /** Full row count; when `paged`, `rows` holds only the first rows. */
  row_count?: number;
  paged?: boolean;
};
/** A result as results v2 returns it: a summary with previews when `paged`. */
export type PagedResult = Omit<ReportResult, 'rows' | 'sections'> & {
  rows: PagedRow[];
  sections: PagedSection[];
  rows_top_n?: ReportTopN | null;
  row_count?: number;
  paged?: boolean;
};
/** GET /reports/runs/{id}/sections/{key}: one page of one table. */
export interface ReportSectionPage {
  section: {
    key: string;
    title: string;
    columns: ReportColumn[];
    notes: string[];
    row_count: number;
    paged: boolean;
    top_n?: ReportTopN | null;
  };
  rows: PagedRow[];
  total: number;
  offset: number;
  limit: number;
  next_cursor?: string | null;
  has_more: boolean;
}
export interface SectionQuery {
  limit: number;
  offset: number;
  sort?: string;
  dir?: 'asc' | 'desc';
  q?: string;
}
export type ExportFormat = 'pdf' | 'xlsx' | 'csv' | 'json';
export type ExportStatus = 'queued' | 'running' | 'complete' | 'failed' | 'expired';
/** One saved download file of a run. */
export interface ReportExport {
  id: string;
  run_id: string;
  format: ExportFormat | string;
  status: ExportStatus;
  size: number;
  sha256?: string;
  file_name: string;
  created_at: string;
  started_at?: string | null;
  completed_at?: string | null;
  expires_at: string;
  error: string;
}
export interface ReportExportList {
  exports: ReportExport[];
  formats: string[];
}

const runPath = (runID: string) => `/api/v1/reports/runs/${encodeURIComponent(runID)}`;

/** The table keys the server uses: "main", then each section id, "~2", "~3"… for repeats. */
export function tableKeys(sections: { id: string }[]): string[] {
  const seen = new Map<string, number>([['main', 1]]);
  return sections.map((section) => {
    const n = (seen.get(section.id) ?? 0) + 1;
    seen.set(section.id, n);
    return n > 1 ? `${section.id}~${n}` : section.id;
  });
}

export function sectionPagePath(runID: string, key: string, query: SectionQuery): string {
  const params = new URLSearchParams({ limit: String(query.limit) });
  // The server pages by 1-based page number; offsets are always page-aligned here.
  params.set('page', String(Math.floor(query.offset / query.limit) + 1));
  if (query.sort) {
    params.set('sort', query.sort);
    params.set('dir', query.dir ?? 'asc');
  }
  if (query.q) params.set('q', query.q);
  return `${runPath(runID)}/sections/${encodeURIComponent(key)}?${params}`;
}
export const fetchSectionPage = (runID: string, key: string, query: SectionQuery) =>
  api.get<ReportSectionPage>(sectionPagePath(runID, key, query));

export const exportsPath = (runID: string) => `${runPath(runID)}/exports`;
export const listExports = (runID: string) => api.get<ReportExportList>(exportsPath(runID));
export const createExport = (runID: string, format: string) => api.post<{ export: ReportExport }>(exportsPath(runID), { format });
export const exportDownloadPath = (runID: string, exportID: string) =>
  `${exportsPath(runID)}/${encodeURIComponent(exportID)}/download`;
/** The direct download older servers offer (no saved files). */
export const legacyDownloadPath = (runID: string, format: string) => `${runPath(runID)}/download?format=${format}`;

export const exportPending = (e: Pick<ReportExport, 'status'>) => e.status === 'queued' || e.status === 'running';

/** "Showing 101–200 of 48,213" */
export function showingText(offset: number, shown: number, total: number): string {
  if (!total || !shown) return `Showing 0 of ${formatNumber(total)}`;
  return `Showing ${formatNumber(offset + 1)}–${formatNumber(offset + shown)} of ${formatNumber(total)}`;
}
/** "Other (37 groups)" */
export function otherLabel(topN?: ReportTopN | null): string {
  const n = topN?.other_groups ?? 0;
  return n > 0 ? `Other (${formatNumber(n)} ${n === 1 ? 'group' : 'groups'})` : 'Other';
}
/** "Top 10 by Cost; 37 smaller groups combined into Other", or "" when every group is shown. */
export function topNNote(topN: ReportTopN | null | undefined, metricLabel: string): string {
  if (!topN || !(topN.other_groups > 0)) return '';
  const n = topN.other_groups;
  return `Top ${formatNumber(topN.n)} by ${metricLabel}; ${formatNumber(n)} smaller ${n === 1 ? 'group' : 'groups'} combined into Other`;
}
/** "820 bytes", "14 KB", "1.2 MB" */
export function fileSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '';
  if (bytes < 1000) return `${bytes} ${bytes === 1 ? 'byte' : 'bytes'}`;
  const units = ['KB', 'MB', 'GB'];
  let value = bytes / 1000;
  let unit = 0;
  while (value >= 1000 && unit < units.length - 1) {
    value /= 1000;
    unit++;
  }
  return `${new Intl.NumberFormat('en-US', { maximumFractionDigits: value < 10 ? 1 : 0 }).format(value)} ${units[unit]}`;
}
/** "Available until Dec 24" (the year only when it is not this year). */
export function availableUntil(instant: string, timezone = 'UTC', now = new Date()): string {
  const date = new Date(instant);
  if (!Number.isFinite(date.getTime())) return '';
  const zone = timezone || 'UTC';
  const year = (d: Date) => new Intl.DateTimeFormat('en-US', { year: 'numeric', timeZone: zone }).format(d);
  return `Available until ${date.toLocaleDateString('en-US', {
    month: 'short',
    day: 'numeric',
    ...(year(date) !== year(now) ? { year: 'numeric' } : {}),
    timeZone: zone,
  })}`;
}
