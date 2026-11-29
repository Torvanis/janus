import type { ReportPeriod } from './reports';

/** Period choices in the order the builder lists them. */
export const PERIOD_PRESETS: { id: ReportPeriod; label: string }[] = [
  { id: 'today', label: 'Today' },
  { id: 'yesterday', label: 'Yesterday' },
  { id: 'last_7_days', label: 'Last 7 days' },
  { id: 'last_30_days', label: 'Last 30 days' },
  { id: 'last_90_days', label: 'Last 90 days' },
  { id: 'this_month', label: 'This month' },
  { id: 'previous_month', label: 'Last month' },
  { id: 'this_quarter', label: 'This quarter' },
  { id: 'previous_quarter', label: 'Last quarter' },
  { id: 'year_to_date', label: 'Year to date' },
  { id: 'custom', label: 'Custom dates' },
];

/** A usable IANA zone: the given one when valid, else UTC. */
export function safeZone(tz: string): string {
  try {
    new Intl.DateTimeFormat('en-US', { timeZone: tz || 'UTC' });
    return tz || 'UTC';
  } catch {
    return 'UTC';
  }
}

function zonedParts(ms: number, tz: string) {
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: safeZone(tz),
    hourCycle: 'h23',
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  }).formatToParts(new Date(ms));
  const get = (type: string) => Number(parts.find((p) => p.type === type)?.value ?? 0);
  return { y: get('year'), m: get('month'), d: get('day'), h: get('hour') % 24, min: get('minute'), s: get('second') };
}

/** Milliseconds the zone is ahead of UTC at instant ms. */
function offsetMs(ms: number, tz: string): number {
  const p = zonedParts(ms, tz);
  return Date.UTC(p.y, p.m - 1, p.d, p.h, p.min, p.s) - Math.floor(ms / 1000) * 1000;
}

const DATE = /^(\d{4})-(\d{2})-(\d{2})$/;

/** "2026-05-14" in tz → the ISO instant of that local midnight (UTC "Z" form); "" for bad input. */
export function zonedMidnight(date: string, tz: string): string {
  const m = DATE.exec(date);
  if (!m) return '';
  const guess = Date.UTC(Number(m[1]), Number(m[2]) - 1, Number(m[3]));
  if (!Number.isFinite(guess)) return '';
  let t = guess - offsetMs(guess, tz);
  // Second pass for a DST change between the guess and the answer.
  const again = guess - offsetMs(t, tz);
  if (again !== t) t = again;
  return new Date(t).toISOString().replace('.000Z', 'Z');
}

/** The local calendar date ("2026-05-14") of an instant in tz; "" for bad input. */
export function zonedDate(value: string | number, tz: string): string {
  const ms = typeof value === 'number' ? value : Date.parse(value);
  if (!Number.isFinite(ms)) return '';
  const p = zonedParts(ms, tz);
  return `${String(p.y).padStart(4, '0')}-${String(p.m).padStart(2, '0')}-${String(p.d).padStart(2, '0')}`;
}

/** True when the instant is a local midnight in tz. */
export function isZonedMidnight(value: string, tz: string): boolean {
  const ms = Date.parse(value);
  if (!Number.isFinite(ms)) return false;
  const p = zonedParts(ms, tz);
  return p.h === 0 && p.min === 0 && p.s === 0 && ms % 1000 === 0;
}

/** Calendar arithmetic on "YYYY-MM-DD". */
export function addDays(date: string, days: number): string {
  const m = DATE.exec(date);
  if (!m) return '';
  const d = new Date(Date.UTC(Number(m[1]), Number(m[2]) - 1, Number(m[3]) + days));
  return d.toISOString().slice(0, 10);
}

/** Whole local days [from, to] (both included) → the half-open [start, end) the server takes. */
export function dayRange(from: string, to: string, tz: string): { start: string; end: string } {
  return { start: zonedMidnight(from, tz), end: to ? zonedMidnight(addDays(to, 1), tz) : '' };
}

/** The inclusive local dates a [start, end) interval covers, for the two date inputs. */
export function rangeDays(start: string | undefined, end: string | undefined, tz: string): { from: string; to: string } {
  const endMs = Date.parse(end ?? '');
  return {
    from: start ? zonedDate(start, tz) : '',
    // end is exclusive: the last included day is the one before it.
    to: Number.isFinite(endMs) ? zonedDate(endMs - 1, tz) : '',
  };
}
