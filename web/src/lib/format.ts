/**
 * Presentation helpers. Numbers, currency, and dates always render in the
 * viewer's locale and time zone (English-only strings in v1, but formatting is
 * locale-aware from day one).
 */

import { t } from './i18n';

const NANO_PER_USD = 1_000_000_000;

export function usdFromNano(nano: number): number {
  return nano / NANO_PER_USD;
}

/** Formats money, keeping sub-cent precision visible for tiny per-call costs. */
// Callers must gate on useLocalOnly() before rendering a formatted amount:
// in local-only mode (JANUS_LOCAL_ONLY) no cost/spend/pricing figure may
// appear anywhere, and formatting the recorded zeros as "$0.00" would be a
// misleading cost surface, not an absence of one.
export function formatUSD(nano: number, options?: { compact?: boolean }): string {
  const value = usdFromNano(nano);
  if (options?.compact && Math.abs(value) >= 1000) {
    return new Intl.NumberFormat(undefined, {
      style: 'currency',
      currency: 'USD',
      notation: 'compact',
      maximumFractionDigits: 1,
    }).format(value);
  }
  const digits = value !== 0 && Math.abs(value) < 0.01 ? 6 : 2;
  return new Intl.NumberFormat(undefined, {
    style: 'currency',
    currency: 'USD',
    minimumFractionDigits: value === 0 ? 2 : digits,
    maximumFractionDigits: digits,
  }).format(value);
}

/** One cent in nano-USD: totals below this render as "<$0.01". */
const NANO_PER_CENT = NANO_PER_USD / 100;

/**
 * The exact amount, every recorded digit (nano-USD has nine decimals), for
 * the hover title of a rounded summary figure: $0.0000042, $17.612345.
 */
export function formatUSDExact(nano: number): string {
  return new Intl.NumberFormat(undefined, {
    style: 'currency',
    currency: 'USD',
    minimumFractionDigits: 2,
    maximumFractionDigits: 9,
  }).format(usdFromNano(nano));
}

/**
 * Money in totals and summaries (dashboards, report tables, charts, quota
 * bars, spend cards). Cents are enough there, so a non-zero amount under one
 * cent reads "<$0.01" instead of six decimals; a credit under one cent reads
 * "-<$0.01" (same hyphen-minus sign as every other negative amount). Zero
 * stays "$0.00". Per-request figures (request log, detail drawer) and price
 * comparisons keep formatUSD / formatUSDPrecise; exports keep raw numbers.
 * Pair the text with usdSummary's title so the exact amount is on hover.
 */
export function formatUSDSummary(nano: number, options?: { compact?: boolean }): string {
  if (nano !== 0 && Math.abs(nano) < NANO_PER_CENT) return nano < 0 ? '-<$0.01' : '<$0.01';
  if (options?.compact && Math.abs(usdFromNano(nano)) >= 1000) return formatUSD(nano, options);
  return new Intl.NumberFormat(undefined, {
    style: 'currency',
    currency: 'USD',
    minimumFractionDigits: 2,
    maximumFractionDigits: 2,
  }).format(usdFromNano(nano));
}

/**
 * Summary text plus the exact amount as a hover title, present only when the
 * text hides digits ("<$0.01", "$17.61", "$1.2K").
 */
export function usdSummary(nano: number, options?: { compact?: boolean }): { text: string; title?: string } {
  const text = formatUSDSummary(nano, options);
  const exact = formatUSDExact(nano);
  return exact === text ? { text } : { text, title: exact };
}

/** usdSummary for an amount already in dollars (report results carry USD). */
export function usdSummaryFromDollars(usd: number, options?: { compact?: boolean }): { text: string; title?: string } {
  return usdSummary(Math.round(usd * NANO_PER_USD), options);
}

/**
 * Dollars with the digits a price comparison needs: a provider's quote and
 * Janus's price for one call often differ in the third or fourth decimal,
 * which formatUSD's cents would hide ($0.0487 vs $0.0637, not $0.05 vs $0.06).
 */
export function formatUSDPrecise(nano: number): string {
  const value = usdFromNano(nano);
  const abs = Math.abs(value);
  const digits = value === 0 ? 2 : abs < 0.01 ? 6 : abs < 100 ? 4 : 2;
  return new Intl.NumberFormat(undefined, {
    style: 'currency',
    currency: 'USD',
    minimumFractionDigits: digits,
    maximumFractionDigits: digits,
  }).format(value);
}

export function formatNumber(value: number, options?: { compact?: boolean }): string {
  if (options?.compact && Math.abs(value) >= 10_000) {
    return new Intl.NumberFormat(undefined, { notation: 'compact', maximumFractionDigits: 1 }).format(value);
  }
  return new Intl.NumberFormat().format(value);
}

export function formatDateTime(value: string | undefined): string {
  if (!value || value.startsWith('0001-01-01')) return '—';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return '—';
  return new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(date);
}

export function formatDate(value: string | undefined): string {
  if (!value || value.startsWith('0001-01-01')) return '—';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return '—';
  return new Intl.DateTimeFormat(undefined, { dateStyle: 'medium' }).format(date);
}

/** The last second of a "YYYY-MM-DD" day in the viewer's time zone, as RFC 3339. */
export function endOfLocalDay(day: string): string {
  return new Date(`${day}T23:59:59`).toISOString();
}

/** The "YYYY-MM-DD" day a timestamp falls on in the viewer's time zone; '' for none. */
export function localDay(value: string | undefined): string {
  if (!value || value.startsWith('0001-01-01')) return '';
  const at = new Date(value);
  if (Number.isNaN(at.getTime())) return '';
  const pad = (n: number, width = 2) => String(n).padStart(width, '0');
  return `${pad(at.getFullYear(), 4)}-${pad(at.getMonth() + 1)}-${pad(at.getDate())}`;
}

/** Relative time such as "4 minutes ago" or "in 3 hours". */
export function formatRelative(value: string | undefined): string {
  if (!value || value.startsWith('0001-01-01')) return 'never';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return 'never';
  const deltaSeconds = Math.round((date.getTime() - Date.now()) / 1000);
  const rtf = new Intl.RelativeTimeFormat(undefined, { numeric: 'auto' });
  const divisions: Array<[number, Intl.RelativeTimeFormatUnit]> = [
    [60, 'second'],
    [60, 'minute'],
    [24, 'hour'],
    [7, 'day'],
    [4.34524, 'week'],
    [12, 'month'],
    [Number.POSITIVE_INFINITY, 'year'],
  ];
  let duration = deltaSeconds;
  for (const [amount, unit] of divisions) {
    if (Math.abs(duration) < amount) {
      return rtf.format(Math.round(duration), unit);
    }
    duration /= amount;
  }
  return rtf.format(Math.round(duration), 'year');
}

export function formatDuration(ms: number): string {
  if (ms < 1000) return `${Math.round(ms)} ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)} s`;
  return `${Math.round(ms / 60_000)} min`;
}

export function formatBytes(bytes: number): string {
  if (!bytes) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB'];
  const exponent = Math.min(Math.floor(Math.log(bytes) / Math.log(1024)), units.length - 1);
  return `${(bytes / 1024 ** exponent).toFixed(exponent === 0 ? 0 : 1)} ${units[exponent]}`;
}

/** Rate cards are quoted per million tokens. */
export function formatRate(nanoPerMillion: number): string {
  if (!nanoPerMillion) return 'not priced';
  return `${formatUSD(nanoPerMillion)} / Mtok`;
}

/**
 * Context windows and similar token capacities: exact multiples of 1K/1M
 * render compactly ("200K tokens", "1M tokens"); anything else keeps the
 * exact count ("8,191 tokens") rather than rounding to a misleading figure.
 * 0 (and negative/undefined) means unknown and renders a neutral placeholder.
 */
export function formatTokenCount(tokens: number | undefined): string {
  if (!tokens || tokens <= 0) return '—';
  if (tokens % 1_000_000 === 0) return `${formatNumber(tokens / 1_000_000)}M tokens`;
  if (tokens % 1_000 === 0) return `${formatNumber(tokens / 1_000)}K tokens`;
  return `${formatNumber(tokens)} tokens`;
}

/** Plain-language names for request kinds (usage_event.modality). */
const MODALITY_LABELS: Record<string, string> = {
  chat: 'Chat',
  embedding: 'Embedding',
  image: 'Image',
  audio: 'Audio',
  video: 'Video',
  tts: 'Text to speech',
  stt: 'Speech to text',
  function: 'Function',
  response: 'Response',
  assistant: 'Assistant',
  thread: 'Thread',
  file: 'File',
  moderation: 'Moderation',
  decision: 'Decision',
  fine_tune: 'Fine-tuning',
  classification: 'Classifier call',
  realtime: 'Live voice',
};

/** Names a modality for people; unknown values fall back to title case. */
export function modalityLabel(value: string): string {
  return MODALITY_LABELS[value] ?? titleCase(value);
}

export function titleCase(value: string): string {
  if (!value) return '';
  return value
    .split(/[_\s]+/)
    .map((word) => word.charAt(0).toUpperCase() + word.slice(1))
    .join(' ');
}

/**
 * The status Janus records for a request the caller stopped before it
 * finished (a Chat reply someone stopped, an app that hung up): the
 * conventional 499. It is not an error and is never counted as one.
 */
export const STOPPED_STATUS = 499;

/** An error status: any 4xx or 5xx except a stop. */
export function isErrorStatus(status: number): boolean {
  return status >= 400 && status !== STOPPED_STATUS;
}

export function statusTone(status: number): 'success' | 'warning' | 'danger' | 'neutral' {
  if (status === STOPPED_STATUS) return 'neutral';
  if (status >= 500) return 'danger';
  if (status === 429 || status === 403 || status === 401) return 'warning';
  if (status >= 400) return 'warning';
  if (status >= 200 && status < 300) return 'success';
  return 'neutral';
}

export function quotaTone(percent: number): 'success' | 'warning' | 'danger' {
  if (percent >= 100) return 'danger';
  if (percent >= 80) return 'warning';
  return 'success';
}

/**
 * A report percentage (the PDF, XLSX and CSV exports format it the same way):
 * up to `digits` decimals, two within a point of 100 (availability: 99.95%),
 * and 100% only when the value is exactly 100 — anything else stops at
 * 99.99% or 100.01%.
 */
export function formatReportPercent(percent: number, digits = 1): string {
  const maximumFractionDigits = Math.abs(percent - 100) < 1 ? Math.max(digits, 2) : digits;
  let text = new Intl.NumberFormat('en-US', { maximumFractionDigits }).format(percent);
  if (percent !== 100 && text === '100') text = percent > 100 ? '100.01' : '99.99';
  return `${text}%`;
}

/**
 * Error rate for the model catalog: one decimal ("2.5%"), whole numbers
 * without a trailing ".0" ("0%", "100%"). Undefined renders the placeholder.
 */
export function formatErrorRate(percent: number | undefined): string {
  if (percent === undefined || !Number.isFinite(percent)) return '—';
  const clamped = Math.min(100, Math.max(0, percent));
  return `${new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 }).format(clamped)}%`;
}

/** Badge tone for a model health verdict; mirrors the admin Upstreams page. */
export function healthTone(health: 'healthy' | 'degraded' | 'down' | 'unknown'): 'success' | 'warning' | 'danger' | 'neutral' {
  switch (health) {
    case 'healthy':
      return 'success';
    case 'degraded':
      return 'warning';
    case 'down':
      return 'danger';
    default:
      return 'neutral';
  }
}

/** Format one resolved dimension without presenting an unknown rate as free. */
export function formatModelRate(
  model: import('./types').Model,
  field: 'rate_in_nanousd' | 'rate_out_nanousd' | 'rate_cached_nanousd',
): string {
  const metadata = model.metadata?.[field];
  if (metadata?.value === null) return t('common.notSet');
  const known = metadata
    ? metadata.value !== null
    : Boolean(model.rate_effective_from) && !model.rate_effective_from.startsWith('0001-01-01');
  return model[field] === 0 && known ? `${formatUSD(0)} / Mtok` : formatRate(model[field]);
}

/** Hover title with the exact amount when formatQuotaValue rounded a dollar value. */
export function quotaValueTitle(unit: string | undefined, value: number): string | undefined {
  return unit === 'usd' ? usdSummary(value).title : undefined;
}

/**
 * A quota value in the unit it is set in: dollars (values in nano-USD),
 * minutes (values in seconds), or a plain count.
 */
export function formatQuotaValue(unit: string | undefined, value: number): string {
  // Quota bars and limits are summaries: sub-cent dollars read "<$0.01".
  if (unit === 'usd') return formatUSDSummary(value);
  if (unit === 'minutes') {
    // Values are seconds; under a minute reads better in seconds.
    if (value < 60) return `${formatNumber(Math.round(value))} sec`;
    const minutes = value / 60;
    return `${new Intl.NumberFormat(undefined, { maximumFractionDigits: minutes < 10 ? 1 : 0 }).format(minutes)} min`;
  }
  return formatNumber(value);
}
