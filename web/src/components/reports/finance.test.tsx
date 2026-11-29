import { useState } from 'react';
import { afterEach, describe, expect, it } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import type { ReportDefinition, ReportResult } from '../../lib/reports';
import { FinanceControls, financeProblem } from './FinanceControls';
import { FinanceSummary } from './FinanceSummary';

afterEach(cleanup);

const base: ReportDefinition = {
  version: 1,
  name: 'Chargeback and showback',
  template: 'chargeback',
  scope: 'organization',
  period: 'previous_month',
  timezone: 'UTC',
  compare: false,
  group_mode: 'historical',
  dimensions: ['cost_center'],
  metrics: ['requests', 'cost_usd'],
  filters: {},
  sections: ['chargeback'],
  scenario_discount_percent: 0,
  finance: { allocate_by: 'cost_center', line_items: 'model' },
};

function Harness({ initial, seen }: { initial: ReportDefinition; seen: (d: ReportDefinition) => void }) {
  const [d, setD] = useState(initial);
  return (
    <FinanceControls
      value={d}
      dimensions={[]}
      onChange={(patch) =>
        setD((current) => {
          const next = { ...current, ...patch };
          seen(next);
          return next;
        })
      }
    />
  );
}

describe('FinanceControls', () => {
  it('renders nothing without finance sections', () => {
    const { container } = render(
      <FinanceControls value={{ ...base, sections: ['usage'] }} dimensions={[]} onChange={() => {}} />,
    );
    expect(container.innerHTML).toBe('');
  });

  it('edits chargeback options and moves the main grouping with the allocation', () => {
    let last = base;
    render(<Harness initial={base} seen={(d) => (last = d)} />);
    fireEvent.change(screen.getByLabelText('Allocate spend by'), { target: { value: 'team' } });
    expect(last.finance?.allocate_by).toBe('team');
    expect(last.dimensions).toEqual(['team']);
    // Line items never offer the allocation itself.
    const lines = screen.getByLabelText('Line items') as HTMLSelectElement;
    expect([...lines.options].map((o) => o.value)).not.toContain('team');
    fireEvent.change(lines, { target: { value: 'none' } });
    expect(last.finance?.line_items).toBe('none');
    fireEvent.click(screen.getByLabelText(/Show spend with no team as its own line/));
    expect(last.finance?.hide_unallocated).toBe(true);
    fireEvent.change(screen.getByLabelText('Bill to'), { target: { value: 'Acme\tFinance' } });
    expect(last.finance?.bill_to).toBe('Acme Finance');
    fireEvent.change(screen.getByLabelText('Note on the statement'), { target: { value: 'Net 30\r\nThanks' } });
    expect(last.finance?.note).toBe('Net 30\nThanks');
  });

  it('writes only valid forecast numbers', () => {
    let last: ReportDefinition = { ...base, sections: ['forecast'], finance: undefined };
    render(<Harness initial={last} seen={(d) => (last = d)} />);
    const trend = screen.getByLabelText('Recent trend (days)');
    fireEvent.change(trend, { target: { value: '200' } });
    expect(last.finance?.trend_days).toBeUndefined();
    fireEvent.change(trend, { target: { value: '14' } });
    expect(last.finance?.trend_days).toBe(14);
    fireEvent.change(screen.getByLabelText('Flag a budget at risk at (% of budget)'), { target: { value: '80' } });
    expect(last.finance?.at_risk_percent).toBe(80);
  });

  it('explains invalid options in plain words', () => {
    expect(financeProblem(base)).toBe('');
    expect(financeProblem({ ...base, finance: { trend_days: 0 } })).toMatch(/between 1 and 90 days/);
    expect(financeProblem({ ...base, finance: { allocate_by: 'team', line_items: 'team' } })).toMatch(/differ/);
    expect(financeProblem({ ...base, finance: { note: 'x'.repeat(1001) } })).toMatch(/at most 1000/);
  });
});

function result(sections: ReportResult['sections']): ReportResult {
  return {
    version: 1,
    definition: base,
    generated_at: '2026-03-15T10:00:00Z',
    data_cutoff: '2026-03-15T10:00:00Z',
    start: '2026-03-01T00:00:00Z',
    end: '2026-03-15T10:00:00Z',
    columns: [],
    rows: [],
    totals: {},
    warnings: [],
    sections,
    source_rows: 0,
  } as ReportResult;
}

describe('FinanceSummary', () => {
  it('summarizes the forecast range and the budgets that need attention', () => {
    render(
      <FinanceSummary
        result={result([
          {
            id: 'forecast',
            title: 'Spend forecast',
            columns: [],
            notes: [],
            rows: [{ dimensions: {}, values: { spent_usd: 120, projected_low_usd: 240, projected_high_usd: 310.5 } }],
          },
          {
            id: 'forecast_budgets',
            title: 'Budgets',
            columns: [],
            notes: [],
            rows: [
              {
                dimensions: { budget: 'Research', status: 'At risk', applies_to: 'Team: Research' },
                values: { at_risk: 1, spent_usd: 120, amount_usd: 300 },
              },
              { dimensions: { budget: 'Org', status: 'On track' }, values: { at_risk: 0 } },
            ],
          },
        ])}
      />,
    );
    expect(screen.getByText('$120.00')).toBeTruthy();
    expect(screen.getByText('$240.00 to $310.50')).toBeTruthy();
    expect(screen.getByText('1 of 2 budgets need attention:')).toBeTruthy();
    expect(screen.getByText(/Research · Team: Research · \$120\.00 of\s+\$300\.00/)).toBeTruthy();
  });

  it('summarizes chargeback totals and stays empty without finance sections', () => {
    const { container, rerender } = render(
      <FinanceSummary
        result={result([
          {
            id: 'chargeback_summary',
            title: 'Chargeback summary',
            columns: [],
            notes: [],
            rows: [
              {
                dimensions: {},
                values: { total_cost_usd: 20, allocated_cost_usd: 12.5, unallocated_cost_usd: 7.5, unallocated_ratio: 0.375 },
              },
            ],
          },
        ])}
      />,
    );
    expect(container.textContent).toContain('Total spend $20.00 · allocated $12.50 · unallocated $7.50 (37.5%).');
    rerender(<FinanceSummary result={result([])} />);
    expect(container.innerHTML).toBe('');
  });
});
