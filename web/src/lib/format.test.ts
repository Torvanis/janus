import { describe, expect, it } from 'vitest';
import {
  formatBytes,
  formatDuration,
  formatRate,
  formatReportPercent,
  formatTokenCount,
  formatQuotaValue,
  formatUSD,
  formatUSDExact,
  formatUSDPrecise,
  formatUSDSummary,
  quotaTone,
  quotaValueTitle,
  usdSummary,
  usdSummaryFromDollars,
  statusTone,
  usdFromNano,
} from './format';

describe('money formatting', () => {
  it('converts nano-USD to dollars exactly', () => {
    expect(usdFromNano(1_000_000_000)).toBe(1);
    expect(usdFromNano(2_500_000_000)).toBe(2.5);
  });

  it('keeps sub-cent precision visible for tiny per-call costs', () => {
    // A fraction of a cent must not collapse to "$0.00" — per-request costs are
    // routinely smaller than a cent and users need to see them.
    expect(formatUSD(3_000)).toContain('0.000003');
    expect(formatUSD(0)).toContain('0.00');
  });

  it('keeps the digits a price comparison needs', () => {
    expect(formatUSDPrecise(48_718_000)).toBe('$0.0487');
    expect(formatUSDPrecise(63_718_000)).toBe('$0.0637');
    expect(formatUSDPrecise(906_000)).toBe('$0.000906');
    expect(formatUSDPrecise(364_800_000)).toBe('$0.3648');
    expect(formatUSDPrecise(1_234_000_000_000)).toBe('$1,234.00');
    expect(formatUSDPrecise(0)).toBe('$0.00');
  });

  it('shows totals under one cent as <$0.01, never as six decimals', () => {
    expect(formatUSDSummary(0)).toBe('$0.00');
    expect(formatUSDSummary(4_200)).toBe('<$0.01'); // $0.0000042
    expect(formatUSDSummary(9_999_900)).toBe('<$0.01'); // $0.0099999
    expect(formatUSDSummary(10_000_000)).toBe('$0.01');
    expect(formatUSDSummary(17_612_345_000)).toBe('$17.61');
    // Credits: the sign stays, with the same hyphen-minus as other negatives.
    expect(formatUSDSummary(-4_200)).toBe('-<$0.01');
    expect(formatUSDSummary(-1_500_000_000)).toBe('-$1.50');
    expect(formatUSDSummary(1_234_567_000_000_000)).toBe('$1,234,567.00');
    expect(formatUSDSummary(1_234_567_000_000_000, { compact: true })).toBe('$1.2M');
    expect(formatUSDSummary(4_200, { compact: true })).toBe('<$0.01');
  });

  it('carries the exact amount as the hover title only when the summary rounds', () => {
    expect(formatUSDExact(4_200)).toBe('$0.0000042');
    expect(usdSummary(4_200)).toEqual({ text: '<$0.01', title: '$0.0000042' });
    expect(usdSummary(9_999_900)).toEqual({ text: '<$0.01', title: '$0.0099999' });
    expect(usdSummary(-4_200)).toEqual({ text: '-<$0.01', title: '-$0.0000042' });
    expect(usdSummary(17_612_345_000)).toEqual({ text: '$17.61', title: '$17.612345' });
    expect(usdSummary(1_234_567_000_000_000, { compact: true }).title).toBe('$1,234,567.00');
    expect(usdSummary(0)).toEqual({ text: '$0.00' });
    expect(usdSummary(10_000_000)).toEqual({ text: '$0.01' });
    expect(usdSummaryFromDollars(0.000002)).toEqual({ text: '<$0.01', title: '$0.000002' });
  });

  it('formats dollar quotas as summaries with the exact amount on hover', () => {
    expect(formatQuotaValue('usd', 1_000)).toBe('<$0.01');
    expect(quotaValueTitle('usd', 1_000)).toBe('$0.000001');
    expect(formatQuotaValue('usd', 5_000_000_000)).toBe('$5.00');
    expect(quotaValueTitle('usd', 5_000_000_000)).toBeUndefined();
    expect(quotaValueTitle('count', 3)).toBeUndefined();
  });

  it('renders rate cards per million tokens', () => {
    expect(formatRate(0)).toBe('not priced');
    expect(formatRate(10_000_000_000)).toContain('/ Mtok');
  });
});

describe('status tone mapping', () => {
  it('maps HTTP status classes to the visual tone', () => {
    expect(statusTone(200)).toBe('success');
    expect(statusTone(429)).toBe('warning');
    expect(statusTone(403)).toBe('warning');
    expect(statusTone(503)).toBe('danger');
  });

  it('escalates quota tone at the documented thresholds', () => {
    expect(quotaTone(10)).toBe('success');
    expect(quotaTone(79.9)).toBe('success');
    expect(quotaTone(80)).toBe('warning');
    expect(quotaTone(100)).toBe('danger');
    expect(quotaTone(140)).toBe('danger');
  });
});

describe('unit formatting', () => {
  it('formats durations at human scale', () => {
    expect(formatDuration(420)).toBe('420 ms');
    expect(formatDuration(1500)).toBe('1.5 s');
    expect(formatDuration(120_000)).toBe('2 min');
  });

  it('formats byte counts', () => {
    expect(formatBytes(0)).toBe('0 B');
    expect(formatBytes(512)).toBe('512 B');
    expect(formatBytes(2048)).toBe('2.0 KB');
  });
});

describe('token count formatting (context windows)', () => {
  it('renders a neutral placeholder when the window is unknown (0)', () => {
    expect(formatTokenCount(0)).toBe('—');
    expect(formatTokenCount(undefined)).toBe('—');
    expect(formatTokenCount(-1)).toBe('—');
  });

  it('compacts exact multiples of 1K and 1M', () => {
    expect(formatTokenCount(200_000)).toBe('200K tokens');
    expect(formatTokenCount(128_000)).toBe('128K tokens');
    expect(formatTokenCount(32_000)).toBe('32K tokens');
    expect(formatTokenCount(1_000_000)).toBe('1M tokens');
    expect(formatTokenCount(2_000_000)).toBe('2M tokens');
  });

  it('keeps exact counts for windows that are not round multiples', () => {
    // 8,191 must not round up to a misleading "8K"; and gpt-4.1's window is
    // 1,047,576 exactly, not "1M".
    expect(formatTokenCount(8_191)).toBe(`${new Intl.NumberFormat().format(8191)} tokens`);
    expect(formatTokenCount(1_047_576)).toBe(`${new Intl.NumberFormat().format(1047576)} tokens`);
  });
});

describe('report percentages', () => {
  it('keeps two decimals near 100 and shows 100% only when exact', () => {
    expect(formatReportPercent(99.95)).toBe('99.95%');
    expect(formatReportPercent(99.999)).toBe('99.99%');
    expect(formatReportPercent(100.004)).toBe('100.01%');
    expect(formatReportPercent(100)).toBe('100%');
    expect(formatReportPercent(99.5)).toBe('99.5%');
    expect(formatReportPercent(97.54)).toBe('97.5%');
    expect(formatReportPercent(97.54, 2)).toBe('97.54%');
    expect(formatReportPercent(0)).toBe('0%');
  });
});
