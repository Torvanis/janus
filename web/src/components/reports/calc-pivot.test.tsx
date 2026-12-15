import { useState } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import type { ReportDefinition, ReportResult } from '../../lib/reports';
import { calcKey, formulaMetrics, insertMetric, newCalculated, unitPreview, type CalcCheck } from '../../lib/reportCalc';
import { CALC_CHECK_DEBOUNCE_MS, CalculatedColumns, PivotDefault, useCalcCheck } from './CalculatedColumns';
import { readFileSync } from 'node:fs';
import { breakable, type PivotResponse } from './PivotPanel';
import type { RowActions } from './DrillActions';
import { ReportResultView } from '../../routes/ReportResultView';

vi.mock('../../lib/api', async (original) => ({
  ...(await original<typeof import('../../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), del: vi.fn() },
}));
vi.mock('../../app/session', () => ({ useLocalOnly: () => false, useFIPSEdition: () => false }));
const mock = vi.mocked(api);

const definition: ReportDefinition = {
  version: 1,
  name: 'Usage',
  template: 'usage',
  scope: 'self',
  period: 'last_30_days',
  timezone: 'UTC',
  compare: false,
  group_mode: 'historical',
  dimensions: ['user', 'model'],
  metrics: ['requests', 'cost_usd'],
  filters: {},
  sections: [],
  scenario_discount_percent: 0,
};
const metrics = [
  { id: 'requests', label: 'Requests' },
  { id: 'cost_usd', label: 'Recorded cost (USD)' },
  { id: 'tokens_out', label: 'Output tokens' },
];

function wrap(ui: React.ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={['/reports?run=r1']}>{ui}</MemoryRouter>
    </QueryClientProvider>,
  );
}

beforeEach(() => vi.resetAllMocks());
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe('calculated column helpers', () => {
  it('makes unique keys that never look like comparison columns', () => {
    expect(calcKey('Cost per request', [])).toBe('calc_cost_per_request');
    expect(calcKey('Cost per request', ['calc_cost_per_request'])).toBe('calc_cost_per_request_2');
    expect(calcKey('Spend change', [])).toBe('calc_spend_value');
    expect(calcKey('!!!', [])).toBe('calc_column');
    expect(newCalculated([{ key: 'calc_column_1', label: 'A', expression: 'requests', unit: 'number' }]).key).toBe(
      'calc_column_2',
    );
  });
  it('inserts a metric at the cursor with spaces', () => {
    expect(insertMetric('', 'requests')).toEqual({ text: 'requests', cursor: 8 });
    expect(insertMetric('cost_usd /', 'requests')).toEqual({ text: 'cost_usd / requests', cursor: 19 });
    expect(insertMetric('( / requests)', 'errors', 1)).toEqual({ text: '(errors / requests)', cursor: 7 });
    expect(insertMetric('a+b', 'errors', 1, 2).text).toBe('a errors b');
    expect(formulaMetrics('cost_usd / requests + cost_usd', ['requests', 'cost_usd', 'errors'])).toEqual([
      'cost_usd',
      'requests',
    ]);
    expect(unitPreview('ratio')).toContain('0.125 reads 12.5%');
    expect(unitPreview('currency')).toContain('$0.0042');
  });
});

describe('CalculatedColumns', () => {
  function Harness() {
    const [d, setD] = useState<ReportDefinition>(definition);
    const check = useCalcCheck(d.calculated, d.metrics);
    return (
      <>
        <CalculatedColumns
          value={d}
          metrics={metrics}
          errors={check.errors}
          checking={check.checking}
          onChange={(patch) => setD((x) => ({ ...x, ...patch }))}
        />
        <output data-testid="state">
          {JSON.stringify({ calculated: d.calculated ?? [], metrics: d.metrics, problem: check.problem })}
        </output>
      </>
    );
  }
  const state = () =>
    JSON.parse(screen.getByTestId('state').textContent ?? '{}') as {
      calculated: { key: string; label: string; expression: string; unit: string }[];
      metrics: string[];
      problem: string;
    };

  it('adds, edits, checks with the server and removes a column', async () => {
    const answers: CalcCheck[] = [];
    mock.post.mockImplementation((path: string, body: unknown) => {
      expect(path).toBe('/api/v1/reports/calculated/validate');
      const { calculated } = body as { calculated: { expression: string }[] };
      const bad = calculated[0]?.expression.includes('bogus');
      const answer: CalcCheck = bad
        ? { valid: false, field_errors: [{ index: 0, field: 'expression', message: 'Unknown metric “bogus”.' }], columns: [] }
        : { valid: true, field_errors: [], columns: [] };
      answers.push(answer);
      return Promise.resolve(answer);
    });
    wrap(<Harness />);
    expect(screen.getByRole('heading', { name: 'Calculated columns' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Add calculated column' }));
    const group = screen.getByRole('group', { name: 'Column 1' });
    fireEvent.change(within(group).getByRole('textbox', { name: 'Name' }), { target: { value: 'Tokens per request' } });
    const formula = within(group).getByRole('textbox', { name: 'Formula' });
    fireEvent.change(formula, { target: { value: 'bogus /' } });
    // Live check: the server's message shows under the formula.
    expect(await screen.findByText('Unknown metric “bogus”.', {}, { timeout: CALC_CHECK_DEBOUNCE_MS + 3000 })).toBeTruthy();
    expect(formula.getAttribute('aria-invalid')).toBe('true');
    expect(state().problem).toBe('Calculated column 1: Unknown metric “bogus”.');
    // Picking a metric the report lacks inserts it and adds it to the report.
    fireEvent.change(formula, { target: { value: '/ requests' } });
    (formula as HTMLInputElement).setSelectionRange(0, 0);
    fireEvent.change(within(group).getByRole('combobox', { name: 'Insert a metric into the formula of column 1' }), {
      target: { value: 'tokens_out' },
    });
    expect(state().calculated[0]?.expression).toBe('tokens_out / requests');
    expect(state().metrics).toEqual(['requests', 'cost_usd', 'tokens_out']);
    fireEvent.change(within(group).getByRole('combobox', { name: 'Shows as' }), { target: { value: 'ratio' } });
    expect(within(group).getByText(/0.125 reads 12.5%/)).toBeTruthy();
    await waitFor(() => expect(state().problem).toBe(''), { timeout: CALC_CHECK_DEBOUNCE_MS + 3000 });
    expect(state().calculated[0]).toEqual({
      key: 'calc_column_1',
      label: 'Tokens per request',
      expression: 'tokens_out / requests',
      unit: 'ratio',
    });
    fireEvent.click(within(group).getByRole('button', { name: 'Remove column 1' }));
    expect(state().calculated).toEqual([]);
    expect(answers.length).toBeGreaterThan(0);
  });

  it('stops at ten columns', () => {
    mock.post.mockResolvedValue({ valid: true, field_errors: [], columns: [] });
    wrap(<Harness />);
    const add = screen.getByRole('button', { name: 'Add calculated column' });
    for (let i = 0; i < 10; i++) fireEvent.click(add);
    expect((add as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText('Up to 10 calculated columns.')).toBeTruthy();
    expect(new Set(state().calculated.map((f) => f.key)).size).toBe(10);
  });
});

describe('PivotDefault', () => {
  function Harness({ initial }: { initial: ReportDefinition }) {
    const [d, setD] = useState(initial);
    return (
      <>
        <PivotDefault
          value={d}
          dimensions={[
            { id: 'user', label: 'User' },
            { id: 'model', label: 'Model' },
          ]}
          values={[
            { id: 'requests', label: 'Requests' },
            { id: 'calc_cpr', label: 'Cost per request' },
          ]}
          onChange={(patch) => setD((x) => ({ ...x, ...patch }))}
        />
        <output data-testid="pivot">{JSON.stringify(d.pivot ?? null)}</output>
      </>
    );
  }
  it('appears only for two groupings and saves rows, columns and value', () => {
    const { unmount } = render(<Harness initial={{ ...definition, dimensions: ['user'] }} />);
    expect(screen.queryByRole('checkbox', { name: 'Open the data as a pivot table' })).toBeNull();
    unmount();
    render(<Harness initial={definition} />);
    fireEvent.click(screen.getByRole('checkbox', { name: 'Open the data as a pivot table' }));
    expect(JSON.parse(screen.getByTestId('pivot').textContent!)).toEqual({
      main: { rows: 'user', columns: 'model', metric: 'requests' },
    });
    fireEvent.change(screen.getByRole('combobox', { name: 'Pivot rows' }), { target: { value: 'model' } });
    fireEvent.change(screen.getByRole('combobox', { name: 'Pivot value' }), { target: { value: 'calc_cpr' } });
    expect(JSON.parse(screen.getByTestId('pivot').textContent!)).toEqual({
      main: { rows: 'model', columns: 'user', metric: 'calc_cpr' },
    });
    fireEvent.click(screen.getByRole('checkbox', { name: 'Open the data as a pivot table' }));
    expect(screen.getByTestId('pivot').textContent).toBe('null');
  });
});

describe('pivot view in the reader', () => {
  const result = (): ReportResult => ({
    version: 1,
    definition: {
      ...definition,
      calculated: [{ key: 'calc_cpr', label: 'Cost per request', expression: 'cost_usd / requests', unit: 'currency' }],
    },
    generated_at: '2026-11-24T13:00:00Z',
    data_cutoff: '2026-11-24T12:00:00Z',
    start: '2026-11-01T00:00:00Z',
    end: '2026-11-24T00:00:00Z',
    columns: [
      { key: 'user', label: 'User', unit: '' },
      { key: 'model', label: 'Model', unit: '' },
      { key: 'requests', label: 'Requests', unit: 'count' },
      { key: 'calc_cpr', label: 'Cost per request', unit: 'USD', per_unit: true },
    ],
    rows: [
      { dimensions: { user: 'u1', model: 'm1' }, values: { requests: 10, calc_cpr: 0.0042 } },
      { dimensions: { user: 'u2', model: 'm2' }, values: { requests: 5, calc_cpr: null } },
    ],
    totals: { requests: 15, calc_cpr: 0.0028 },
    warnings: [],
    sections: [],
    source_rows: 15,
  });
  const pivot: PivotResponse = {
    pivot: {
      table: 'main',
      title: 'Data',
      metric: { key: 'requests', label: 'Requests', unit: 'count' },
      rows: { key: 'user', label: 'User' },
      columns: { key: 'model', label: 'Model' },
      column_values: [
        { key: 'm1', label: 'm1' },
        { key: '(other)', label: 'Other', other: true },
      ],
      row_values: [
        { key: 'u1', label: 'Ada', cells: [10, null], total: 10 },
        { key: 'u2', label: 'Grace', cells: [null, 5], total: 5 },
      ],
      column_totals: [10, 5],
      grand_total: 15,
      totals: true,
      row_count: 2,
      other_columns: 1,
      notes: ['Columns show the top 1 model values by requests. The other 1 are combined into Other.'],
    },
    metrics: [
      { key: 'requests', label: 'Requests', unit: 'count' },
      { key: 'calc_cpr', label: 'Cost per request', unit: 'USD', per_unit: true },
    ],
    dimensions: ['user', 'model'],
    limit: 200,
    has_more: false,
  };

  it('shows calculated columns in the table and cards, and switches to a server pivot', async () => {
    const paths: string[] = [];
    mock.get.mockImplementation((path: string) => {
      if (!path.includes('/pivot')) return Promise.resolve({ exports: [], formats: ['csv'] });
      paths.push(path);
      return Promise.resolve(pivot);
    });
    const view = wrap(<ReportResultView result={result()} runID="r1" />);
    // Table | Pivot sits on the Report data table in view, not inside Complete data.
    const data = view.container.querySelector<HTMLElement>('.report-result-data')!;
    expect(data.closest('details')).toBeNull();
    expect(screen.getAllByRole('table', { name: 'Report data' })).toHaveLength(1);
    expect(within(data).getByRole('group', { name: 'Report data view' })).toBeTruthy();
    // The calculated column: a card and a table column. Cost per request is a
    // per-request amount, so it keeps the exact figure (not "<$0.01").
    expect(screen.getAllByText('$0.002800').length).toBeGreaterThan(0);
    const table = screen.getByRole('table', { name: 'Report data' });
    expect(within(table).getByRole('button', { name: /Sort by Cost per request/ })).toBeTruthy();
    expect(within(table).getByTitle(/0\.0042/).textContent).toBe('$0.004200');
    const toggle = screen.getByRole('group', { name: 'Report data view' });
    expect(within(toggle).getByRole('button', { name: 'Table' }).getAttribute('aria-pressed')).toBe('true');
    await act(async () => {
      fireEvent.click(within(toggle).getByRole('button', { name: 'Pivot' }));
    });
    const grid = await screen.findByRole('table', { name: /Report data: Requests by user and model/ });
    expect(paths[0]).toBe('/api/v1/reports/runs/r1/sections/main/pivot?limit=200');
    const heads = within(grid)
      .getAllByRole('columnheader')
      .map((h) => h.textContent?.replace(/\s+/g, ' ').trim());
    expect(heads).toEqual(['User ↓ / Model →', 'm1', 'Other', 'Total']);
    const ada = within(grid).getByRole('row', { name: /Ada/ });
    expect(
      within(ada)
        .getAllByRole('cell')
        .map((c) => c.textContent),
    ).toEqual(['10', '—', '10']);
    const total = within(grid).getAllByRole('row').at(-1)!;
    expect(
      within(total)
        .getAllByRole('cell')
        .map((c) => c.textContent),
    ).toEqual(['10', '5', '15']);
    expect(screen.getByText(/combined into Other/)).toBeTruthy();
    expect(screen.getByRole('link', { name: 'CSV' }).getAttribute('href')).toBe(
      '/api/v1/reports/runs/r1/sections/main/pivot?metric=requests&rows=user&format=csv',
    );
    // Heat map shades cells, never totals.
    const panel = grid.closest('section')!;
    fireEvent.click(within(panel as HTMLElement).getByRole('checkbox', { name: 'Heat map' }));
    const shaded = within(within(panel as HTMLElement).getByRole('row', { name: /Ada/ })).getAllByRole('cell');
    expect(shaded[0]!.hasAttribute('data-heat')).toBe(true);
    expect(shaded[2]!.hasAttribute('data-heat')).toBe(false);
    // Another value asks the server again.
    fireEvent.change(screen.getByRole('combobox', { name: 'Report data pivot value' }), { target: { value: 'calc_cpr' } });
    await waitFor(() => expect(paths.at(-1)).toBe('/api/v1/reports/runs/r1/sections/main/pivot?metric=calc_cpr&limit=200'));
  });

  it('keeps per-request money exact while money totals read <$0.01', async () => {
    mock.get.mockImplementation((path: string) =>
      Promise.resolve(
        path.includes('/pivot')
          ? {
              ...pivot,
              pivot: {
                ...pivot.pivot,
                metric: { key: 'calc_cpr', label: 'Cost per request', unit: 'USD', per_unit: true },
                row_values: [
                  { key: 'u1', label: 'Ada', cells: [0.000042, null], total: 0.000042 },
                  { key: 'u2', label: 'Grace', cells: [null, 0.00003], total: 0.00003 },
                ],
                column_totals: [0.000042, 0.00003],
                grand_total: 0.000036,
              },
            }
          : { exports: [], formats: ['csv'] },
      ),
    );
    const sub = result();
    sub.definition = { ...sub.definition, pivot: { main: { rows: 'user', columns: 'model', metric: 'calc_cpr' } } };
    sub.columns = [
      { key: 'user', label: 'User', unit: '' },
      { key: 'model', label: 'Model', unit: '' },
      { key: 'requests', label: 'Requests', unit: 'count' },
      { key: 'cost_usd', label: 'Recorded cost (USD)', unit: 'USD' },
      // The server marks a money/count calculated column as per request.
      { key: 'calc_cpr', label: 'Cost per request', unit: 'USD', per_unit: true },
    ];
    sub.rows = [
      { dimensions: { user: 'u1', model: 'm1' }, values: { requests: 100, cost_usd: 0.0042, calc_cpr: 0.000042 } },
      { dimensions: { user: 'u2', model: 'm2' }, values: { requests: 50, cost_usd: 0.0015, calc_cpr: 0.00003 } },
    ];
    sub.totals = { requests: 150, cost_usd: 0.0057, calc_cpr: 0.000038 };
    wrap(<ReportResultView result={sub} runID="r1" />);
    // Overview cards: the spend total is a summary, the cost per request exact.
    const cards = screen.getByRole('region', { name: 'Overview' });
    expect(within(cards).getByText('$0.000038')).toBeTruthy();
    expect(within(cards).getByText('<$0.01')).toBeTruthy();
    // The pivot of the per-request column: every cell and total exact.
    const grid = await screen.findByRole('table', { name: /Report data: Cost per request by user and model/ });
    const ada = within(grid).getByRole('row', { name: /Ada/ });
    expect(
      within(ada)
        .getAllByRole('cell')
        .map((c) => c.textContent),
    ).toEqual(['$0.000042', '—', '$0.000042']);
    expect(within(grid).getByText('$0.000036')).toBeTruthy();
    expect(within(grid).queryByText('<$0.01')).toBeNull();
    // The table: each row's cost per request exact, its spend a summary.
    fireEvent.click(within(screen.getByRole('group', { name: 'Report data view' })).getByRole('button', { name: 'Table' }));
    const table = await screen.findByRole('table', { name: 'Report data' });
    const first = within(table).getByRole('row', { name: /u1|m1/ });
    const cells = within(first)
      .getAllByRole('cell')
      .map((c) => c.textContent);
    expect(cells).toContain('$0.000042');
    expect(cells).toContain('<$0.01');
  });

  it('offers no pivot for one grouping and opens a saved pivot first', async () => {
    const one = result();
    one.definition = { ...one.definition, dimensions: ['user'] };
    const first = wrap(<ReportResultView result={one} runID="r1" />);
    expect(screen.queryByRole('group', { name: 'Report data view' })).toBeNull();
    first.unmount();
    mock.get.mockImplementation((path: string) =>
      Promise.resolve(path.includes('/pivot') ? pivot : { exports: [], formats: ['csv'] }),
    );
    const saved = result();
    saved.definition = { ...saved.definition, pivot: { main: { rows: 'user', columns: 'model', metric: 'requests' } } };
    const second = wrap(<ReportResultView result={saved} runID="r1" />);
    const grid = await screen.findByRole('table', { name: /Requests by user and model/ });
    expect(second.container.querySelector('.report-result-data')!.contains(grid)).toBe(true);
    expect(grid.closest('details')).toBeNull();
    expect(mock.get.mock.calls.map((c) => c[0]).find((p) => p.includes('/pivot'))).toBe(
      '/api/v1/reports/runs/r1/sections/main/pivot?metric=requests&rows=user&limit=200',
    );
  });

  it('phones get a narrow first column and headers that break only at separators', async () => {
    const css = readFileSync('src/components/reports/pivot.css', 'utf8');
    const phone = css.slice(css.indexOf('@media (max-width: 600px)'));
    // Beats the data table's 14rem group-name column: (0,3,3) over (0,3,2).
    expect(css).toMatch(/\.report-result \.report-pivot-table :is\(tbody, tfoot\) > tr > th\.report-pivot-row,/);
    expect(phone).toMatch(/th\.report-pivot-row,[^{]*\{[^}]*max-width: min\(36vw, 8\.5rem\);/);
    expect(phone).toMatch(/th\.report-pivot-row \.report-pivot-label \{[^}]*text-overflow: ellipsis;/);
    expect(phone).toMatch(/td\.report-result-numeric \{[^}]*min-width: 5\.5rem;/);
    expect(css).toMatch(/th\.report-pivot-head \{[^}]*overflow-wrap: normal;[^}]*word-break: normal;/);
    expect(css).not.toMatch(/overflow-wrap: anywhere/);

    const long = { ...pivot, pivot: { ...pivot.pivot } };
    long.pivot.column_values = [{ key: 'typesafe/jev-router', label: 'typesafe/jev-router' }, ...pivot.pivot.column_values];
    long.pivot.row_values = pivot.pivot.row_values.map((r) => ({ ...r, cells: [1, ...r.cells] }));
    long.pivot.column_totals = [2, ...pivot.pivot.column_totals];
    mock.get.mockImplementation((path: string) =>
      Promise.resolve(path.includes('/pivot') ? long : { exports: [], formats: ['csv'] }),
    );
    const saved = result();
    saved.definition = { ...saved.definition, pivot: { main: { rows: 'user', columns: 'model', metric: 'requests' } } };
    wrap(<ReportResultView result={saved} runID="r1" />);
    const grid = await screen.findByRole('table', { name: /Requests by user and model/ });
    const head = within(grid).getByRole('columnheader', { name: 'typesafe/jev-router' });
    expect(head.classList.contains('report-pivot-head')).toBe(true);
    expect(head.getAttribute('title')).toBe('typesafe/jev-router');
    expect(head.querySelectorAll('wbr')).toHaveLength(1);
    const ada = within(grid).getByRole('rowheader', { name: 'Ada' });
    expect(ada.classList.contains('report-pivot-row')).toBe(true);
    expect(ada.getAttribute('title')).toBe('Ada');
    // Without row actions the row names are plain text.
    expect(within(ada).queryByRole('button')).toBeNull();
  });

  it('breaks labels after / _ . @ : only', () => {
    const { container } = render(<p>{breakable('typesafe/jev-router@v2.1')}</p>);
    expect(container.textContent).toBe('typesafe/jev-router@v2.1');
    expect(container.querySelectorAll('wbr')).toHaveLength(3);
    expect(breakable('gpt-4o')).toBe('gpt-4o');
  });

  it('pivot row names open the same row actions as the table', async () => {
    mock.get.mockImplementation((path: string) =>
      Promise.resolve(path.includes('/pivot') ? pivot : { exports: [], formats: ['csv'] }),
    );
    const onDrill = vi.fn();
    const rowActions: RowActions = {
      dimensions: ['user', 'model'],
      dimensionLabel: (id) => ({ user: 'User', model: 'Model' })[id] ?? id,
      depth: 0,
      canDrill: true,
      choices: () => ({ suggested: [{ id: 'day', label: 'Day' }], more: [] }),
      onDrill,
    };
    const saved = result();
    saved.definition = { ...saved.definition, pivot: { main: { rows: 'user', columns: 'model', metric: 'requests' } } };
    wrap(<ReportResultView result={saved} runID="r1" rowActions={rowActions} />);
    const grid = await screen.findByRole('table', { name: /Requests by user and model/ });
    fireEvent.click(within(grid).getByRole('button', { name: 'Actions for Ada' }));
    const sheet = screen.getByRole('dialog', { name: 'Ada' });
    fireEvent.click(within(sheet).getByRole('button', { name: 'By day' }));
    expect(onDrill).toHaveBeenCalledWith({ table: 'main', dimension: 'user', value: 'u1', label: 'Ada' }, 'day');
  });
});
