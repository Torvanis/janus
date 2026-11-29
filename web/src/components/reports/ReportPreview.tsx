/**
 * Live size check for the report builder: as the definition changes it asks
 * the server how many requests the report would read and how long it should
 * take, then shows one calm line. A refusal shows the server's message and a
 * one-click fix. Failures hide the line; they never block Generate.
 */
import { useEffect, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { api } from '../../lib/api';
import type { ReportDefinition, ReportFix, ReportPeriod, ReportPreflight } from '../../lib/reports';
import { periodPatch } from './PeriodPicker';
import './builder.css';

const ROOT = '/api/v1/reports';
/** Wait this long after the last edit before checking. */
export const PREVIEW_DEBOUNCE_MS = 600;
/** Longer definitions go in a POST body instead of the query string. */
const GET_MAX = 3000;

/** "182,000 requests", "1.2 million requests", "1 request". */
export function formatRequests(n: number, unit = true): string {
  const v = Math.max(0, Math.round(n));
  const word = unit ? (v === 1 ? ' request' : ' requests') : '';
  const one = (x: number) => new Intl.NumberFormat('en-US', { maximumFractionDigits: 1 }).format(x);
  if (v >= 1e9) return `${one(v / 1e9)} billion${unit ? ' requests' : ''}`;
  if (v >= 1e6) return `${one(v / 1e6)} million${unit ? ' requests' : ''}`;
  // Three significant figures: an estimate should not look exact.
  const rounded = v >= 1000 ? Number(v.toPrecision(3)) : v;
  return `${rounded.toLocaleString('en-US')}${word}`;
}

/** "less than a second", "about 2 s", "about 4 min", "about 1 h 20 min". */
export function formatSeconds(s: number): string {
  if (!Number.isFinite(s) || s < 0) return '';
  if (s < 1) return 'less than a second';
  if (s < 60) return `about ${Math.round(s)} s`;
  if (s < 3600) return `about ${Math.round(s / 60)} min`;
  const minutes = Math.round(s / 300) * 5;
  const h = Math.floor(minutes / 60);
  const m = minutes % 60;
  return `about ${h} h${m ? ` ${m} min` : ''}`;
}

/** "About 182,000 requests and 1.2 million in the comparison period · about 2 s". */
export function previewSummary(p: ReportPreflight, compare: boolean): string {
  const e = p.estimate;
  const total = typeof e.total_requests === 'number' ? e.total_requests : e.known ? e.current_requests : null;
  if (total === null) return '';
  let text = total === 0 ? 'No matching requests' : `About ${formatRequests(total)}`;
  if (compare && typeof e.previous_total_requests === 'number')
    text += ` and ${formatRequests(e.previous_total_requests, false)} in the comparison period`;
  if (typeof e.estimated_seconds === 'number') {
    const t = formatSeconds(e.estimated_seconds);
    if (t) text += ` · ${t}`;
  }
  return text;
}

/** Checks the definition after edits settle; stale checks are canceled. */
export function useReportPreview(definition: ReportDefinition | null) {
  const key = definition ? JSON.stringify(definition) : '';
  const [settled, setSettled] = useState(key);
  useEffect(() => {
    const t = window.setTimeout(() => setSettled(key), PREVIEW_DEBOUNCE_MS);
    return () => window.clearTimeout(t);
  }, [key]);
  const query = useQuery({
    queryKey: ['reports', 'estimate', settled],
    queryFn: ({ signal }) =>
      settled.length > GET_MAX
        ? api.post<ReportPreflight>(`${ROOT}/estimate`, { definition: JSON.parse(settled) as unknown })
        : api.get<ReportPreflight>(`${ROOT}/estimate?${new URLSearchParams({ definition: settled })}`, { signal }),
    enabled: !!settled,
    staleTime: 30_000,
    retry: false,
  });
  const current = !!key && settled === key;
  const data =
    current && query.data && typeof query.data === 'object' && query.data.estimate && typeof query.data.admitted === 'boolean'
      ? query.data
      : undefined;
  return {
    checking: !!key && (!current || query.isFetching),
    data,
    /** The current definition would be refused. */
    refused: !!data && !data.admitted && !query.isFetching,
  };
}

/** Shorter preset to suggest, or null when there is none. */
function shorterPeriod(d: Pick<ReportDefinition, 'period' | 'start' | 'end'>): ReportPeriod | null {
  if (d.period === 'today') return null;
  if (d.period === 'yesterday') return 'today';
  if (d.period === 'last_7_days') return 'yesterday';
  if (d.period !== 'custom') return 'last_7_days';
  const span = Date.parse(d.end ?? '') - Date.parse(d.start ?? '');
  if (!Number.isFinite(span)) return null;
  if (span > 7 * 86400_000) return 'last_7_days';
  if (span > 86400_000) return 'yesterday';
  return null;
}
const shorterLabel: Partial<Record<ReportPeriod, string>> = {
  last_7_days: 'Use the last 7 days',
  yesterday: 'Use yesterday only',
  today: 'Use today only',
};

export interface PreviewFix {
  label: string;
  /** Applied to the draft directly. */
  patch?: Partial<ReportDefinition>;
  /** Or: move focus to the setting the user should change. */
  focus?: ReportFix;
}
/** The one-click fix for a refusal, from the server's suggestion and the current draft. */
export function previewFix(fix: ReportFix | undefined, d: ReportDefinition): PreviewFix | null {
  switch (fix) {
    case 'turn_off_compare':
      return d.compare ? { label: 'Turn off comparison', patch: { compare: false } } : null;
    case 'shorten_period': {
      const p = shorterPeriod(d);
      return p ? { label: shorterLabel[p]!, patch: periodPatch(p, d) } : { label: 'Choose a shorter period', focus: fix };
    }
    case 'fewer_groupings':
      return d.dimensions.length ? { label: 'Remove the last grouping', patch: { dimensions: d.dimensions.slice(0, -1) } } : null;
    case 'narrow_filters':
      return { label: 'Add a filter', focus: fix };
    case 'edit_report':
    case 'review_access':
      return { label: 'Change report settings', focus: fix };
    default:
      return null;
  }
}

export function ReportPreview({
  id,
  definition,
  preview,
  onApply,
  onFocus,
}: {
  id: string;
  definition: ReportDefinition;
  preview: ReturnType<typeof useReportPreview>;
  onApply: (patch: Partial<ReportDefinition>) => void;
  onFocus: (fix: ReportFix) => void;
}) {
  const { data, checking } = preview;
  let body = null;
  if (data && data.admitted) {
    const text = previewSummary(data, definition.compare);
    if (text) body = <span>{text}</span>;
  } else if (data) {
    const fix = previewFix(data.suggested_fix, definition);
    body = (
      <>
        <span className="report-preview-problem">{data.message || 'This report is too large to run as set up.'}</span>
        {fix && (
          <button
            type="button"
            className="btn btn-sm"
            onClick={() => (fix.patch ? onApply(fix.patch) : fix.focus && onFocus(fix.focus))}
          >
            {fix.label}
          </button>
        )}
      </>
    );
  }
  return (
    <div className={`report-preview${data && !data.admitted ? ' is-refused' : ''}`} id={id} role="status" aria-live="polite">
      {checking && !body ? <span className="report-preview-checking">Checking size…</span> : body}
    </div>
  );
}
