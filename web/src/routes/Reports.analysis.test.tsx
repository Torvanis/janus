import { beforeEach, afterEach, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { readFileSync } from 'node:fs';
import { useState } from 'react';
import { api, ApiError } from '../lib/api';
import type { ReportDefinition } from '../lib/reports';
import Reports from './Reports';
import { CompareControls, comparePatch } from '../components/reports/CompareControls';
import { initialParameterValues, ParameterControls, parameterValuesProblem } from '../components/reports/ParameterPrompt';
import { changeMark, compareBase, compareProblem } from '../lib/reportCompare';

vi.mock('../lib/api', async (original) => ({
  ...(await original<typeof import('../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), del: vi.fn() },
}));
vi.mock('../app/session', () => ({
  useLocalOnly: () => false,
  useFIPSEdition: () => false,
  useMe: () => ({ id: 'me', role: 'user', timezone: 'UTC', teams: [{ id: 't1', name: 'Engineering', my_role: 'leader' }] }),
}));
vi.mock('./ReportResultView', () => ({ ReportResultView: () => <div>Completed result</div> }));

const definition: ReportDefinition = {
  version: 1,
  name: 'Team spend',
  template: 'usage',
  scope: 'team',
  team_id: 't1',
  period: 'last_30_days',
  start: '',
  end: '',
  timezone: 'UTC',
  compare: false,
  group_mode: 'historical',
  dimensions: ['model'],
  metrics: ['requests'],
  filters: {},
  sections: [],
  scenario_discount_percent: 0,
};
const catalog = {
  version: 1,
  templates: [definition],
  dimensions: [{ id: 'model', label: 'Model' }],
  metrics: [{ id: 'requests', label: 'Requests' }],
};
const mock = vi.mocked(api);
function mount(entry = '/reports') {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <Reports />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}
let saved: unknown[] = [];
beforeEach(() => {
  vi.resetAllMocks();
  saved = [];
  mock.get.mockImplementation(async (path: string) => {
    if (path.endsWith('/catalog')) return catalog as never;
    if (path.split('?')[0]!.endsWith('/options'))
      return { dimensions: { model: [{ id: 'm1', label: 'Model One' }], team: [] } } as never;
    if (path.split('?')[0]!.endsWith('/estimate')) return { estimate: { known: false }, admitted: true } as never;
    if (path === '/api/v1/reports') return { reports: saved } as never;
    const run = /\/runs\/([^/?]+)$/.exec(path);
    if (run)
      return { run: { id: run[1], definition, status: 'queued', created_at: '2026-09-01T10:00:00Z', attempts: 0 } } as never;
    return { reports: [], runs: [], schedules: [], budgets: [] } as never;
  });
});
afterEach(cleanup);

it('asks for a saved report’s parameters before queueing and sends the answers', async () => {
  saved = [
    {
      id: 'rep-1',
      owner_user_id: 'me',
      shared: true,
      revision: 1,
      definition: { ...definition, parameters: ['team', 'model', 'period'], filters: { model: ['m1'] } },
    },
  ];
  mock.post.mockResolvedValue({
    run: { id: 'run-1', definition, status: 'queued', created_at: '2026-09-01T10:00:00Z' },
  } as never);
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Run Team spend now' }));
  const dialog = await screen.findByRole('dialog', { name: 'Run Team spend' });
  // Starting answers are the saved values; nothing is queued yet.
  expect(mock.post).not.toHaveBeenCalled();
  expect((within(dialog).getByRole('combobox', { name: 'Team' }) as HTMLSelectElement).value).toBe('t1');
  await user.selectOptions(within(dialog).getByRole('combobox', { name: 'Period' }), 'previous_month');
  await user.click(within(dialog).getByRole('button', { name: 'Run report' }));
  await waitFor(() => expect(mock.post).toHaveBeenCalled());
  const [path, body] = mock.post.mock.calls[0]!;
  expect(path).toBe('/api/v1/reports/runs');
  expect(body).toMatchObject({ report_id: 'rep-1', parameters: { team_id: 't1', models: ['m1'], period: 'previous_month' } });
  // The run opens in the reader.
  expect(await screen.findByRole('region', { name: 'Current run' })).toBeTruthy();
});

it('keeps the parameter form open with the server’s reason when an answer is refused', async () => {
  saved = [{ id: 'rep-2', owner_user_id: 'me', shared: false, revision: 1, definition: { ...definition, parameters: ['team'] } }];
  mock.post.mockRejectedValue(new ApiError(403, { message: 'Report scope denied', code: 'forbidden', type: 'invalid_request' }));
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Run Team spend now' }));
  const dialog = await screen.findByRole('dialog', { name: 'Run Team spend' });
  await user.click(within(dialog).getByRole('button', { name: 'Run report' }));
  expect(await within(dialog).findByRole('alert')).toBeTruthy();
  expect(screen.getByRole('dialog', { name: 'Run Team spend' })).toBeTruthy();
});

it('runs a saved report without parameters at once, as before', async () => {
  saved = [{ id: 'rep-3', owner_user_id: 'me', shared: false, revision: 1, definition }];
  mock.post.mockResolvedValue({
    run: { id: 'run-3', definition, status: 'queued', created_at: '2026-09-01T10:00:00Z' },
  } as never);
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Run Team spend now' }));
  await waitFor(() => expect(mock.post).toHaveBeenCalled());
  expect(mock.post.mock.calls[0]![1]).not.toHaveProperty('parameters');
  expect(screen.queryByRole('dialog')).toBeNull();
});

function Harness({ initial }: { initial: Partial<ReportDefinition> }) {
  const [d, setD] = useState<ReportDefinition>({ ...definition, ...initial });
  return (
    <>
      <CompareControls value={d} onChange={(p) => setD((x) => ({ ...x, ...p }))} />
      <ParameterControls value={d} onChange={(p) => setD((x) => ({ ...x, ...p }))} />
      <output data-testid="out">{JSON.stringify(d)}</output>
    </>
  );
}
const out = () => JSON.parse(screen.getByTestId('out').textContent!) as ReportDefinition;

it('sets the comparison baseline, custom dates and the highlight threshold', async () => {
  const user = userEvent.setup();
  render(<Harness initial={{ period: 'custom', start: '2026-03-01T00:00:00Z', end: '2026-03-08T00:00:00Z' }} />);
  expect(screen.queryByRole('combobox', { name: 'Compare with' })).toBeNull();
  await user.click(screen.getByRole('checkbox', { name: 'Compare with another period' }));
  expect(out().compare).toBe(true);
  await user.selectOptions(screen.getByRole('combobox', { name: 'Compare with' }), 'same_period_last_year');
  expect(out().compare_to).toBe('same_period_last_year');
  expect(screen.getByText(/February 29 is compared with February 28/)).toBeTruthy();
  await user.selectOptions(screen.getByRole('combobox', { name: 'Compare with' }), 'custom');
  // Custom starts as the 7 days before the report.
  expect(out().compare_start).toBe('2026-02-22T00:00:00Z');
  expect(out().compare_end).toBe('2026-03-01T00:00:00Z');
  await user.clear(screen.getByLabelText('Compare from'));
  await user.type(screen.getByLabelText('Compare from'), '2026-02-01');
  expect(out().compare_start).toBe('2026-02-01T00:00:00Z');
  await user.type(screen.getByRole('spinbutton', { name: 'Mark changes of at least (%)' }), '15');
  expect(out().compare_highlight_percent).toBe(15);
  // Turning comparison off clears the baseline so the server never sees a stray custom range.
  await user.click(screen.getByRole('checkbox', { name: 'Compare with another period' }));
  expect(out()).toMatchObject({ compare: false, compare_to: '', compare_start: '', compare_end: '' });
});

it('offers the team question only for team reports', async () => {
  const user = userEvent.setup();
  render(<Harness initial={{ scope: 'self', team_id: '' }} />);
  expect((screen.getByRole('checkbox', { name: /The team/ }) as HTMLInputElement).disabled).toBe(true);
  await user.click(screen.getByRole('checkbox', { name: 'The period' }));
  await user.click(screen.getByRole('checkbox', { name: 'The models' }));
  expect(out().parameters).toEqual(['period', 'model']);
  cleanup();
  render(<Harness initial={{}} />);
  await user.click(screen.getByRole('checkbox', { name: 'The team' }));
  expect(out().parameters).toEqual(['team']);
});

it('checks comparison and parameter answers before sending', () => {
  expect(
    compareProblem({
      compare: true,
      compare_to: 'custom',
      compare_start: '2026-02-02T00:00:00Z',
      compare_end: '2026-02-01T00:00:00Z',
    }),
  ).toMatch(/start on or before/);
  expect(
    compareProblem({
      compare: true,
      compare_to: 'custom',
      compare_start: '2024-01-01T00:00:00Z',
      compare_end: '2025-06-01T00:00:00Z',
    }),
  ).toMatch(/366 days/);
  expect(compareProblem({ compare: true, compare_highlight_percent: -1 })).toMatch(/between 0/);
  expect(compareProblem({ compare: false, compare_to: 'custom' })).toBe('');
  expect(comparePatch('previous_period', { ...definition, compare: true })).toEqual({
    compare_to: '',
    compare_start: '',
    compare_end: '',
  });
  expect(changeMark(0.1, 10)).toBe('up');
  expect(changeMark(-0.1, 10)).toBe('down');
  expect(changeMark(0.099, 10)).toBeNull();
  expect(changeMark(0.5, 0)).toBeNull();
  expect(compareBase('cost_usd_change_ratio')).toEqual({ metric: 'cost_usd', suffix: '_change_ratio' });
  expect(compareBase('tokens_in_previous', ['tokens_in'])).toEqual({ metric: 'tokens_in', suffix: '_previous' });
  expect(compareBase('model', ['requests'])).toBeNull();
  const d: ReportDefinition = { ...definition, parameters: ['team', 'model', 'period'], filters: { model: ['m1'] } };
  expect(initialParameterValues(d)).toEqual({ team_id: 't1', models: ['m1'], period: 'last_30_days' });
  expect(parameterValuesProblem(d, { team_id: 't1', models: [], period: 'today' })).toMatch(/model/);
  expect(parameterValuesProblem(d, { team_id: 't1', models: ['x'], period: 'custom' })).toMatch(/start date/);
  expect(parameterValuesProblem(d, { team_id: 't1', models: ['x'], period: 'today' })).toBe('');
});

it('keeps comparison and question controls inside a 390 px phone', () => {
  const css = readFileSync('src/components/reports/builder.css', 'utf8');
  expect(css).toMatch(/\.report-compare-body \{[^}]*minmax\(min\(100%, 14rem\), 1fr\)/);
  expect(css).toMatch(/\.report-parameters label,\s*\.report-compare > label \{[^}]*min-height: 44px;/);
  expect(css).not.toMatch(/(?<!max-)width:\s*\d{3,}px/);
  // The threshold box fits its number and shows a % after it, not a full-width field.
  expect(css).toMatch(/\.report-compare-threshold-input > \.input \{[^}]*width: 7rem/);
  expect(css).toMatch(/\.report-compare-body \.report-date-range-inputs \{[^}]*max-width: 30rem/);
});
