import type { CompareTo, ReportDefinition } from './reports';

/** Per-row comparison columns the server adds after each metric m. */
export type CompareSuffix = '_previous' | '_change' | '_change_ratio';
const SUFFIXES: CompareSuffix[] = ['_change_ratio', '_previous', '_change'];

/** The metric and suffix of a comparison column key, or null for any other column. */
export function compareBase(key: string, metricKeys?: Iterable<string>): { metric: string; suffix: CompareSuffix } | null {
  const known = metricKeys ? new Set(metricKeys) : null;
  for (const suffix of SUFFIXES) {
    if (key.endsWith(suffix)) {
      const metric = key.slice(0, -suffix.length);
      if (metric && (!known || known.has(metric))) return { metric, suffix };
    }
  }
  return null;
}

export const COMPARE_CHOICES: { id: CompareTo; label: string }[] = [
  { id: 'previous_period', label: 'The period just before' },
  { id: 'same_period_last_year', label: 'Same period last year' },
  { id: 'custom', label: 'Custom dates' },
];

/** Plain words for the baseline of a definition or result. */
export function compareToLabel(to: string | undefined): string {
  switch (to) {
    case 'same_period_last_year':
      return 'same period last year';
    case 'custom':
      return 'chosen comparison dates';
    default:
      return 'previous period';
  }
}

/** Builder check of the comparison fields (the server checks them again). */
export function compareProblem(
  d: Pick<ReportDefinition, 'compare' | 'compare_to' | 'compare_start' | 'compare_end' | 'compare_highlight_percent'>,
): string {
  if (!d.compare) return '';
  if (d.compare_to === 'custom') {
    const s = Date.parse(d.compare_start ?? '');
    const e = Date.parse(d.compare_end ?? '');
    if (!Number.isFinite(s) || !Number.isFinite(e) || s >= e) return 'Choose comparison dates: a start on or before the end.';
    if (e - s > 366 * 864e5) return 'Comparison dates can cover at most 366 days.';
  }
  const h = d.compare_highlight_percent ?? 0;
  if (!Number.isFinite(h) || h < 0 || h > 10000) return 'Highlight changes must be between 0 and 10,000%.';
  return '';
}

/**
 * The mark for a relative change against the highlight threshold (percent):
 * up or down when |change| reaches it, null otherwise. Shown as an arrow and
 * words, never as color alone.
 */
export function changeMark(ratio: number | null | undefined, highlightPercent: number | undefined): 'up' | 'down' | null {
  if (ratio == null || !Number.isFinite(ratio) || !highlightPercent || highlightPercent <= 0) return null;
  const percent = ratio * 100;
  // Allow for float noise: 0.1 * 100 is 10.000000000000002.
  if (Math.abs(percent) + 1e-9 < highlightPercent) return null;
  if (percent === 0) return null;
  return percent > 0 ? 'up' : 'down';
}

/**
 * Rates (success rate, cache hit rate: ratio or percent units) change in
 * percentage points: 99.1% → 93.1% is −6.0 points, never "−6%" (a percent
 * of a percent). Their relative change is left out.
 */
export function isRateUnit(unit: string | undefined): boolean {
  return /^(?:ratio|percent|%)$/i.test((unit ?? '').trim());
}
/** A rate difference in percentage points (ratio units are fractions: 0.06 → 6). */
export function ratePoints(difference: number, unit: string): number {
  return /^ratio$/i.test(unit.trim()) ? difference * 100 : difference;
}
/** "+6.0 points", "−0.4 points"; no sign when it rounds to 0.0. */
export function pointsText(points: number): string {
  const rounded = Math.round(Math.abs(points) * 10) / 10;
  const amount = new Intl.NumberFormat('en-US', { minimumFractionDigits: 1, maximumFractionDigits: 1 }).format(rounded);
  return `${rounded === 0 ? '' : points > 0 ? '+' : '−'}${amount} points`;
}
/**
 * The mark for a rate change: the highlight threshold is read as points, so
 * "changes of 10% or more" marks a rate that moved 10 points or more.
 */
export function pointsMark(points: number | null | undefined, highlightPercent: number | undefined): 'up' | 'down' | null {
  return points == null ? null : changeMark(points / 100, highlightPercent);
}
