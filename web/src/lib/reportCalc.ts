/**
 * Calculated columns and pivot tables of a report definition.
 *
 * Formulas are checked and computed by the server (internal/reporting
 * calc.go); this module only shapes the builder's fields, asks the server
 * to check them, and formats the unit preview.
 */
import { api } from './api';

export type CalcUnit = 'number' | 'currency' | 'percent' | 'ratio';

export interface CalculatedField {
  key: string;
  label: string;
  expression: string;
  unit: CalcUnit;
}

export interface PivotSpec {
  rows: string;
  columns: string;
  metric: string;
  /** Column values shown before the rest are combined into Other (0 or absent: 10). */
  top?: number;
}

export interface CalcFieldError {
  /** Position in the list; -1 for the list as a whole. */
  index: number;
  field: 'key' | 'label' | 'expression' | 'unit' | '';
  message: string;
}

export interface CalcCheck {
  valid: boolean;
  field_errors: CalcFieldError[];
  columns: { key: string; inputs: string[]; unit: string }[];
}

export const CALC_MAX = 10;
export const CALC_EXPRESSION_MAX = 200;
export const CALC_LABEL_MAX = 60;
export const CALC_PREFIX = 'calc_';

export const CALC_UNITS: { id: CalcUnit; label: string }[] = [
  { id: 'number', label: 'Number' },
  { id: 'currency', label: 'Currency (USD)' },
  { id: 'percent', label: 'Percent (already × 100)' },
  { id: 'ratio', label: 'Ratio (shown as a percent)' },
];

/** How a sample value reads in each unit, for the builder's preview. */
export function unitPreview(unit: CalcUnit): string {
  switch (unit) {
    case 'currency':
      return 'Shows as dollars. A per-request amount (cost_usd / requests) is exact, for example $0.004200; a total shows cents, for example $1,250.00.';
    case 'percent':
      return 'Shows the value with a % sign: 12.5 reads 12.5%.';
    case 'ratio':
      return 'Shows a fraction as a percent: 0.125 reads 12.5%.';
    default:
      return 'Shows a plain number, for example 1,234.5.';
  }
}

/** A unique column key for a new calculated column named label. */
export function calcKey(label: string, taken: Iterable<string>): string {
  const used = new Set(taken);
  const slug =
    label
      .toLowerCase()
      .normalize('NFKD')
      .replace(/[^a-z0-9]+/g, '_')
      .replace(/^_+|_+$/g, '')
      .slice(0, 30)
      .replace(/_+$/g, '') || 'column';
  // Keys may not end like a comparison column.
  const base = `${CALC_PREFIX}${slug}`.replace(/_(previous|change|change_ratio)$/, '_value');
  let key = base;
  for (let n = 2; used.has(key); n++) key = `${base}_${n}`;
  return key;
}

/** A blank calculated column with a free key. */
export function newCalculated(existing: CalculatedField[]): CalculatedField {
  const n = existing.length + 1;
  return {
    key: calcKey(
      `column_${n}`,
      existing.map((f) => f.key),
    ),
    label: '',
    expression: '',
    unit: 'number',
  };
}

/**
 * Inserts a metric key into a formula at the cursor (or the end), with
 * spaces so it never runs into a neighbor. Returns the new text and cursor.
 */
export function insertMetric(text: string, metric: string, start = text.length, end = start): { text: string; cursor: number } {
  const before = text.slice(0, start);
  const after = text.slice(end);
  const lead = before && !/[\s(]$/.test(before) ? ' ' : '';
  const trail = after && !/^[\s),]/.test(after) ? ' ' : '';
  const inserted = `${lead}${metric}${trail}`;
  return { text: before + inserted + after, cursor: before.length + lead.length + metric.length };
}

/** Metric keys a formula mentions (for the builder; the server is the judge). */
export function formulaMetrics(expression: string, known: Iterable<string>): string[] {
  const set = new Set(known);
  const out: string[] = [];
  for (const word of expression.match(/[a-z_][a-z0-9_]*/g) ?? []) if (set.has(word) && !out.includes(word)) out.push(word);
  return out;
}

/** Asks the server to check calculated columns against the chosen metrics. */
export const checkCalculated = (calculated: CalculatedField[], metrics: string[]) =>
  api.post<CalcCheck>('/api/v1/reports/calculated/validate', { calculated, metrics });

/** Field errors of one column, by field. */
export function fieldErrors(
  errors: CalcFieldError[] | undefined,
  index: number,
): Partial<Record<CalcFieldError['field'], string>> {
  const out: Partial<Record<CalcFieldError['field'], string>> = {};
  for (const e of errors ?? []) if (e.index === index && !out[e.field]) out[e.field] = e.message;
  return out;
}
