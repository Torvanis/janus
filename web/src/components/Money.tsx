import type { ReactNode } from 'react';
import { formatUSD, usdSummary } from '../lib/format';

/**
 * A dollar amount (nano-USD). `summary` is for totals and summaries: a
 * non-zero amount under one cent reads "<$0.01" and the exact amount is the
 * hover title. Without it the amount is shown exactly as formatUSD does
 * (per-request figures). Callers still gate on useLocalOnly() first.
 */
export function Money({ nano, summary, compact }: { nano: number; summary?: boolean; compact?: boolean }): ReactNode {
  if (!summary) return <>{formatUSD(nano, { compact })}</>;
  const { text, title } = usdSummary(nano, { compact });
  return title ? <span title={title}>{text}</span> : <>{text}</>;
}
