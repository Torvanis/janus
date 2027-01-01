import { act, cleanup, fireEvent, render as rtlRender, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { readFileSync } from 'node:fs';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { api, ApiError } from '../lib/api';
import type { PagedResult, PagedRow, ReportExport } from '../lib/reportResults';
import { availableUntil, fileSize, otherLabel, sectionPagePath, showingText, tableKeys, topNNote } from '../lib/reportResults';
import { ReportResultView } from './ReportResultView';

vi.mock('../lib/api', async (original) => ({
  ...(await original<typeof import('../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), del: vi.fn() },
}));
const session = vi.hoisted(() => ({ fips: false }));
vi.mock('../app/session', () => ({ useLocalOnly: () => false, useFIPSEdition: () => session.fips }));
const get = vi.mocked(api.get);
const post = vi.mocked(api.post);
const resultCSS = readFileSync('src/routes/report-result.css', 'utf8');

type Handler = (path: string) => unknown;
let routes: Handler = () => undefined;
const apiError = (status: number, code = 'x') => new ApiError(status, { message: code, code, type: 'invalid_request' });
beforeEach(() => {
  routes = () => undefined;
  get.mockImplementation((path: string) => {
    const answer = routes(path);
    if (answer instanceof Error) return Promise.reject(answer);
    if (answer instanceof Promise) return answer;
    if (answer === undefined) return Promise.reject(apiError(404, 'not_found'));
    return Promise.resolve(answer);
  });
  post.mockReset();
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  get.mockReset();
  session.fips = false;
});
async function flush() {
  await act(async () => {
    await Promise.resolve();
  });
}
function render(ui: Parameters<typeof rtlRender>[0]) {
  const view = rtlRender(ui, {
    wrapper: ({ children }) => <MemoryRouter initialEntries={['/reports?run=r']}>{children}</MemoryRouter>,
  });
  view.container.querySelectorAll('details').forEach((detail) => {
    detail.open = true;
  });
  return view;
}
const rowsFrom = (from: number, n: number): PagedRow[] =>
  Array.from({ length: n }, (_, i) => ({ dimensions: { model: `model-${from + i}` }, values: { requests: from + i } }));
function base(): PagedResult {
  return {
    version: 2,
    definition: {
      version: 1,
      sections: [],
      name: 'Big usage',
      template: 'usage',
      timezone: 'UTC',
      group_mode: 'historical',
      dimensions: ['model'],
      metrics: ['requests'],
      filters: {},
      compare: false,
      scenario_discount_percent: 0,
      scope: 'self',
      team_id: '',
      period: 'custom',
    },
    generated_at: '2026-11-24T13:00:00Z',
    data_cutoff: '2026-11-24T12:00:00Z',
    data_as_of: '2026-11-24T12:00:00Z',
    start: '2026-11-01T00:00:00Z',
    end: '2026-11-24T00:00:00Z',
    columns: [
      { key: 'model', label: 'Model', unit: '' },
      { key: 'requests', label: 'Requests', unit: 'count' },
    ],
    rows: [{ dimensions: { model: 'alpha' }, values: { requests: 3 } }],
    totals: { requests: 3 },
    warnings: [],
    sections: [],
    source_rows: 4,
  };
}
function paged(): PagedResult {
  return { ...base(), paged: true, row_count: 48213, rows: rowsFrom(0, 100) };
}
const page = (offset: number, n: number, total = 48213) => ({
  section: { key: 'main', title: 'Data', columns: base().columns, notes: [], row_count: 48213, paged: true },
  rows: rowsFrom(offset, n),
  total,
  offset,
  limit: n,
  next_cursor: null,
  has_more: offset + n < total,
});
const mainTable = () => screen.getByRole('table', { name: 'Report data' });

it('formats paging, Other, sizes and keep dates in plain words', () => {
  expect(showingText(100, 100, 48213)).toBe('Showing 101–200 of 48,213');
  expect(showingText(0, 0, 0)).toBe('Showing 0 of 0');
  expect(otherLabel({ n: 10, metric: 'cost', groups: 47, other_groups: 37 })).toBe('Other (37 groups)');
  expect(otherLabel({ n: 10, metric: 'cost', groups: 11, other_groups: 1 })).toBe('Other (1 group)');
  expect(topNNote({ n: 10, metric: 'cost', groups: 47, other_groups: 37 }, 'Cost')).toBe(
    'Top 10 by Cost; 37 smaller groups combined into Other',
  );
  expect(topNNote({ n: 10, metric: 'cost', groups: 7, other_groups: 0 }, 'Cost')).toBe('');
  expect(fileSize(820)).toBe('820 bytes');
  expect(fileSize(1234)).toBe('1.2 KB');
  expect(fileSize(48_500_000)).toBe('49 MB');
  expect(availableUntil('2026-12-24T10:00:00Z', 'UTC', new Date('2026-11-24T00:00:00Z'))).toBe('Available until Dec 24');
  expect(availableUntil('2027-01-02T10:00:00Z', 'UTC', new Date('2026-11-24T00:00:00Z'))).toBe('Available until Jan 2, 2027');
  expect(tableKeys([{ id: 'models' }, { id: 'users' }, { id: 'models' }, { id: 'models' }])).toEqual([
    'models',
    'users',
    'models~2',
    'models~3',
  ]);
  expect(sectionPagePath('r/1', 'models~2', { limit: 25, offset: 50, sort: 'requests', dir: 'desc', q: 'gpt 4' })).toBe(
    '/api/v1/reports/runs/r%2F1/sections/models~2?limit=25&page=3&sort=requests&dir=desc&q=gpt+4',
  );
});

it('pages a large table on the server and keeps the previous page visible while loading', async () => {
  let answer: (value: unknown) => void = () => {};
  routes = (path) =>
    path.includes('/sections/main') ? new Promise((resolve) => (answer = resolve)) : { exports: [], formats: [] };
  render(<ReportResultView result={paged()} runID="r" />);
  await flush();
  // The first page comes from the preview without a request.
  expect(get.mock.calls.some(([path]) => path.includes('/sections/'))).toBe(false);
  expect(screen.getByText('Showing 1–25 of 48,213')).toBeTruthy();
  expect(screen.getByText('48,213 rows')).toBeTruthy();
  expect(mainTable().closest('section')!.getAttribute('data-collection-mode')).toBe('server-page');
  fireEvent.click(screen.getByRole('button', { name: 'Next Report data page' }));
  expect(get).toHaveBeenCalledWith('/api/v1/reports/runs/r/sections/main?limit=25&page=2');
  // Still showing the previous rows, marked as loading.
  expect(within(mainTable()).getByText('model-0')).toBeTruthy();
  expect(screen.getByText(/Loading…/)).toBeTruthy();
  expect(mainTable().closest('[aria-busy]')).toBeTruthy();
  await act(async () => answer(page(25, 25)));
  expect(within(mainTable()).getByText('model-25')).toBeTruthy();
  expect(within(mainTable()).queryByText('model-0')).toBeNull();
  expect(screen.getByText('Showing 26–50 of 48,213')).toBeTruthy();
  expect(screen.queryByText(/Loading…/)).toBeNull();
  // A bigger page size goes back to the first page.
  routes = (path) => (path.includes('/sections/main') ? page(0, 100) : { exports: [], formats: [] });
  fireEvent.change(screen.getByRole('combobox', { name: 'Report data rows per page' }), { target: { value: '100' } });
  await flush();
  expect(screen.getByText('Showing 1–100 of 48,213')).toBeTruthy();
});

it('sorts on the server by clicking headers, ascending then descending', async () => {
  routes = (path) => (path.includes('/sections/main') ? page(0, 25) : { exports: [], formats: [] });
  render(<ReportResultView result={paged()} runID="r" />);
  fireEvent.click(within(mainTable()).getByRole('button', { name: 'Sort by Requests' }));
  expect(get).toHaveBeenLastCalledWith('/api/v1/reports/runs/r/sections/main?limit=25&page=1&sort=requests&dir=asc');
  await flush();
  fireEvent.click(within(mainTable()).getByRole('button', { name: 'Sort by Requests' }));
  expect(get).toHaveBeenLastCalledWith('/api/v1/reports/runs/r/sections/main?limit=25&page=1&sort=requests&dir=desc');
  await flush();
  expect(
    within(mainTable())
      .getByRole('columnheader', { name: /Requests/ })
      .getAttribute('aria-sort'),
  ).toBe('descending');
});

it('searches on the server 300 ms after typing stops', async () => {
  vi.useFakeTimers();
  routes = (path) =>
    path.includes('/sections/main')
      ? { ...page(0, 1, 1), rows: [{ dimensions: { model: 'model-7' }, values: { requests: 7 } }] }
      : { exports: [], formats: [] };
  render(<ReportResultView result={paged()} runID="r" />);
  const box = screen.getByRole('searchbox', { name: 'Search Report data' });
  fireEvent.change(box, { target: { value: 'mod' } });
  await act(async () => {
    await vi.advanceTimersByTimeAsync(200);
  });
  fireEvent.change(box, { target: { value: 'model-7' } });
  await act(async () => {
    await vi.advanceTimersByTimeAsync(299);
  });
  expect(get.mock.calls.some(([path]) => path.includes('/sections/'))).toBe(false);
  expect((box as HTMLInputElement).value).toBe('model-7');
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1);
  });
  expect(get).toHaveBeenCalledWith('/api/v1/reports/runs/r/sections/main?limit=25&page=1&q=model-7');
  expect(get.mock.calls.filter(([path]) => path.includes('/sections/'))).toHaveLength(1);
  expect(within(mainTable()).getByText('model-7')).toBeTruthy();
  expect(screen.getByText('Showing 1–1 of 1')).toBeTruthy();
  expect(screen.getByText('1 matching of 48,213 rows')).toBeTruthy();
});

it('explains a removed result and offers to run it again', async () => {
  const runAgain = vi.fn();
  routes = (path) => (path.includes('/sections/main') ? apiError(410, 'expired') : { exports: [], formats: [] });
  render(<ReportResultView result={paged()} runID="r" onRunAgain={runAgain} />);
  fireEvent.click(screen.getByRole('button', { name: 'Next Report data page' }));
  await flush();
  const alert = screen.getByRole('alert');
  expect(alert.textContent).toContain('This result was removed after its keep period.');
  expect(within(mainTable()).queryAllByRole('row')).toHaveLength(1); // header only
  fireEvent.click(within(alert).getByRole('button', { name: 'Run again' }));
  expect(runAgain).toHaveBeenCalled();
});

it('offers Try again when a page fails to load', async () => {
  let fail = true;
  routes = (path) =>
    path.includes('/sections/main') ? (fail ? apiError(500, 'internal') : page(25, 25)) : { exports: [], formats: [] };
  render(<ReportResultView result={paged()} runID="r" />);
  fireEvent.click(screen.getByRole('button', { name: 'Next Report data page' }));
  await flush();
  expect(screen.getByRole('alert').textContent).toContain('These rows could not be loaded.');
  fail = false;
  fireEvent.click(within(screen.getByRole('alert')).getByRole('button', { name: 'Try again' }));
  await flush();
  expect(screen.queryByRole('alert')).toBeNull();
  expect(within(mainTable()).getByText('model-25')).toBeTruthy();
});

it('reads a repeated paged section by its numbered key and leaves small tables in the browser', async () => {
  routes = (path) =>
    path.includes('/sections/')
      ? { ...page(0, 25), section: { ...page(0, 25).section, key: 'portfolio_model~2' } }
      : { exports: [], formats: [] };
  const result = base();
  const section = (rows: PagedRow[], extra = {}) => ({
    id: 'portfolio_model',
    title: 'Models',
    columns: base().columns,
    rows,
    notes: [],
    ...extra,
  });
  result.paged = true;
  result.sections = [section(rowsFrom(0, 3)), section(rowsFrom(0, 100), { title: 'Models again', paged: true, row_count: 900 })];
  render(<ReportResultView result={result} runID="r" />);
  const again = screen.getByRole('table', { name: 'Models again' });
  expect(again.closest('section')!.getAttribute('data-collection-mode')).toBe('server-page');
  expect(screen.getByRole('table', { name: 'Models' }).closest('section')!.getAttribute('data-collection-mode')).toBe(
    'frozen-report',
  );
  expect(screen.getByRole('table', { name: 'Report data' }).closest('section')!.getAttribute('data-collection-mode')).toBe(
    'frozen-report',
  );
  fireEvent.click(screen.getByRole('button', { name: 'Next Models again page' }));
  expect(get).toHaveBeenLastCalledWith('/api/v1/reports/runs/r/sections/portfolio_model~2?limit=25&page=2');
  await flush();
});

function withOther(): PagedResult {
  const result = base();
  result.definition.dimensions = ['model'];
  result.columns = [
    { key: 'model', label: 'Model', unit: '' },
    { key: 'cost_nanousd', label: 'Cost', unit: 'nanousd' },
  ];
  result.rows = [
    { dimensions: { model: 'big' }, values: { cost_nanousd: 9e9 } },
    { dimensions: { model: 'small' }, values: { cost_nanousd: 1e9 } },
    { dimensions: { model: '(other)' }, values: { cost_nanousd: 20e9 }, other: true },
  ];
  result.rows_top_n = { n: 2, metric: 'cost_nanousd', groups: 39, other_groups: 37 };
  return result;
}

it('shows the Other row muted and last, with the cap note and no drill-down', async () => {
  routes = () => ({ exports: [], formats: [] });
  const drill = vi.fn();
  render(<ReportResultView result={withOther()} runID="r" onDrillDown={drill} />);
  await flush();
  const panel = mainTable().closest('section')!;
  expect(within(panel).getByText('Top 2 by Cost; 37 smaller groups combined into Other')).toBeTruthy();
  const lastRow = () => within(mainTable()).getAllByRole('row').at(-1)!;
  expect(lastRow().className).toBe('report-result-other');
  const label = within(lastRow()).getByText('Other (37 groups)');
  expect(label.className).toBe('report-result-other-label');
  expect(within(lastRow()).queryByRole('button', { name: /Explore/ })).toBeNull();
  expect(within(mainTable()).getByRole('button', { name: 'Explore big' })).toBeTruthy();
  for (const _ of ['asc', 'desc']) {
    fireEvent.click(within(mainTable()).getByRole('button', { name: /^Sort by Cost/ }));
    expect(lastRow().className).toBe('report-result-other');
  }
  fireEvent.click(within(mainTable()).getByRole('button', { name: 'Sort by Model' }));
  expect(within(lastRow()).getByText('Other (37 groups)')).toBeTruthy();
  // The chart names it the same way instead of "(other)".
  expect(screen.getByRole('img', { name: /Cost by Model/ }).textContent).toContain('Other (37 groups)');
  expect(document.body.textContent).not.toContain('(other)');
  expect(drill).not.toHaveBeenCalled();
});

it('uses the section cap for a section Other row', async () => {
  routes = () => ({ exports: [], formats: [] });
  const result = base();
  result.sections = [
    {
      id: 'executive_users',
      title: 'Top users',
      columns: [
        { key: 'user', label: 'User', unit: '' },
        { key: 'requests', label: 'Requests', unit: 'count' },
      ],
      rows: [
        { dimensions: { user: '(other)' }, values: { requests: 50 }, other: true },
        { dimensions: { user: 'ann' }, values: { requests: 10 } },
      ],
      notes: [],
      top_n: { n: 1, metric: 'requests', groups: 6, other_groups: 5 },
    },
  ];
  render(<ReportResultView result={result} runID="r" />);
  await flush();
  const table = screen.getByRole('table', { name: 'Top users' });
  expect(within(table.closest('section')!).getByText('Top 1 by Requests; 5 smaller groups combined into Other')).toBeTruthy();
  fireEvent.click(within(table).getByRole('button', { name: 'Sort by Requests' }));
  expect(within(within(table).getAllByRole('row').at(-1)!).getByText('Other (5 groups)')).toBeTruthy();
});

const file = (over: Partial<ReportExport>): ReportExport => ({
  id: 'e1',
  run_id: 'r',
  format: 'csv',
  status: 'queued',
  size: 0,
  file_name: 'report-r.csv',
  created_at: '2026-11-24T13:00:00Z',
  expires_at: '2026-12-24T13:00:00Z',
  error: '',
  ...over,
});
const downloads = () => screen.getByRole('region', { name: 'Downloads' });

it('creates a file, checks on it every 2 s and then offers the download', async () => {
  // The year is shown only when it is not this one, so the day is fixed.
  vi.useFakeTimers({ now: new Date('2026-11-24T12:00:00Z') });
  let state: ReportExport[] = [];
  routes = (path) => (path.endsWith('/exports') ? { exports: state, formats: ['pdf', 'xlsx', 'csv', 'json'] } : undefined);
  post.mockImplementation(() => {
    state = [file({ status: 'queued' })];
    return Promise.resolve({ export: state[0] });
  });
  const view = render(<ReportResultView result={base()} runID="r" />);
  await flush();
  expect(within(downloads()).getByText(/Data through/)).toBeTruthy();
  expect(within(downloads()).getByText(/Choose a format/)).toBeTruthy();
  fireEvent.click(within(downloads()).getByRole('button', { name: /^CSV/ }));
  await flush();
  expect(post).toHaveBeenCalledWith('/api/v1/reports/runs/r/exports', { format: 'csv' });
  expect(within(downloads()).getByRole('status').textContent).toBe('Preparing…');
  expect((within(downloads()).getByRole('button', { name: /^CSV/ }) as HTMLButtonElement).disabled).toBe(true);
  const lists = () => get.mock.calls.filter(([path]) => path.endsWith('/exports')).length;
  expect(lists()).toBe(1);
  state = [file({ status: 'running' })];
  await act(async () => {
    await vi.advanceTimersByTimeAsync(2000);
  });
  expect(lists()).toBe(2);
  expect(within(downloads()).getByText('Preparing…')).toBeTruthy();
  state = [file({ status: 'complete', size: 1234 })];
  await act(async () => {
    await vi.advanceTimersByTimeAsync(2000);
  });
  expect(lists()).toBe(3);
  const link = within(downloads()).getByRole('link', { name: 'Download CSV' });
  expect(link.getAttribute('href')).toBe('/api/v1/reports/runs/r/exports/e1/download');
  expect(within(downloads()).getByText('1.2 KB · Available until Dec 24')).toBeTruthy();
  // Done: no more checking.
  await act(async () => {
    await vi.advanceTimersByTimeAsync(10_000);
  });
  expect(lists()).toBe(3);
  view.unmount();
});

it('stops checking on a file when the page is left', async () => {
  vi.useFakeTimers();
  routes = (path) => (path.endsWith('/exports') ? { exports: [file({ status: 'running' })], formats: ['csv'] } : undefined);
  const view = render(<ReportResultView result={base()} runID="r" />);
  await flush();
  await act(async () => {
    await vi.advanceTimersByTimeAsync(2000);
  });
  const before = get.mock.calls.length;
  expect(before).toBe(2);
  view.unmount();
  await vi.advanceTimersByTimeAsync(10_000);
  expect(get.mock.calls.length).toBe(before);
});

it('reuses an existing file instead of listing it twice, and keeps earlier files listed', async () => {
  const existing = file({ id: 'x1', format: 'xlsx', status: 'complete', size: 2_400_000, file_name: 'report-r.xlsx' });
  const older = file({
    id: 'x0',
    format: 'json',
    status: 'complete',
    size: 820,
    file_name: 'report-r.json',
    created_at: '2026-11-20T10:00:00Z',
  });
  routes = (path) => (path.endsWith('/exports') ? { exports: [older, existing], formats: ['xlsx', 'csv', 'json'] } : undefined);
  post.mockResolvedValue({ export: existing });
  render(<ReportResultView result={base()} runID="r" />);
  await flush();
  // Only the formats this server offers.
  expect(within(downloads()).queryByRole('button', { name: /^PDF/ })).toBeNull();
  fireEvent.click(within(downloads()).getByRole('button', { name: /^Excel/ }));
  await flush();
  expect(post).toHaveBeenCalledWith('/api/v1/reports/runs/r/exports', { format: 'xlsx' });
  const items = within(within(downloads()).getByRole('list', { name: 'Your files' })).getAllByRole('listitem');
  expect(items).toHaveLength(2);
  expect(items[0]!.textContent).toContain('report-r.xlsx');
  expect(items[0]!.textContent).toContain('2.4 MB');
  expect(items[1]!.textContent).toContain('820 bytes');
  expect(within(downloads()).getByRole('link', { name: 'Download JSON' }).getAttribute('href')).toBe(
    '/api/v1/reports/runs/r/exports/x0/download',
  );
});

it('shows why a file failed and creates it again on Try again', async () => {
  const failed = file({ id: 'f1', status: 'failed', error: 'The file is larger than the storage limit.' });
  routes = (path) => (path.endsWith('/exports') ? { exports: [failed], formats: ['csv'] } : undefined);
  post.mockResolvedValue({ export: file({ id: 'f2', status: 'queued', created_at: '2026-11-24T14:00:00Z' }) });
  render(<ReportResultView result={base()} runID="r" />);
  await flush();
  expect(within(downloads()).getByText('The file is larger than the storage limit.')).toBeTruthy();
  fireEvent.click(within(downloads()).getByRole('button', { name: 'Try again' }));
  await flush();
  expect(post).toHaveBeenCalledWith('/api/v1/reports/runs/r/exports', { format: 'csv' });
  // The new attempt replaces the failed one in the list.
  expect(within(downloads()).getByText('Preparing…')).toBeTruthy();
  expect(within(downloads()).queryByText('The file is larger than the storage limit.')).toBeNull();
});

it('explains a refused create and offers Try again', async () => {
  routes = (path) => (path.endsWith('/exports') ? { exports: [], formats: ['csv'] } : undefined);
  post.mockRejectedValueOnce(apiError(500, 'internal')).mockResolvedValueOnce({ export: file({ status: 'queued' }) });
  render(<ReportResultView result={base()} runID="r" />);
  await flush();
  fireEvent.click(within(downloads()).getByRole('button', { name: /^CSV/ }));
  await flush();
  const alert = within(downloads()).getByRole('alert');
  expect(alert.textContent).toContain('CSV: Something went wrong. Try again.');
  fireEvent.click(within(alert).getByRole('button', { name: 'Try again' }));
  await flush();
  expect(post).toHaveBeenCalledTimes(2);
  expect(within(downloads()).getByText('Preparing…')).toBeTruthy();
});

it('falls back to direct downloads on an older server', async () => {
  routes = () => undefined; // every new path answers 404
  render(<ReportResultView result={base()} runID="run/a b" />);
  await flush();
  for (const [format, name] of [
    ['pdf', 'PDF'],
    ['xlsx', 'Excel'],
    ['csv', 'CSV'],
    ['json', 'JSON'],
  ] as const) {
    expect(
      within(downloads())
        .getByRole('link', { name: new RegExp(`^${name}`) })
        .getAttribute('href'),
    ).toBe(`/api/v1/reports/runs/run%2Fa%20b/download?format=${format}`);
  }
  expect(within(downloads()).getByText(/Data through/)).toBeTruthy();
});

it('switches to direct downloads when creating a file is not supported', async () => {
  session.fips = true;
  routes = (path) => (path.endsWith('/exports') ? { exports: [], formats: ['pdf', 'xlsx', 'csv', 'json'] } : undefined);
  post.mockRejectedValue(apiError(404, 'not_found'));
  render(<ReportResultView result={base()} runID="r" />);
  await flush();
  expect(within(downloads()).queryByRole('button', { name: /^PDF/ })).toBeNull();
  fireEvent.click(within(downloads()).getByRole('button', { name: /^CSV/ }));
  await flush();
  expect(within(downloads()).getByRole('link', { name: /^CSV/ }).getAttribute('href')).toBe(
    '/api/v1/reports/runs/r/download?format=csv',
  );
  expect(within(downloads()).queryByRole('link', { name: /^PDF/ })).toBeNull();
});

it('keeps downloads, Other rows and paged tables usable at 390 px', () => {
  const mobile = resultCSS.slice(resultCSS.indexOf('@media (max-width: 600px)'));
  expect(mobile).toMatch(/\.report-result-export\[open\] > \.report-result-export-panel\s*\{[^}]*position:\s*static/);
  expect(mobile).toMatch(/\.report-result-export\[open\] > \.report-result-export-panel\s*\{[^}]*width:\s*100%/);
  expect(resultCSS).toMatch(/\.report-downloads-formats button,[^{]*\{[^}]*min-height:\s*44px/);
  expect(resultCSS).toMatch(/\.report-downloads-ready a,[^{]*\{[^}]*min-height:\s*44px/);
  expect(resultCSS).toMatch(/\.report-downloads-name\s*\{[^}]*overflow-wrap:\s*anywhere/);
  expect(resultCSS).toMatch(/\.report-result-problem p\s*\{[^}]*overflow-wrap:\s*anywhere/);
  expect(resultCSS).toMatch(/\.report-result-other-label\s*\{[^}]*font-style:\s*italic/);
  expect(resultCSS).toMatch(/\.report-result-other td\s*\{[^}]*color:\s*var\(--janus-color-text-secondary\)/);
  expect(resultCSS).toMatch(/\[data-loading\] table\s*\{[^}]*opacity/);
});
