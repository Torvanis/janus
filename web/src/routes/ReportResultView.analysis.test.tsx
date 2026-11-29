import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter, useLocation } from 'react-router-dom';
import { readFileSync } from 'node:fs';
import { afterEach, expect, it, vi } from 'vitest';
import type { ReportResult } from '../lib/reports';
import { ReportResultView } from './ReportResultView';
import { api } from '../lib/api';

const resultCSS = readFileSync('src/routes/report-result.css', 'utf8');

vi.mock('../lib/api', async (original) => {
  const actual = await original<typeof import('../lib/api')>();
  const missing = () =>
    Promise.reject(new actual.ApiError(404, { message: 'Not found', code: 'not_found', type: 'invalid_request' }));
  return { ...actual, api: { get: vi.fn(missing), post: vi.fn(missing), put: vi.fn(missing), del: vi.fn(missing) } };
});
vi.mock('../app/session', () => ({ useLocalOnly: () => false, useFIPSEdition: () => false }));
afterEach(() => {
  cleanup();
  vi.mocked(api.get).mockReset();
  vi.mocked(api.put).mockReset();
  vi.mocked(api.del).mockReset();
});

function Probe() {
  return <output data-testid="location">{useLocation().search}</output>;
}
function view(ui: React.ReactNode, entry = '/reports?run=r') {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const out = render(ui, {
    wrapper: ({ children }) => (
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={[entry]}>
          {children}
          <Probe />
        </MemoryRouter>
      </QueryClientProvider>
    ),
  });
  out.container.querySelectorAll('details').forEach((d) => {
    if (!d.classList.contains('report-result-columns')) d.open = true;
  });
  return out;
}
const location = () => new URLSearchParams(screen.getByTestId('location').textContent ?? '');

function compared(): ReportResult {
  return {
    version: 1,
    definition: {
      version: 1,
      name: 'Model change',
      template: '',
      scope: 'organization',
      period: 'custom',
      timezone: 'UTC',
      compare: true,
      compare_to: 'same_period_last_year',
      compare_highlight_percent: 10,
      group_mode: 'historical',
      dimensions: ['model'],
      metrics: ['requests', 'cost_usd'],
      filters: {},
      sections: [],
      scenario_discount_percent: 0,
    },
    generated_at: '2026-03-02T00:00:00Z',
    data_cutoff: '2026-03-02T00:00:00Z',
    start: '2026-02-01T00:00:00Z',
    end: '2026-03-01T00:00:00Z',
    comparison: {
      compare_to: 'same_period_last_year',
      start: '2025-02-01T00:00:00Z',
      end: '2025-03-01T00:00:00Z',
      highlight_percent: 10,
    },
    columns: [
      { key: 'model', label: 'model', unit: '' },
      { key: 'requests', label: 'Requests', unit: 'count' },
      { key: 'requests_previous', label: 'Requests (comparison period)', unit: 'count' },
      { key: 'requests_change', label: 'Requests change', unit: 'count' },
      { key: 'requests_change_ratio', label: 'Requests change %', unit: 'ratio' },
      { key: 'cost_usd', label: 'Recorded cost (USD)', unit: 'USD' },
      { key: 'cost_usd_previous', label: 'Recorded cost (USD) (comparison period)', unit: 'USD' },
      { key: 'cost_usd_change', label: 'Recorded cost (USD) change', unit: 'USD' },
      { key: 'cost_usd_change_ratio', label: 'Recorded cost (USD) change %', unit: 'ratio' },
    ],
    rows: [row('gpt', 150, 100, 2, 2), row('claude', 80, 100, 1, 4), row('mini', 105, 100, 1, 1), row('new', 7, 0, 0.5, 0)],
    totals: { requests: 342, cost_usd: 4.5 },
    previous_totals: { requests: 300, cost_usd: 7 },
    comparison_reliable: true,
    warnings: [],
    sections: [],
    source_rows: 342,
  };
}
function row(model: string, cur: number, prev: number, cost: number, prevCost: number) {
  return {
    dimensions: { model },
    values: {
      requests: cur,
      requests_previous: prev,
      requests_change: cur - prev,
      requests_change_ratio: prev > 0 ? (cur - prev) / prev : null,
      cost_usd: cost,
      cost_usd_previous: prevCost,
      cost_usd_change: cost - prevCost,
      cost_usd_change_ratio: prevCost > 0 ? (cost - prevCost) / prevCost : null,
    },
  };
}
const dataTable = () => screen.getByRole('table', { name: 'Report data' });

it('shows per-row changes with up and down marks at the highlight threshold, not color alone', () => {
  view(<ReportResultView result={compared()} runID="c1" />);
  expect(screen.getByText(/Compared with Feb 1 – Feb 28, 2025 \(same period last year\)/)).toBeTruthy();
  expect(screen.getByText(/Changes of 10% or more are marked ▲ up or ▼ down/)).toBeTruthy();
  const table = dataTable();
  const rows = within(table.querySelector('tbody')!).getAllByRole('row');
  const cells = (i: number) => within(rows[i]!).getAllByRole('cell');
  // gpt: +50 requests, +50% → up mark with words for screen readers.
  const up = cells(0).find((c) => c.textContent?.includes('+50%'))!;
  expect(up.getAttribute('data-mark')).toBe('up');
  expect(up.textContent).toContain('▲');
  expect(up.textContent).toContain('up by at least 10%');
  expect(cells(0).some((c) => c.textContent === '+50')).toBe(true);
  // claude: −20% → down mark.
  const down = cells(1).find((c) => c.textContent?.includes('−20%'))!;
  expect(down.getAttribute('data-mark')).toBe('down');
  expect(down.textContent).toContain('down by at least 10%');
  // mini: +5% stays unmarked.
  const small = cells(2).find((c) => c.textContent?.includes('+5%'))!;
  expect(small.getAttribute('data-mark')).toBeNull();
  // new: no positive baseline → no relative change.
  expect(cells(3).some((c) => c.textContent === '—')).toBe(true);
  // Charts plot the metrics, not the comparison columns.
  const picker = screen.getAllByRole('combobox', { name: /Chart metric/ })[0]!;
  expect(within(picker).queryByRole('option', { name: /change/ })).toBeNull();
});

function comparedRates(): ReportResult {
  const r = compared();
  r.definition.metrics = ['requests', 'success_rate'];
  r.columns = [
    { key: 'model', label: 'model', unit: '' },
    { key: 'success_rate', label: 'Success rate', unit: 'ratio' },
    { key: 'success_rate_previous', label: 'Success rate (comparison period)', unit: 'ratio' },
    { key: 'success_rate_change', label: 'Success rate change', unit: 'ratio' },
    { key: 'success_rate_change_ratio', label: 'Success rate change %', unit: 'ratio' },
  ];
  const rate = (model: string, cur: number, prev: number) => ({
    dimensions: { model },
    values: {
      success_rate: cur,
      success_rate_previous: prev,
      success_rate_change: cur - prev,
      success_rate_change_ratio: (cur - prev) / prev,
    },
  });
  r.rows = [rate('gpt', 0.931, 0.991), rate('claude', 0.7, 0.85), rate('mini', 0.99, 0.95)];
  r.totals = { success_rate: 0.931 };
  r.previous_totals = { success_rate: 0.991 };
  return r;
}

it('shows rate changes in percentage points, marked by points, without a percent-of-a-percent column', () => {
  view(<ReportResultView result={comparedRates()} runID="rate1" />);
  // KPI: 99.1% → 93.1% fell 6.0 points.
  const card = within(screen.getByRole('region', { name: 'Overview' }))
    .getByRole('heading', { name: 'Success rate' })
    .closest('.report-result-card')!;
  expect(card.querySelector('.report-result-change')!.textContent).toBe('▼ −6.0 points vs prior (99.1%)');
  expect(screen.getByText(/Changes of 10% or more \(10 points for rates\) are marked ▲ up or ▼ down/)).toBeTruthy();
  const table = dataTable();
  const sub = Array.from(table.querySelectorAll('thead tr'))[1]!;
  expect(Array.from(sub.querySelectorAll('th')).map((h) => h.textContent?.replace(/\u00a0.$/, ''))).toEqual([
    'Now',
    'Earlier',
    'Change',
  ]);
  expect(table.textContent).not.toMatch(/Change %/);
  const rows = within(table.querySelector('tbody')!).getAllByRole('row');
  const cells = (i: number) => within(rows[i]!).getAllByRole('cell');
  // gpt: −6.0 points stays under the 10-point mark.
  const small = cells(0).find((c) => c.textContent?.includes('points'))!;
  expect(small.textContent).toBe('−6.0 points');
  expect(small.getAttribute('data-mark')).toBeNull();
  // claude: 85% → 70% is −15.0 points, marked down by points.
  const down = cells(1).find((c) => c.textContent?.includes('points'))!;
  expect(down.getAttribute('data-mark')).toBe('down');
  expect(down.textContent).toContain('−15.0 points');
  expect(down.textContent).toContain('down by at least 10 points');
  // mini: +4.0 points.
  expect(cells(2).some((c) => c.textContent === '+4.0 points')).toBe(true);
});

it('shows no earlier values when the comparison period lacks data', () => {
  const r = compared();
  r.comparison_reliable = false;
  // Before data began the baseline reads 0 and the server leaves the changes empty.
  r.rows = r.rows.map((row) => ({
    ...row,
    values: {
      ...row.values,
      requests_previous: 0,
      requests_change: null,
      requests_change_ratio: null,
      cost_usd_previous: 0,
      cost_usd_change: null,
      cost_usd_change_ratio: null,
    },
  }));
  view(<ReportResultView result={r} runID="cov1" />);
  expect(screen.getAllByText('Comparison unavailable: incomplete coverage').length).toBeGreaterThan(0);
  const table = dataTable();
  const sub = Array.from(table.querySelectorAll('thead tr'))[1]!;
  const labels = Array.from(sub.querySelectorAll('th')).map((h) => h.textContent?.replace(/\u00a0.$/, ''));
  const earlier = labels.indexOf('Earlier');
  expect(earlier).toBeGreaterThanOrEqual(0);
  for (const tr of within(table.querySelector('tbody')!).getAllByRole('row')) {
    const cells = within(tr).getAllByRole('cell');
    // Cell 0 is the model; the sub-heading row starts at the first metric.
    const cell = cells[earlier + 1]!;
    expect(cell.textContent).toBe('—');
    expect(cell.getAttribute('title')).toBe('Comparison unavailable: incomplete coverage');
  }
});

it('hides and shows comparison and single columns from the Columns menu, in the address', () => {
  view(<ReportResultView result={compared()} runID="c2" />);
  // Header cells by the full column each one sorts (sub-columns show short labels).
  const header = () =>
    within(dataTable())
      .getAllByRole('columnheader')
      .flatMap(
        (h) =>
          h
            .querySelector('button')
            ?.getAttribute('aria-label')
            ?.replace(/^Sort by /, '') ?? [],
      );
  expect(header()).toContain('Requests change %');
  fireEvent.click(screen.getAllByRole('button', { name: 'Hide comparison columns' })[0]!);
  expect(header().some((h) => h?.includes('change'))).toBe(false);
  // Without comparison columns the table is back to one plain header row.
  expect(dataTable().querySelectorAll('thead tr')).toHaveLength(1);
  expect(location().get('report.c2.data.hide')).toContain('requests_change_ratio');
  fireEvent.click(screen.getAllByRole('button', { name: 'Show comparison columns' })[0]!);
  expect(header()).toContain('Requests change %');
  const menu = dataTable().closest('section')!.querySelector('details.report-result-columns')! as HTMLElement;
  fireEvent.click(within(menu).getByRole('checkbox', { name: 'Recorded cost (USD)' }));
  expect(header()).not.toContain('Recorded cost (USD)');
  expect(header()).toContain('Requests');
  expect(within(menu).getByText(/1 hidden/)).toBeTruthy();
});

it('shades numeric cells for the heat map and keeps every value written out', () => {
  view(<ReportResultView result={compared()} runID="c3" />);
  const panel = dataTable().closest('section')!;
  expect(panel.querySelectorAll('td[data-heat]').length).toBe(0);
  fireEvent.click(within(panel as HTMLElement).getByRole('checkbox', { name: 'Heat map' }));
  const heated = [...panel.querySelectorAll<HTMLElement>('td[data-heat]')];
  expect(heated.length).toBeGreaterThan(0);
  const gpt = heated.find((td) => td.textContent === '150')!;
  expect(gpt.style.getPropertyValue('--report-heat')).toBe('1.000');
  expect(within(panel as HTMLElement).getByText(/darker cells hold larger values/)).toBeTruthy();
  expect(location().get('report.c3.data.heat')).toBe('1');
});

it('draws share of total with every part labeled with its percent', () => {
  view(<ReportResultView result={compared()} runID="c4" />);
  fireEvent.click(screen.getByRole('button', { name: 'Share of total' }));
  const bar = screen.getByRole('img', { name: /share of the total/ });
  expect(bar.getAttribute('aria-label')).toContain('gpt 44%');
  const legend = screen.getByRole('list', { name: /share of the total parts/ });
  expect(within(legend).getAllByRole('listitem')).toHaveLength(4);
  expect(legend.textContent).toContain('44% · 150');
  // Distinct-people and rate metrics cannot be shares; overlapping groups neither.
  fireEvent.click(screen.getByRole('button', { name: 'Table' }));
  expect(screen.getByRole('table', { name: 'Report chart summary' })).toBeTruthy();
});

function overTime(): ReportResult {
  const r = compared();
  r.definition.compare = false;
  r.comparison = null;
  r.columns = [
    { key: 'day', label: 'day', unit: '' },
    { key: 'model', label: 'model', unit: '' },
    { key: 'requests', label: 'Requests', unit: 'count' },
    { key: 'success_rate', label: 'Success rate', unit: 'ratio' },
  ];
  const models = ['a', 'b', 'c', 'd', 'e', 'f', 'g', 'h'];
  r.rows = ['2026-02-01', '2026-02-02', '2026-02-03'].flatMap((day, d) =>
    models.map((m, i) => ({
      dimensions: { day, model: m, model_label: `Model ${m.toUpperCase()}` },
      values: { requests: (i + 1) * (d + 1), success_rate: 0.9 },
    })),
  );
  return r;
}

it('stacks a time grouping split by one other grouping as bars, areas or a table', () => {
  const { container } = view(<ReportResultView result={overTime()} runID="t1" />);
  const chart = screen.getByRole('img', { name: 'Requests per day by model' });
  expect(chart.querySelectorAll('g[data-bucket]')).toHaveLength(3);
  // Top six models plus one combined layer for the other two.
  const legend = within(chart.closest('figure')!).getByRole('list', { name: 'Chart series' });
  expect(within(legend).getAllByRole('listitem')).toHaveLength(7);
  expect(legend.textContent).toContain('Model H');
  expect(legend.textContent).toContain('Everything else (2)');
  // Layers differ by pattern as well as color.
  expect(new Set([...legend.querySelectorAll('[data-pattern]')].map((s) => s.getAttribute('data-pattern'))).size).toBe(7);
  // Only additive metrics can be stacked.
  const picker = screen.getAllByRole('combobox', { name: /Chart metric/ })[0]!;
  expect(within(picker).queryByRole('option', { name: /Success rate/ })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Stacked area' }));
  expect(container.querySelectorAll('path[data-series]').length).toBe(7);
  fireEvent.click(screen.getByRole('button', { name: 'Table' }));
  const table = screen.getByRole('table', { name: 'Requests per day by model' });
  const day3 = within(table).getAllByRole('row')[3]!;
  // Largest first: Model H on day 3 is 8 × 3 = 24; the combined layer is A + B = 3 + 6 = 9.
  const cells = within(day3)
    .getAllByRole('cell')
    .map((c) => c.textContent);
  expect(cells[0]).toBe('24');
  expect(cells[cells.length - 1]).toBe('9');
  expect(legend.textContent).not.toContain('Model A');
});

it('saves, restores and resets a person’s view of a saved report', async () => {
  vi.mocked(api.get).mockImplementation(async (path: string) => {
    if (path === '/api/v1/reports/rep-1/view')
      return { view: { tables: { main: { hidden: ['cost_usd'], sort: 'requests', dir: 'desc', q: 'g' } } } } as never;
    throw new Error('unexpected ' + path);
  });
  vi.mocked(api.put).mockImplementation(async (_path: string, body: unknown) => body as never);
  vi.mocked(api.del).mockResolvedValue(undefined as never);
  view(<ReportResultView result={compared()} runID="v1" reportID="rep-1" />);
  // The saved view fills the address when the result opens.
  await waitFor(() => expect(location().get('report.v1.data.sort')).toBe('requests:desc'));
  expect(location().get('report.v1.data.hide')).toBe('cost_usd');
  expect(location().get('report.v1.data.q')).toBe('g');
  const sortButton = (name: string) => within(dataTable()).queryByRole('button', { name: `Sort by ${name}` });
  expect(sortButton('Recorded cost (USD)')).toBeNull();
  expect(sortButton('Requests')!.textContent).toBe('Now\u00a0↓');
  // Save sends what the address shows now.
  fireEvent.click(screen.getAllByRole('button', { name: 'Hide comparison columns' })[0]!);
  fireEvent.click(screen.getByRole('button', { name: 'Save view' }));
  await waitFor(() => expect(api.put).toHaveBeenCalled());
  const [path, body] = vi.mocked(api.put).mock.calls[0]!;
  expect(path).toBe('/api/v1/reports/rep-1/view');
  const saved = (body as { view: { tables: Record<string, { hidden: string[]; sort: string; dir: string; q: string }> } }).view;
  expect(saved.tables.main!.sort).toBe('requests');
  expect(saved.tables.main!.dir).toBe('desc');
  expect(saved.tables.main!.hidden).toContain('requests_change_ratio');
  expect(saved.tables.main!.hidden).toContain('cost_usd');
  expect(await screen.findByText(/View saved/)).toBeTruthy();
  // Reset removes it and shows the standard table again.
  fireEvent.click(screen.getByRole('button', { name: 'Reset view' }));
  await waitFor(() => expect(api.del).toHaveBeenCalledWith('/api/v1/reports/rep-1/view'));
  await waitFor(() => expect(location().get('report.v1.data.hide')).toBeNull());
  expect(location().get('report.v1.data.sort')).toBeNull();
  expect(await screen.findByText(/View reset/)).toBeTruthy();
});

it('keeps an address that already sets the table over the saved view, and hides view controls without access', async () => {
  vi.mocked(api.get).mockResolvedValue({ view: { tables: { main: { sort: 'requests', dir: 'desc' } } } } as never);
  view(<ReportResultView result={compared()} runID="v2" reportID="rep-1" />, '/reports?run=r&report.v2.data.sort=model:asc');
  await waitFor(() => expect(api.get).toHaveBeenCalled());
  expect(location().get('report.v2.data.sort')).toBe('model:asc');
  cleanup();
  vi.mocked(api.get).mockRejectedValue(new Error('forbidden'));
  view(<ReportResultView result={compared()} runID="v3" reportID="rep-2" />);
  await waitFor(() => expect(screen.queryByRole('button', { name: 'Save view' })).toBeNull());
  // Ad-hoc runs have no saved report to keep a view of.
  cleanup();
  view(<ReportResultView result={compared()} runID="v4" />);
  expect(screen.queryByRole('button', { name: 'Save view' })).toBeNull();
});

it('keeps comparison, columns and view controls usable at 390 px', () => {
  const mobile = resultCSS.slice(resultCSS.indexOf('@media (max-width: 600px)'));
  expect(mobile).toMatch(/\.report-result-columns fieldset\s*\{[^}]*position:\s*static/);
  expect(mobile).toMatch(/\.report-result-view-controls\s*\{[^}]*flex-basis:\s*100%/);
  expect(resultCSS).toMatch(/\.report-result-columns > summary\s*\{[^}]*min-height:\s*44px/);
  expect(resultCSS).toMatch(/\.report-result-heat-toggle\s*\{[^}]*min-height:\s*44px/);
  expect(resultCSS).toMatch(/\.report-result-columns fieldset\s*\{[^}]*max-width:\s*min\(22rem, 90vw\)/);
  // Sticky headers of a wide compared table stay inside their scroll box
  // instead of widening the phone's page.
  expect(resultCSS).toMatch(/\.report-result-table-scroll\s*\{[^}]*overflow:\s*auto[^}]*contain:\s*paint/);
  // Wide compared tables: headers wrap onto short lines, the group column stays
  // pinned while the numbers scroll, and the caption is for screen readers only.
  expect(resultCSS).toMatch(/\.report-result th button\s*\{[^}]*white-space:\s*normal[^}]*max-width:\s*14rem/);
  expect(mobile).toMatch(/\.report-result th button\s*\{[^}]*max-width:\s*10rem/);
  expect(resultCSS).toMatch(
    /tbody :is\(td, th\):first-child:not\(\.report-result-numeric\)\s*\{[^}]*position:\s*sticky[^}]*left:\s*0/,
  );
  expect(resultCSS).toMatch(/\.report-result caption\s*\{[^}]*clip:\s*rect\(0, 0, 0, 0\)/);
  // The top y-axis label never touches the text above a chart.
  expect(resultCSS).toMatch(/\.report-result-panel > figure\s*\{[^}]*padding-top/);
  // Marks are not color alone: a left rule and bold text as well as the arrow.
  expect(resultCSS).toMatch(/td\.report-result-marked\s*\{[^}]*font-weight:\s*600/);
});

it('shows fewer, taller layers and evenly spaced dates on a phone-width panel', () => {
  const original = globalThis.ResizeObserver;
  globalThis.ResizeObserver = class {
    constructor(private cb: ResizeObserverCallback) {}
    observe(el: Element) {
      // Panel and axis widths of a 390 px phone.
      const width = el.tagName === 'SECTION' ? 358 : 290;
      this.cb([{ contentRect: { width } } as ResizeObserverEntry], this as unknown as ResizeObserver);
    }
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
  try {
    const r = overTime();
    const days = ['2026-02-01', '2026-02-02', '2026-02-03', '2026-02-04', '2026-02-05', '2026-02-06', '2026-02-07'];
    r.rows = days.flatMap((day, d) =>
      ['a', 'b', 'c', 'd', 'e', 'f', 'g', 'h'].map((m, i) => ({
        dimensions: { day, model: m, model_label: `Model ${m.toUpperCase()}` },
        values: { requests: (i + 1) * (d + 1), success_rate: 0.9 },
      })),
    );
    view(<ReportResultView result={r} runID="m1" />);
    const chart = screen.getByRole('img', { name: 'Requests per day by model' });
    const figure = chart.closest('figure')!;
    const legend = within(figure).getByRole('list', { name: 'Chart series' });
    // Four largest plus one combined layer.
    expect(within(legend).getAllByRole('listitem')).toHaveLength(5);
    expect(legend.textContent).toContain('Everything else (4)');
    expect(screen.getByText(/the 4 largest shown, the rest combined/)).toBeTruthy();
    expect(chart.getAttribute('style')).toContain('height: 260px');
    // Short dates, first and last always, evenly spaced between.
    const ticks = [...figure.querySelectorAll('.chart-x-axis [data-tick]')].map((t) => t.textContent);
    expect(ticks[0]).toBe('Feb 1');
    expect(ticks[ticks.length - 1]).toBe('Feb 7');
    expect(ticks.length).toBeGreaterThan(2);
    expect(ticks.length).toBeLessThan(7);
  } finally {
    globalThis.ResizeObserver = original;
  }
});

it('heads each compared metric once, with Now / Earlier / Change / Change % under it', () => {
  view(<ReportResultView result={compared()} runID="g1" />);
  const table = dataTable();
  const [top, sub] = Array.from(table.querySelectorAll('thead tr'));
  // Top row: the dimension spans both rows; each metric spans its group.
  const groups = Array.from(top!.querySelectorAll('th[scope="colgroup"]'));
  expect(groups.map((g) => [g.textContent, g.getAttribute('colspan')])).toEqual([
    ['Requests', '4'],
    ['Recorded cost (USD)', '4'],
  ]);
  expect(top!.querySelector('th[scope="col"]')!.getAttribute('rowspan')).toBe('2');
  expect(table.querySelectorAll('colgroup[span="4"]')).toHaveLength(2);
  // Sub row: short labels; the sort button still names the full column.
  expect(Array.from(sub!.querySelectorAll('th')).map((h) => h.textContent?.replace(/\u00a0.$/, ''))).toEqual([
    'Now',
    'Earlier',
    'Change',
    'Change %',
    'Now',
    'Earlier',
    'Change',
    'Change %',
  ]);
  expect(table.textContent).not.toContain('(comparison period)');
  // Each sub-column sorts on its own.
  fireEvent.click(within(table).getByRole('button', { name: 'Sort by Recorded cost (USD) change %' }));
  expect(location().get('report.g1.data.sort')).toBe('cost_usd_change_ratio:asc');
  const sorted = within(table).getByRole('button', { name: 'Sort by Recorded cost (USD) change %' }).closest('th')!;
  expect(sorted.getAttribute('aria-sort')).toBe('ascending');
  expect(sorted.textContent).toBe('Change %\u00a0↑');
  const firstRow = within(table.querySelector('tbody')!).getAllByRole('row')[0]!;
  // claude's cost fell from 4 to 1 (−75%): the smallest change comes first.
  expect(within(firstRow).getAllByRole('cell')[0]!.textContent).toBe('claude');
});

it('shows a scroll hint only while a wide table has more to the right', () => {
  view(<ReportResultView result={compared()} runID="s1" />);
  const region = screen.getByRole('region', { name: 'Report data scrollable table' }) as HTMLDivElement;
  const wrap = region.closest('.report-result-table-wrap')!;
  // jsdom has no layout: give the region a scrollable width.
  Object.defineProperty(region, 'scrollWidth', { configurable: true, value: 1200 });
  Object.defineProperty(region, 'clientWidth', { configurable: true, value: 390 });
  fireEvent.scroll(region);
  expect(wrap.getAttribute('data-more')).toBe('true');
  expect(
    within(wrap as HTMLElement)
      .getByText('Scroll for more →')
      .getAttribute('aria-hidden'),
  ).toBe('true');
  region.scrollLeft = 810;
  fireEvent.scroll(region);
  expect(wrap.getAttribute('data-more')).toBeNull();
});
