import { cleanup, fireEvent, render as rtlRender, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { ReportResult, ReportRow, ReportSection } from '../lib/reports';
import { groupedByText, ReportResultView } from './ReportResultView';

// Reader polish for the provider SLA, spend forecast and chargeback report types.

vi.mock('../lib/api', async (original) => {
  const actual = await original<typeof import('../lib/api')>();
  const missing = () =>
    Promise.reject(new actual.ApiError(404, { message: 'Not found', code: 'not_found', type: 'invalid_request' }));
  return { ...actual, api: { get: vi.fn(missing), post: vi.fn(missing), put: vi.fn(missing), del: vi.fn(missing) } };
});
vi.mock('../app/session', () => ({ useLocalOnly: () => false, useFIPSEdition: () => false }));
afterEach(cleanup);

function render(result: ReportResult) {
  return rtlRender(
    <MemoryRouter initialEntries={['/reports?run=r']}>
      <ReportResultView result={result} runID="r" />
    </MemoryRouter>,
  );
}

function base(template: string, dimensions: string[], columns: ReportResult['columns'], rows: ReportRow[]): ReportResult {
  return {
    version: 1,
    definition: {
      version: 1,
      name: template,
      template,
      scope: 'organization',
      period: 'this_month',
      timezone: 'UTC',
      compare: false,
      group_mode: 'historical',
      dimensions,
      metrics: columns.filter((c) => c.unit).map((c) => c.key),
      filters: {},
      sections: [template],
      scenario_discount_percent: 0,
    },
    generated_at: '2026-11-27T11:00:00Z',
    data_cutoff: '2026-11-27T11:00:00Z',
    start: '2026-11-01T00:00:00Z',
    end: '2026-11-27T11:00:00Z',
    columns,
    rows,
    totals: {},
    warnings: [],
    sections: [],
    source_rows: 10,
  } as ReportResult;
}

const slaColumns = [
  { key: 'upstream', label: 'Provider', unit: '' },
  { key: 'sla_status', label: 'Status', unit: '' },
  { key: 'requests', label: 'Requests', unit: 'count' },
  { key: 'availability', label: 'Availability', unit: 'ratio' },
  { key: 'error_rate', label: 'Error rate', unit: 'ratio' },
  { key: 'latency_p95_ms', label: '95th-percentile latency', unit: 'ms' },
  { key: 'availability_breach', label: 'Availability below target (1 = yes)', unit: 'count' },
  { key: 'latency_breach', label: 'Latency over target (1 = yes)', unit: 'count' },
];

function slaRow(upstream: string, status: string, requests: number, availability: number, p95: number, a: 0 | 1, l: 0 | 1) {
  return {
    dimensions: { upstream, sla_status: status },
    values: {
      requests,
      availability,
      error_rate: 1 - availability,
      latency_p95_ms: p95,
      availability_breach: a,
      latency_breach: l,
    },
  };
}

function sla(breaching: boolean): ReportResult {
  const rows = breaching
    ? [
        slaRow('Dragon', 'Below both targets', 620, 0.912, 21000, 1, 1),
        slaRow('X.ai', 'Availability below target', 1233, 0.97, 4000, 1, 0),
        slaRow('Anthropic', 'Latency over target', 1967, 0.999, 12500, 0, 1),
        slaRow('OpenAI', 'Meets targets', 2625, 0.9995, 3000, 0, 0),
      ]
    : [
        slaRow('OpenAI', 'Meets targets', 2625, 0.9995, 3000, 0, 0),
        slaRow('Anthropic', 'Meets targets', 1967, 0.999, 2500, 0, 0),
      ];
  const result = base(
    'provider_sla',
    ['upstream'],
    [
      { key: 'upstream', label: 'Provider', unit: '' },
      { key: 'requests', label: 'Requests', unit: 'count' },
      { key: 'success_rate', label: 'Success rate', unit: 'ratio' },
      { key: 'latency_p95_ms', label: '95th-percentile latency', unit: 'ms' },
    ],
    rows.map((r) => ({
      dimensions: { upstream: r.dimensions.upstream },
      values: { requests: r.values.requests, success_rate: r.values.availability, latency_p95_ms: r.values.latency_p95_ms },
    })),
  );
  result.totals = { requests: 6445, latency_p95_ms: 21345 };
  result.totals_approx = { latency_p95_ms: { low: 19000, high: 23000 } };
  result.sections = [
    {
      id: 'provider_sla_summary',
      title: 'Provider SLA summary',
      columns: [],
      notes: [],
      rows: [
        {
          dimensions: {},
          values: {
            availability_target: 0.995,
            latency_p95_target_ms: 10000,
            upstreams: rows.length,
            upstreams_breaching: breaching ? 3 : 0,
            breach_days: breaching ? 9 : 0,
            availability: breaching ? 0.981 : 0.9993,
          },
        },
      ],
    },
    { id: 'provider_sla', title: 'Provider SLA', columns: slaColumns, notes: [], rows },
  ];
  return result;
}

describe('provider reliability (SLA)', () => {
  it('opens with a verdict that names the providers furthest from target', () => {
    render(sla(true));
    const card = screen.getByRole('region', { name: 'Reliability summary' });
    expect(card.textContent).toContain(
      '3 of 4 providers missed a target this period · availability 98.1% vs 99.5% target · 95th-percentile latency target 10 s.',
    );
    const items = within(card)
      .getAllByRole('listitem')
      .map((li) => li.textContent);
    expect(items).toEqual([
      'Below both targets Dragon · availability 91.2% · 95th-percentile latency 21 s',
      'Availability below target X.ai · availability 97% · 95th-percentile latency 4 s',
      'Latency over target Anthropic · availability 99.9% · 95th-percentile latency 12.5 s',
    ]);
  });

  it('names providers in the verdict, not their upstream ids', () => {
    // A stored SLA result keys rows by upstream id; the reader decorates each
    // row with upstream_label (the current name, or "Unknown/deleted: <id>").
    const ids = [
      '30b4008f-5c1e-4c2a-9f7e-0d6a1b2c3d4e',
      '7a1c2d3e-0000-4000-8000-000000000002',
      '9f8e7d6c-0000-4000-8000-000000000003',
    ];
    const labels = ['Openrouter', 'Unknown/deleted: 7a1c2d3e-0000-4000-8000-000000000002', ''];
    const result = sla(true);
    const section = result.sections[1]!;
    section.columns = [
      section.columns[0]!,
      { key: 'upstream_label', label: 'Provider name (current)', unit: '' },
      ...section.columns.slice(1),
    ];
    section.rows.forEach((row, i) => {
      row.dimensions = { ...row.dimensions, upstream: ids[i] ?? `id-${i}`, upstream_label: labels[i] ?? 'OpenAI' };
    });
    section.rows[2]!.dimensions.upstream = '';
    render(result);
    const card = screen.getByRole('region', { name: 'Reliability summary' });
    const items = within(card)
      .getAllByRole('listitem')
      .map((li) => li.textContent);
    expect(items).toEqual([
      'Below both targets Openrouter · availability 91.2% · 95th-percentile latency 21 s',
      // A deleted upstream has no name left: its id is all there is.
      'Availability below target 7a1c2d3e-0000-4000-8000-000000000002 · availability 97% · 95th-percentile latency 4 s',
      'Latency over target Unknown · availability 99.9% · 95th-percentile latency 12.5 s',
    ]);
    expect(card.textContent).not.toContain('30b4008f');
  });

  it('says calmly when every provider met its targets', () => {
    render(sla(false));
    const card = screen.getByRole('region', { name: 'Reliability summary' });
    expect(card.textContent).toContain('All 2 providers met their targets this period · availability 99.93% vs 99.5% target');
    expect(within(card).queryByRole('list')).toBeNull();
  });

  it('labels latency without a unit the value contradicts', () => {
    render(sla(true));
    const card = screen.getByRole('heading', { name: '95th-percentile latency' }).closest('.report-result-card')!;
    expect(card.querySelector('strong')!.textContent).toBe('≈ 21 s');
    expect(screen.queryByText(/latency \(ms\)/)).toBeNull();
  });

  it('ranks providers by availability, lowest first, in the report chart', () => {
    render(sla(true));
    const panel = screen.getByRole('heading', { name: 'Report chart' }).closest('section')!;
    const picker = within(panel).getByRole('combobox', { name: /Chart metric/ }) as HTMLSelectElement;
    expect(picker.value).toBe('availability');
    expect([...picker.options].map((o) => o.value)).not.toContain('availability_breach');
    expect(panel.textContent).toContain('Lowest 4 of 4 by availability');
    const labels = [...panel.querySelectorAll('.report-result-bar-label span')].map((s) => s.textContent);
    expect(labels).toEqual(['Dragon', 'X.ai', 'Anthropic', 'OpenAI']);
    // Latency ranks the slowest first.
    fireEvent.change(picker, { target: { value: 'latency_p95_ms' } });
    expect([...panel.querySelectorAll('.report-result-bar-label span')].map((s) => s.textContent)[0]).toBe('Dragon');
    expect(panel.textContent).toContain('Top 4 of 4 by 95th-percentile latency');
    // The SLA table is charted once, not repeated as a second panel.
    const visuals = document.querySelector<HTMLElement>('.report-result-visuals')!;
    expect(within(visuals).queryByRole('heading', { name: 'Provider SLA' })).toBeNull();
  });

  it('never rounds an availability just under 100% up to 100%', () => {
    const result = sla(true);
    result.sections[0]!.rows[0]!.values.availability = 0.99999;
    render(result);
    // 0.9995 is 99.95% on the chart and in every table, as in the PDF and CSV.
    const panel = screen.getByRole('heading', { name: 'Report chart' }).closest('section')!;
    const openAI = [...panel.querySelectorAll('.report-result-bar-label')].find((b) => b.textContent?.startsWith('OpenAI'))!;
    expect(openAI.querySelector('strong')!.textContent).toBe('99.95%');
    const cells = screen.getAllByRole('cell').map((c) => c.textContent);
    expect(cells).toContain('99.95%');
    expect(cells).not.toContain('100%');
    // The verdict keeps two decimals and stops short of 100%.
    const card = screen.getByRole('region', { name: 'Reliability summary' });
    expect(card.textContent).toContain('availability 99.99% vs 99.5% target');
    expect(card.textContent).not.toContain('100%');
  });

  it('shows 100% only when availability is exactly 100%', () => {
    const result = sla(false);
    result.sections[0]!.rows[0]!.values.availability = 1;
    render(result);
    const card = screen.getByRole('region', { name: 'Reliability summary' });
    expect(card.textContent).toContain('availability 100% vs 99.5% target');
  });
});

function forecast(budgets: ReportRow[]): ReportResult {
  const days = ['2026-11-01', '2026-11-02', '2026-11-03'];
  const spend = [57.5, 10, 2];
  const result = base(
    'forecast',
    ['day'],
    [
      { key: 'day', label: 'Day', unit: '' },
      { key: 'cost_usd', label: 'Recorded cost (USD)', unit: 'USD' },
      { key: 'requests', label: 'Requests', unit: 'count' },
    ],
    days.map((day, i) => ({ dimensions: { day }, values: { cost_usd: spend[i]!, requests: 10 } })),
  );
  result.totals = { cost_usd: 69.5, requests: 30 };
  let total = 0;
  const daily: ReportSection = {
    id: 'forecast_daily',
    title: 'Daily spend',
    columns: [
      { key: 'day', label: 'Day', unit: '' },
      { key: 'cost_usd', label: 'Spend', unit: 'USD' },
      { key: 'cumulative_usd', label: 'Spend to date', unit: 'USD' },
    ],
    notes: [],
    rows: days.map((day, i) => ({ dimensions: { day }, values: { cost_usd: spend[i]!, cumulative_usd: (total += spend[i]!) } })),
  };
  result.sections = [
    {
      id: 'forecast',
      title: 'Spend forecast',
      columns: [],
      notes: [],
      rows: [{ dimensions: {}, values: { spent_usd: 69.5, projected_low_usd: 80, projected_high_usd: 120 } }],
    },
    { id: 'forecast_budgets', title: 'Budgets and spending limits', columns: [], notes: [], rows: budgets },
    daily,
  ];
  return result;
}

describe('spend forecast', () => {
  it('shows one daily spend chart with spend to date, not a second cost-per-day chart', () => {
    render(forecast([]));
    expect(screen.queryByRole('heading', { name: 'Report chart' })).toBeNull();
    const panels = document.querySelectorAll('.report-result-visuals > section');
    expect(panels).toHaveLength(1);
    const panel = panels[0] as HTMLElement;
    expect(panel.className).toContain('report-result-primary');
    expect(within(panel).getByRole('heading', { name: 'Daily spend' })).toBeTruthy();
    expect(panel.textContent).toContain('Spend per day and spend to date · 3 days · $69.50 so far');
    expect(panel.querySelectorAll('rect[data-day]')).toHaveLength(3);
    expect(panel.querySelector('[data-series="spend-to-date"]')).toBeTruthy();
    expect(panel.querySelector('[data-series="budget"]')).toBeNull();
    fireEvent.click(within(panel).getByRole('button', { name: 'Table' }));
    const table = within(panel).getByRole('table');
    expect(
      within(table)
        .getAllByRole('row')
        .map((r) => r.textContent),
    ).toEqual(['DaySpendSpend to date', '2026-11-01$57.50$57.50', '2026-11-02$10.00$67.50', '2026-11-03$2.00$69.50']);
  });

  it('says plainly when no budgets are set and links to the Budgets tab', () => {
    render(forecast([]));
    const card = screen.getByRole('region', { name: 'Finance summary' });
    expect(within(card).getByText('No budgets are set for this scope.')).toBeTruthy();
    expect(within(card).getByRole('link', { name: 'Set a budget' }).getAttribute('href')).toBe('/reports?tab=Budgets');
  });

  it('draws the budget as a reference line when exactly one applies', () => {
    const one = {
      dimensions: { budget: 'Research', status: 'On track' },
      values: { amount_usd: 300, spent_usd: 69.5, at_risk: 0 },
    };
    render(forecast([one]));
    const panel = document.querySelector<HTMLElement>('.report-forecast-chart')!;
    expect(panel.querySelector('[data-series="budget"]')).toBeTruthy();
    expect(panel.textContent).toContain('Budget: Research ($300.00)');
    expect(screen.getByRole('region', { name: 'Finance summary' }).textContent).toContain(
      'The budget is on track or not yet comparable.',
    );
    cleanup();
    render(forecast([one, { ...one, dimensions: { budget: 'Org', status: 'On track' } }]));
    expect(document.querySelector('[data-series="budget"]')).toBeNull();
  });
});

describe('chargeback', () => {
  it('ranks cost centers by spend in the report chart', () => {
    const result = base(
      'chargeback',
      ['cost_center'],
      [
        { key: 'cost_center', label: 'Cost center', unit: '' },
        { key: 'requests', label: 'Requests', unit: 'count' },
        { key: 'cost_usd', label: 'Recorded cost (USD)', unit: 'USD' },
      ],
      [
        { dimensions: { cost_center: '(unknown)' }, values: { requests: 1_200_000, cost_usd: 400 } },
        { dimensions: { cost_center: 'DEMO-100' }, values: { requests: 7548, cost_usd: 519.52 } },
        { dimensions: { cost_center: 'DEMO-103' }, values: { requests: 7796, cost_usd: 509.43 } },
      ],
    );
    render(result);
    const panel = screen.getByRole('heading', { name: 'Report chart' }).closest('section')!;
    expect((within(panel).getByRole('combobox', { name: /Chart metric/ }) as HTMLSelectElement).value).toBe('cost_usd');
    expect([...panel.querySelectorAll('.report-result-bar-label span')].map((s) => s.textContent)).toEqual([
      'DEMO-100',
      'DEMO-103',
      '(unknown)',
    ]);
  });
});

describe('sections with several groupings', () => {
  it('describes them in plain words', () => {
    expect(
      groupedByText([
        { key: 'cost_center', label: 'Cost center', unit: '' },
        { key: 'model', label: 'Model', unit: '' },
      ]),
    ).toBe('Grouped by cost center and model. Each row is one combination.');
    expect(
      groupedByText([
        { key: 'upstream', label: 'Provider', unit: '' },
        { key: 'day', label: 'Day', unit: '' },
        { key: 'sla_status', label: 'SLA status', unit: '' },
      ]),
    ).toBe('Grouped by provider, day and SLA status. Each row is one combination.');
  });

  it('uses that wording on a multi-grouping section chart', () => {
    const result = sla(true);
    result.sections.push({
      id: 'provider_sla_days',
      title: 'Provider SLA by day',
      columns: [
        { key: 'upstream', label: 'Provider', unit: '' },
        { key: 'day', label: 'Day', unit: '' },
        { key: 'sla_status', label: 'Status', unit: '' },
        { key: 'availability', label: 'Availability', unit: 'ratio' },
      ],
      notes: [],
      rows: [{ dimensions: { upstream: 'Dragon', day: '2026-11-01', sla_status: 'Meets targets' }, values: { availability: 1 } }],
    });
    render(result);
    expect(screen.getByText('Grouped by provider, day and status. Each row is one combination.')).toBeTruthy();
    expect(document.body.textContent).not.toMatch(/complete-dimension|measurements are not combined/);
    // Dates keep to one line, so the Day column is never narrower than a date.
    const days = [...document.querySelectorAll('td')].filter((td) => td.textContent === '2026-11-01');
    expect(days.length).toBeGreaterThan(0);
    for (const td of days) expect(td.classList.contains('report-result-date')).toBe(true);
    const heads = [...document.querySelectorAll('th')].filter((th) => th.textContent?.startsWith('Day'));
    expect(heads.length).toBeGreaterThan(0);
    for (const th of heads) expect(th.classList.contains('report-result-date')).toBe(true);
  });
});
