import { beforeEach, afterEach, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, fireEvent } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { readFileSync } from 'node:fs';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api, ApiError } from '../lib/api';
import Reports from './Reports';
vi.mock('../lib/api', async (original) => ({
  ...(await original<typeof import('../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), del: vi.fn() },
}));
let localOnly = false;
let role = 'user';
vi.mock('../app/session', () => ({
  useLocalOnly: () => localOnly,
  useFIPSEdition: () => false,
  useMe: () => ({
    id: 'me',
    role,
    timezone: 'UTC',
    teams: [
      { id: 't1', name: 'Engineering', my_role: 'leader' },
      { id: 't2', name: 'Other', my_role: 'member' },
    ],
  }),
}));
vi.mock('./ReportResultView', () => ({
  ReportResultView: ({
    rowActions,
    onRunAgain,
  }: {
    rowActions?: import('../components/reports/DrillActions').RowActions;
    onRunAgain?: () => void;
  }) => {
    const target = { table: 'main', dimension: 'model', value: 'm1', label: 'Model One' };
    return (
      <div>
        Completed result<button onClick={() => rowActions?.onOpenBuilder?.('model', 'm1')}>Explore model</button>
        {rowActions?.canDrill && <button onClick={() => rowActions.onDrill(target, 'user')}>Drill by user</button>}
        {rowActions?.requestLink && <a href={rowActions.requestLink(target).href}>See requests</a>}
        {/* The real view offers Run again once a result was removed after its keep period. */}
        {onRunAgain && <button onClick={onRunAgain}>Run again</button>}
      </div>
    );
  },
}));
const definition = {
  version: 1,
  name: 'Usage overview',
  template: 'usage',
  scope: 'self',
  team_id: '',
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
  metrics: [
    { id: 'requests', label: 'Requests' },
    { id: 'cost_nanousd', label: 'Spend', unit: 'nanousd' },
  ],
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
  return client;
}
beforeEach(() => {
  localOnly = false;
  role = 'user';
  vi.resetAllMocks();
  mock.get.mockImplementation(async (path) => {
    if (path.endsWith('/catalog')) return catalog as never;
    if (path.split('?')[0]!.endsWith('/options')) return { dimensions: { model: [{ id: 'm1', label: 'Model One' }] } } as never;
    return { reports: [], runs: [], schedules: [], budgets: [] } as never;
  });
});
afterEach(cleanup);
it('opens a durable report in a dedicated reader and returns to the library', async () => {
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) =>
    path.endsWith('/runs/reader')
      ? ({ run: { id: 'reader', definition, status: 'complete', created_at: '2026-09-01T10:00:00Z', result: {} } } as never)
      : get(path),
  );
  const user = userEvent.setup();
  mount('/reports?run=reader');
  await screen.findByText('Completed result');
  expect(screen.queryByRole('navigation', { name: 'Report workspace' })).toBeNull();
  expect(screen.queryByRole('heading', { name: 'Templates' })).toBeNull();
  await user.click(screen.getByRole('button', { name: 'Back to reports' }));
  expect(await screen.findByRole('heading', { name: 'Saved reports' })).toBeTruthy();
  expect(screen.queryByText('Completed result')).toBeNull();
});
it('opens readable run actions with compact metadata and no duplicate result title', async () => {
  const get = mock.get.getMockImplementation()!;
  const reportRun = {
    id: 'opaque-id',
    definition,
    status: 'complete',
    created_at: '2026-09-01T10:00:00Z',
    expires_at: '2026-10-01T10:00:00Z',
    result: {},
  };
  mock.get.mockImplementation(async (path) =>
    path.split('?')[0]!.endsWith('/runs')
      ? ({ runs: [reportRun] } as never)
      : path.endsWith('/runs/opaque-id')
        ? ({ run: reportRun } as never)
        : get(path),
  );
  const user = userEvent.setup();
  mount();
  await user.click(screen.getByRole('button', { name: 'Runs' }));
  const open = await screen.findByRole('button', { name: /^Open report: Usage overview/ });
  expect(open.textContent).toBe('Open report');
  expect(screen.queryByText(/opaque-id/)).toBeNull();
  await user.click(open);
  await screen.findByText('Completed result');
  expect(screen.getByRole('status').textContent).toContain('Ready');
  expect(screen.queryByRole('heading', { name: 'Usage overview' })).toBeNull();
  const metadata = screen.getByText('Run information').closest('details');
  expect(metadata?.open).toBe(false);
  await user.click(screen.getByText('Run information'));
  expect(screen.getByText(/Result expires/)).toBeTruthy();
  await user.click(screen.getByRole('button', { name: 'Open run definition' }));
  expect(screen.getByRole('button', { name: 'Generate report' })).toBeTruthy();
  expect(screen.queryByText('Completed result')).toBeNull();
});
it('starts scheduling from an owned saved report with a readable team scope', async () => {
  const get = mock.get.getMockImplementation()!;
  const owned = {
    id: 'saved',
    owner_user_id: 'me',
    definition: { ...definition, scope: 'team', team_id: 't1' },
    revision: 1,
    shared: false,
  };
  mock.get.mockImplementation(async (path) =>
    path === '/api/v1/reports'
      ? ({
          reports: [
            owned,
            {
              ...owned,
              id: 'shared',
              owner_user_id: 'another',
              definition: { ...definition, name: 'Shared overview' },
              shared: true,
            },
          ],
        } as never)
      : get(path),
  );
  mock.post.mockResolvedValue({ schedule: { id: 'new' } });
  const user = userEvent.setup();
  mount();
  expect(await screen.findByText(/Engineering · last 30 days/)).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Schedule Shared overview' })).toBeNull();
  await user.click(screen.getByRole('button', { name: 'Schedule Usage overview' }));
  expect(((await screen.findByRole('combobox', { name: 'Saved report' })) as HTMLSelectElement).value).toBe('saved');
  await user.click(screen.getByRole('button', { name: 'Create schedule' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith(
      '/api/v1/reports/schedules',
      expect.objectContaining({ report_id: 'saved', enabled: true }),
    ),
  );
});
it('validates setup live and enables Generate only when the draft is valid', async () => {
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.clear(screen.getByRole('textbox', { name: 'Report name' }));
  expect(screen.getByRole('alert').textContent).toContain('Enter a report name.');
  expect((screen.getByRole('button', { name: 'Generate report' }) as HTMLButtonElement).disabled).toBe(true);
  await user.type(screen.getByRole('textbox', { name: 'Report name' }), 'My report');
  expect(screen.queryByRole('alert')).toBeNull();
  await user.selectOptions(screen.getByRole('combobox', { name: 'Scope' }), 'team');
  expect(screen.getByRole('alert').textContent).toContain('Choose a team you lead.');
  await user.selectOptions(screen.getByRole('combobox', { name: 'Team' }), 't1');
  await user.selectOptions(screen.getByRole('combobox', { name: 'Period' }), 'custom');
  fireEvent.change(screen.getByLabelText('From'), { target: { value: '2026-09-03' } });
  fireEvent.change(screen.getByLabelText('To'), { target: { value: '2026-09-01' } });
  expect(screen.getByRole('alert').textContent).toContain('Choose a start date on or before the end date.');
  fireEvent.change(screen.getByLabelText('To'), { target: { value: '2026-09-03' } });
  expect((screen.getByRole('button', { name: 'Generate report' }) as HTMLButtonElement).disabled).toBe(false);
  expect(mock.post).not.toHaveBeenCalled();
});
it('explains executive and reliability templates as decisions rather than raw dimensions', async () => {
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) =>
    path.endsWith('/catalog')
      ? ({
          ...catalog,
          templates: [
            { ...definition, name: 'Executive overview', template: 'executive' },
            { ...definition, name: 'Reliability', template: 'reliability' },
          ],
        } as never)
      : get(path),
  );
  mount();
  expect(await screen.findByText('What changed in activity, adoption, and service health?')).toBeTruthy();
  expect(screen.getByText('Where are errors and slow responses affecting the experience?')).toBeTruthy();
});
it('loads a saved reports latest outcome on a fresh Library visit', async () => {
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) =>
    path === '/api/v1/reports'
      ? ({ reports: [{ id: 'saved', owner_user_id: 'me', definition, revision: 1, shared: false }] } as never)
      : path.split('?')[0]!.endsWith('/runs')
        ? ({
            runs: [
              { id: 'old', report_id: 'saved', definition, status: 'failed', created_at: '2026-09-01T00:00:00Z' },
              { id: 'new', report_id: 'saved', definition, status: 'complete', created_at: '2026-09-02T00:00:00Z' },
            ],
          } as never)
        : get(path),
  );
  const user = userEvent.setup();
  mount();
  await screen.findByRole('button', { name: 'Edit Usage overview' });
  expect(await screen.findByText(/Last report:/)).toBeTruthy();
  await user.click(screen.getByRole('button', { name: 'Runs' }));
  await screen.findAllByRole('button', { name: /^Open report:/ });
  await user.click(screen.getByRole('button', { name: 'Library' }));
  expect(screen.getByText(/Last report: Ready/)).toBeTruthy();
});
it('guides template setup with a title preview and optional customization below Generate', async () => {
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  expect(screen.getByRole('heading', { name: 'Usage overview' })).toBeTruthy();
  const generate = screen.getByRole('button', { name: 'Generate report' });
  const customize = screen.getByText('Customize report');
  expect(customize.closest('details')?.open).toBe(false);
  expect(generate.compareDocumentPosition(customize) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  await user.click(customize);
  expect(screen.getByRole('group', { name: 'Metrics' })).toBeTruthy();
  expect(screen.getByRole('group', { name: 'Group rows by' })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Remove grouping Model' })).toBeTruthy();
});
it('prioritizes saved reports and describes the question a template answers', async () => {
  const user = userEvent.setup();
  mount();
  expect(await screen.findByText('How is usage changing, and which models are driving it?')).toBeTruthy();
  expect(
    screen
      .getByRole('heading', { name: 'Saved reports' })
      .compareDocumentPosition(screen.getByRole('heading', { name: 'Templates' })) & Node.DOCUMENT_POSITION_FOLLOWING,
  ).toBeTruthy();
  await user.click(screen.getByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  expect(await screen.findByRole('combobox', { name: 'Filter Model' })).toBeTruthy();
});

it('searches a truncated filter list server-side and keeps found values selectable', async () => {
  const user = userEvent.setup();
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) => {
    if (path.includes('/options?') && path.includes('q=late')) {
      return { dimensions: { model: [{ id: 'm-late', label: 'Late Model' }] } } as never;
    }
    if (path.split('?')[0]!.endsWith('/options')) {
      return { dimensions: { model: [{ id: 'm1', label: 'Model One' }] }, truncated: { model: true } } as never;
    }
    return get(path);
  });
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  await user.type(await screen.findByRole('combobox', { name: 'Filter Model' }), 'late');
  await waitFor(() => expect(mock.get).toHaveBeenCalledWith('/api/v1/reports/options?scope=self&dim=model&q=late&limit=50'));
  await user.click(await screen.findByRole('option', { name: 'Late Model' }));
  expect(screen.getByRole('button', { name: 'Remove Late Model' })).toBeTruthy();
});

it('omits cleared filters including the final deleted value from save and run payloads', async () => {
  const user = userEvent.setup();
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) =>
    path.endsWith('/catalog')
      ? ({
          ...catalog,
          templates: [{ ...definition, filters: { model: ['deleted'], retained: ['keep'], empty: [] } }],
        } as never)
      : path.endsWith('/runs/clear-run')
        ? ({ run: { id: 'clear-run', definition, status: 'complete' } } as never)
        : get(path),
  );
  mock.post.mockImplementation(async (path) =>
    path.split('?')[0]!.endsWith('/runs')
      ? ({ run: { id: 'clear-run', definition, status: 'complete' } } as never)
      : ({ report: { id: 'saved', owner_user_id: 'me', definition, revision: 1, shared: false } } as never),
  );
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  await user.click(await screen.findByRole('combobox', { name: 'Filter Model' }));
  await user.click(await screen.findByRole('option', { name: 'Model One' }));
  await user.click(screen.getByRole('button', { name: 'Remove Model One' }));
  await user.click(screen.getByRole('button', { name: 'Remove deleted' }));
  expect(screen.queryByRole('button', { name: /^Remove (Model One|deleted)$/ })).toBeNull();
  await user.click(screen.getByRole('button', { name: 'Save report' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith(
      '/api/v1/reports',
      expect.objectContaining({
        definition: expect.objectContaining({ filters: { retained: ['keep'] } }),
      }),
    ),
  );
  await user.click(screen.getByRole('button', { name: 'Generate report' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith(
      '/api/v1/reports/runs',
      expect.objectContaining({
        definition: expect.objectContaining({ filters: { retained: ['keep'] } }),
      }),
    ),
  );
});

it('shows only grouped, active or explicitly added filters without changing the draft on refetch', async () => {
  const user = userEvent.setup();
  const get = mock.get.getMockImplementation()!;
  const dimensions = [
    ...catalog.dimensions,
    ...Array.from({ length: 19 }, (_, i) => ({ id: `extra_${i}`, label: `Extra ${i}` })),
  ];
  const filtered = { ...definition, filters: { retired: ['deleted'] } };
  mock.get.mockImplementation(async (path) =>
    path.endsWith('/catalog') ? ({ ...catalog, dimensions, templates: [filtered] } as never) : get(path),
  );
  mock.post.mockResolvedValue({ report: { id: 'saved', owner_user_id: 'me', definition: filtered, revision: 1, shared: false } });
  const client = mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  await screen.findByRole('combobox', { name: 'Filter Model' });
  expect(screen.getAllByRole('combobox', { name: /^Filter / })).toHaveLength(2);
  await user.selectOptions(screen.getByRole('combobox', { name: 'Add filter' }), 'extra_18');
  expect(screen.getByRole('combobox', { name: 'Filter Extra 18' })).toBeTruthy();
  await user.click(screen.getByRole('combobox', { name: 'Filter Model' }));
  await user.click(await screen.findByRole('option', { name: 'Model One' }));
  // Grouping by Extra 0 replaces Model as the only grouping.
  await user.click(screen.getByRole('button', { name: 'Remove grouping Model' }));
  await user.selectOptions(screen.getByRole('combobox', { name: 'Add grouping' }), 'extra_0');
  await client.invalidateQueries({ queryKey: ['reports', 'options'] });
  expect(screen.getByRole('button', { name: 'Remove Model One' })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Remove deleted' })).toBeTruthy();
  await user.click(screen.getByRole('button', { name: 'Remove filter Extra 18' }));
  expect(screen.queryByRole('combobox', { name: 'Filter Extra 18' })).toBeNull();
  await user.click(screen.getByRole('button', { name: 'Save report' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith(
      '/api/v1/reports',
      expect.objectContaining({
        definition: { ...filtered, dimensions: ['extra_0'], filters: { retired: ['deleted'], model: ['m1'] } },
      }),
    ),
  );
});

it('gives builder controls exact accessible names without option text or hints', async () => {
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  expect(screen.getByRole('combobox', { name: 'Scope' })).toBeTruthy();
  expect(screen.getByRole('combobox', { name: 'Period' })).toBeTruthy();
  expect(screen.getByRole('checkbox', { name: 'Requests' })).toBeTruthy();
  expect(screen.getByRole('spinbutton', { name: 'Hypothetical discount (%)' })).toBeTruthy();
  expect(await screen.findByRole('combobox', { name: 'Filter Model' })).toBeTruthy();
});

it('drills into a result without widening its scope or changing the period', async () => {
  const get = mock.get.getMockImplementation()!;
  const frozen = { ...definition, period: 'custom', start: '2026-01-01T00:00:00Z', end: '2026-02-01T00:00:00Z' };
  mock.get.mockImplementation(async (path) =>
    path === '/api/v1/reports/runs/drill'
      ? ({ run: { id: 'drill', status: 'complete', definition: frozen, result: { definition: frozen } } } as never)
      : get(path),
  );
  const user = userEvent.setup();
  mount('/reports?run=drill');
  await user.click(await screen.findByRole('button', { name: 'Explore model' }));
  await user.click(screen.getByText('Customize report'));
  await screen.findByLabelText('Filter Model');
  mock.post.mockResolvedValue({ report: { id: 'new', owner_user_id: 'me', definition: frozen, revision: 1, shared: false } });
  await user.click(screen.getByRole('button', { name: 'Save report' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith(
      '/api/v1/reports',
      expect.objectContaining({
        shared: false,
        definition: expect.objectContaining({
          scope: 'self',
          period: 'custom',
          start: frozen.start,
          end: frozen.end,
          filters: { model: ['m1'] },
        }),
      }),
    ),
  );
});
it('removes previously selected cost metrics if the instance becomes local-only', async () => {
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  await user.click(screen.getByRole('checkbox', { name: 'Spend' }));
  expect(screen.getByRole('checkbox', { name: 'Spend' }).getAttribute('aria-checked')).toBe('true');
  localOnly = true;
  await user.click(screen.getByLabelText('Compare with another period'));
  expect(screen.queryByRole('checkbox', { name: 'Spend' })).toBeNull();
  expect(screen.queryByRole('checkbox', { name: /No longer available/ })).toBeNull();
});
it('shows the saved-report load error in the schedules workspace', async () => {
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) => {
    if (path === '/api/v1/reports')
      throw new ApiError(403, {
        message: 'Cannot read saved reports',
        code: 'forbidden',
        type: 'invalid_request',
        reason: 'Scope unavailable',
      });
    return get(path);
  });
  const user = userEvent.setup();
  mount();
  await user.click(screen.getByRole('button', { name: 'Schedules' }));
  await screen.findByText('Scope unavailable');
});

it('loads named filter choices for the selected team and preserves deleted filter values', async () => {
  const user = userEvent.setup();
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) =>
    path.endsWith('/catalog')
      ? ({ ...catalog, templates: [{ ...definition, filters: { model: ['deleted'] } }] } as never)
      : get(path),
  );
  mock.post.mockResolvedValue({ report: { id: 'saved', owner_user_id: 'me', definition, revision: 1, shared: false } });
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  await user.selectOptions(screen.getByLabelText('Scope'), 'team');
  await user.selectOptions(screen.getByLabelText('Team'), 't1');
  expect(screen.queryByRole('option', { name: 'Other' })).toBeNull();
  await waitFor(() => expect(mock.get).toHaveBeenCalledWith('/api/v1/reports/options?scope=team&team_id=t1'));
  await user.click(await screen.findByRole('combobox', { name: 'Filter Model' }));
  await user.click(await screen.findByRole('option', { name: 'Model One' }));
  await user.click(screen.getByLabelText('Compare with another period'));
  await user.selectOptions(screen.getByLabelText('Group membership'), 'current');
  await user.click(screen.getByRole('button', { name: 'Save report' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith(
      '/api/v1/reports',
      expect.objectContaining({
        definition: expect.objectContaining({
          scope: 'team',
          team_id: 't1',
          compare: true,
          group_mode: 'current',
          filters: { model: expect.arrayContaining(['deleted', 'm1']) },
        }),
      }),
    ),
  );
});

it('keeps exact nanodollars when editing a large existing budget', async () => {
  const user = userEvent.setup();
  const get = mock.get.getMockImplementation()!;
  const budget = {
    id: 'b1',
    owner_user_id: 'me',
    name: 'Exact target',
    scope: 'user',
    subject_id: 'me',
    amount_nanousd: 9007199254740001,
    start: '2026-09-01T00:00:00Z',
    end: '2026-10-01T00:00:00Z',
  };
  mock.get.mockImplementation(async (path) => (path.endsWith('/budgets') ? ({ budgets: [budget] } as never) : get(path)));
  mock.put.mockResolvedValue({ budget });
  mount();
  await user.click(screen.getByRole('button', { name: 'Budgets' }));
  await user.click(await screen.findByRole('button', { name: 'Edit budget' }));
  await user.click(screen.getByRole('button', { name: 'Update budget' }));
  await waitFor(() =>
    expect(mock.put).toHaveBeenCalledWith(
      '/api/v1/reports/budgets/b1',
      expect.objectContaining({ amount_nanousd: 9007199254740001 }),
    ),
  );
});

it('lets admins choose named teams outside their memberships', async () => {
  role = 'admin';
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) =>
    path === '/api/v1/admin/teams' ? ({ teams: [{ id: 'elsewhere', name: 'Research' }] } as never) : get(path),
  );
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  await user.selectOptions(screen.getByLabelText('Scope'), 'team');
  await user.selectOptions(screen.getByLabelText('Team'), 'elsewhere');
  expect(screen.getByRole('option', { name: 'Research' })).toBeTruthy();
  expect(screen.getByRole('link', { name: 'Model labels' }).getAttribute('href')).toBe('/reports/classifications');
});
it('surfaces a failed poll even with queued data cached', async () => {
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) => {
    if (path.endsWith('/runs/r1'))
      throw new ApiError(403, {
        message: 'Access denied',
        code: 'forbidden',
        type: 'invalid_request',
        reason: 'Team access was removed',
      });
    return get(path);
  });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(['reports', 'run', 'r1'], {
    run: { id: 'r1', status: 'queued', definition, created_at: new Date().toISOString() },
  });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={['/reports?run=r1']}>
        <Reports />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  await screen.findByText(/Team access was removed/);
  expect(screen.getByRole('button', { name: 'Refresh run details' })).toBeTruthy();
});
it('hides budgets, cost metrics and scenarios in local-only mode', async () => {
  localOnly = true;
  const user = userEvent.setup();
  mount();
  expect(screen.queryByRole('button', { name: 'Budgets' })).toBeNull();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  expect(screen.queryByRole('option', { name: 'Spend' })).toBeNull();
  expect(screen.queryByLabelText(/Hypothetical discount/)).toBeNull();
  expect(mock.get).not.toHaveBeenCalledWith('/api/v1/reports/budgets');
});
it('shows conflict reason, preserves dirty draft on refetch, and never silently overwrites', async () => {
  const user = userEvent.setup();
  const report = { id: 'saved', owner_user_id: 'me', definition, revision: 2, shared: false };
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) => (path === '/api/v1/reports' ? ({ reports: [report] } as never) : get(path)));
  mock.put.mockRejectedValue(
    new ApiError(409, { message: 'Conflict', code: 'conflict', type: 'invalid_request', reason: 'A newer revision exists' }),
  );
  const client = mount();
  await user.click(await screen.findByRole('button', { name: 'Edit Usage overview' }));
  await user.clear(screen.getByLabelText('Report name'));
  await user.type(screen.getByLabelText('Report name'), 'My unsaved draft');
  await client.invalidateQueries({ queryKey: ['reports', 'library'] });
  expect((screen.getByLabelText('Report name') as HTMLInputElement).value).toBe('My unsaved draft');
  await user.click(screen.getByRole('button', { name: 'Update report' }));
  await screen.findByText(/A newer revision exists/);
  expect((screen.getByRole('button', { name: 'Update report' }) as HTMLButtonElement).disabled).toBe(true);
  expect(screen.getByRole('button', { name: 'Reload latest revision' })).toBeTruthy();
});
it('validates reversed dates and unsafe budget amounts without a request', async () => {
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  await user.selectOptions(screen.getByLabelText('Period'), 'custom');
  fireEvent.change(screen.getByLabelText('From'), { target: { value: '2026-09-03' } });
  fireEvent.change(screen.getByLabelText('To'), { target: { value: '2026-09-01' } });
  await user.click(screen.getByRole('button', { name: 'Generate report' }));
  await screen.findByText('Choose a start date on or before the end date.');
  expect(mock.post).not.toHaveBeenCalled();
  await user.click(screen.getByRole('button', { name: 'Budgets' }));
  await user.type(screen.getByLabelText('Budget name'), 'Target');
  await user.type(screen.getByLabelText('Amount (USD)'), '9007199.254740992');
  await user.click(screen.getByRole('button', { name: 'Create budget' }));
  await screen.findByText(/safely supported budget limit/);
  expect(mock.post).not.toHaveBeenCalled();
});

it('confirms saved report deletion and refreshes the library', async () => {
  const user = userEvent.setup();
  let reports = [{ id: 'saved', owner_user_id: 'me', definition, revision: 1, shared: false }];
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) => (path === '/api/v1/reports' ? ({ reports } as never) : get(path)));
  mock.del.mockImplementation(async () => {
    reports = [];
  });
  // Destructive actions now use the shared accessible confirmation dialog.
  mount();
  await screen.findByRole('button', { name: 'Edit Usage overview' });
  await user.click(screen.getByRole('button', { name: 'Delete Usage overview' }));
  expect(mock.del).not.toHaveBeenCalled();
  await user.click(screen.getByRole('button', { name: 'Cancel' }));
  expect(mock.del).not.toHaveBeenCalled();
  await user.click(screen.getByRole('button', { name: 'Delete Usage overview' }));
  await user.click(screen.getByRole('button', { name: 'Confirm' }));
  await waitFor(() => expect(mock.del).toHaveBeenCalledWith('/api/v1/reports/saved'));
  await screen.findByText(/No saved reports yet/);
});

it('library rows use short visible actions, open the latest result and run a saved report now', async () => {
  const user = userEvent.setup();
  const reports = [{ id: 'saved', owner_user_id: 'me', definition, revision: 1, shared: false }];
  const runs = [
    { id: 'old', report_id: 'saved', status: 'complete', created_at: '2026-09-01T00:00:00Z', definition },
    { id: 'new', report_id: 'saved', status: 'complete', created_at: '2026-09-02T00:00:00Z', definition },
  ];
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) =>
    path === '/api/v1/reports'
      ? ({ reports } as never)
      : path.split('?')[0] === '/api/v1/reports/runs'
        ? ({ runs } as never)
        : path.startsWith('/api/v1/reports/runs/')
          ? ({ run: { ...runs[1], id: path.split('/').pop(), result: {} } } as never)
          : get(path),
  );
  mock.post.mockResolvedValue({ run: { id: 'fresh', report_id: 'saved', status: 'queued', created_at: '', definition } });
  mount();
  const edit = await screen.findByRole('button', { name: 'Edit Usage overview' });
  // Visible text is short; the accessible name keeps the report for screen readers.
  expect(edit.textContent).toBe('Edit');
  expect(screen.getByRole('button', { name: 'Schedule Usage overview' }).textContent).toBe('Schedule');
  expect(screen.getByRole('button', { name: 'Delete Usage overview' }).textContent).toBe('Delete');
  await user.click(await screen.findByRole('button', { name: 'Open latest Usage overview' }));
  await screen.findByText('Completed result');
  expect(mock.get).toHaveBeenCalledWith('/api/v1/reports/runs/new');
  await user.click(screen.getByRole('button', { name: 'Back to reports' }));
  await user.click(await screen.findByRole('button', { name: 'Run Usage overview now' }));
  await waitFor(() => expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs', { definition, report_id: 'saved' }));
});

it('creates a non-enforcing personal budget using exact nanodollars and ISO dates', async () => {
  const user = userEvent.setup();
  mock.post.mockResolvedValue({ budget: { id: 'b1' } });
  mount();
  await user.click(screen.getByRole('button', { name: 'Budgets' }));
  await user.type(screen.getByLabelText('Budget name'), 'Monthly target');
  await user.type(screen.getByLabelText('Amount (USD)'), '12.34');
  fireEvent.change(screen.getByLabelText('Budget start'), { target: { value: '2026-09-01T00:00' } });
  fireEvent.change(screen.getByLabelText('Budget end'), { target: { value: '2026-10-01T00:00' } });
  await user.click(screen.getByRole('button', { name: 'Create budget' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/budgets', {
      name: 'Monthly target',
      scope: 'user',
      subject_id: 'me',
      amount_nanousd: 12340000000,
      start: new Date('2026-09-01T00:00').toISOString(),
      end: new Date('2026-10-01T00:00').toISOString(),
    }),
  );
  expect(screen.getByText(/Non-enforcing/)).toBeTruthy();
  expect(screen.queryByRole('option', { name: 'Organization' })).toBeNull();
});

it('creates an owned report schedule and pauses it using explicit schedule contract', async () => {
  const user = userEvent.setup();
  let schedule = {
    id: 's1',
    report_id: 'saved',
    frequency: 'weekly',
    timezone: 'UTC',
    at: '09:00',
    weekday: 1,
    monthday: 1,
    enabled: true,
    next_run_at: '2026-09-14T09:00:00Z',
  };
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) =>
    path.endsWith('/schedules')
      ? ({ schedules: [schedule] } as never)
      : path === '/api/v1/reports'
        ? ({ reports: [{ id: 'saved', owner_user_id: 'me', definition, revision: 1, shared: false }] } as never)
        : get(path),
  );
  mock.post.mockResolvedValue({ schedule });
  mock.put.mockImplementation(async (_path, body) => {
    schedule = { ...schedule, ...(body as object) };
    return { schedule };
  });
  mount();
  await user.click(screen.getByRole('button', { name: 'Schedules' }));
  await user.selectOptions(await screen.findByLabelText('Saved report'), 'saved');
  await user.selectOptions(screen.getByLabelText('Frequency'), 'weekly');
  await user.click(screen.getByRole('button', { name: 'Create schedule' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/schedules', {
      report_id: 'saved',
      frequency: 'weekly',
      timezone: 'UTC',
      at: '09:00',
      weekday: 1,
      monthday: 1,
      enabled: true,
    }),
  );
  await user.click(screen.getByRole('button', { name: 'Pause schedule' }));
  await waitFor(() =>
    expect(mock.put).toHaveBeenCalledWith('/api/v1/reports/schedules/s1', {
      report_id: 'saved',
      frequency: 'weekly',
      timezone: 'UTC',
      at: '09:00',
      weekday: 1,
      monthday: 1,
      enabled: false,
    }),
  );
  await screen.findByRole('button', { name: 'Resume schedule' });
});

it('runs an unsaved definition, polls queued to complete, and closes durable run', async () => {
  const user = userEvent.setup();
  let polls = 0;
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) =>
    path.endsWith('/runs/r1')
      ? ({
          run: {
            id: 'r1',
            definition,
            status: ++polls > 1 ? 'complete' : 'queued',
            created_at: new Date().toISOString(),
            result: polls > 1 ? {} : undefined,
          },
        } as never)
      : get(path),
  );
  mock.post.mockResolvedValue({ run: { id: 'r1', definition, status: 'queued', created_at: new Date().toISOString() } });
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  await user.click(screen.getByRole('button', { name: 'Generate report' }));
  await screen.findByText('Waiting in queue');
  expect(screen.queryByRole('progressbar')).toBeNull();
  await screen.findByRole('button', { name: 'Cancel run' });
  await waitFor(() => expect(screen.getByText('Completed result')).toBeTruthy(), { timeout: 4500 });
  expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs', { definition });
  await user.click(screen.getByRole('button', { name: 'Back to reports' }));
  expect(screen.queryByText('Completed result')).toBeNull();
});

it('saves ISO custom dates and explicit sharing, then updates using returned revision', async () => {
  const user = userEvent.setup();
  mock.post.mockResolvedValue({ report: { id: 'saved', owner_user_id: 'me', definition, revision: 7, shared: false } });
  mock.put.mockResolvedValue({ report: { id: 'saved', owner_user_id: 'me', definition, revision: 8, shared: false } });
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  await user.selectOptions(screen.getByLabelText('Period'), 'custom');
  fireEvent.change(screen.getByLabelText('From'), { target: { value: '2026-09-01' } });
  fireEvent.change(screen.getByLabelText('To'), { target: { value: '2026-09-01' } });
  await user.click(screen.getByRole('button', { name: 'Save report' }));
  // One whole day in the report timezone (UTC here), the end exclusive.
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith('/api/v1/reports', {
      shared: false,
      definition: expect.objectContaining({
        start: '2026-09-01T00:00:00Z',
        end: '2026-09-02T00:00:00Z',
        period: 'custom',
      }),
    }),
  );
  await user.click(await screen.findByRole('button', { name: 'Update report' }));
  await waitFor(() =>
    expect(mock.put).toHaveBeenCalledWith('/api/v1/reports/saved', expect.objectContaining({ revision: 7, shared: false })),
  );
});

it('starts with built-in and saved library, opens template without widening scope', async () => {
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  expect((screen.getByLabelText('Report name') as HTMLInputElement).value).toBe('Usage overview');
  expect(screen.queryByRole('option', { name: 'Organization' })).toBeNull();
  expect((screen.getByLabelText('Scope') as HTMLSelectElement).value).toBe('self');
});

// ---- Run status, fix actions, pre-flight, history paging and schedules ----
function withGet(handler: (path: string) => unknown) {
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) => {
    const value = handler(path);
    return value === undefined ? get(path) : (value as never);
  });
}
const baseRun = {
  owner_user_id: 'me',
  definition,
  created_at: '2026-11-24T16:00:00Z',
  started_at: null,
  completed_at: null,
  attempts: 0,
  requeue_count: 0,
  error: '',
  error_code: '',
  suggested_fix: '',
  retryable: false,
};
it('shows a queued run with a null or zero start as waiting in queue, never a giant elapsed number', async () => {
  withGet((path) =>
    path.endsWith('/runs/q1')
      ? { run: { ...baseRun, id: 'q1', status: 'queued', phase: 'queued', queue_position: 2 } }
      : path.endsWith('/runs/q0')
        ? // An older server sent year-1 times for "not started": still no clock.
          { run: { ...baseRun, id: 'q0', status: 'queued', queue_position: null, started_at: '0001-01-01T00:00:00Z' } }
        : undefined,
  );
  mount('/reports?run=q1');
  const status = await screen.findByRole('status');
  await waitFor(() => expect(status.textContent).toBe('Waiting in queue · position 2'));
  expect(document.body.textContent).not.toMatch(/\d{6,}/);
  expect(document.body.textContent).not.toMatch(/Elapsed/);
  cleanup();
  mount('/reports?run=q0');
  await waitFor(() => expect(screen.getByRole('status').textContent).toBe('Waiting in queue'));
  expect(document.body.textContent).not.toMatch(/\d{6,}/);
});
it('shows running time from the real start, the saving phase, and a calm hand-off note', async () => {
  const started = new Date(Date.now() - 72_000).toISOString();
  withGet((path) =>
    path.endsWith('/runs/run1')
      ? { run: { ...baseRun, id: 'run1', status: 'running', phase: 'running', started_at: started, requeue_count: 1 } }
      : path.endsWith('/runs/fin')
        ? { run: { ...baseRun, id: 'fin', status: 'running', phase: 'finishing', started_at: started } }
        : undefined,
  );
  mount('/reports?run=run1');
  await waitFor(() => expect(screen.getByRole('status').textContent).toMatch(/^Reading data · 1 min 1\d s$/));
  expect(screen.getByText('Moved to another server and continued.')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Cancel run' })).toBeTruthy();
  cleanup();
  mount('/reports?run=fin');
  await waitFor(() => expect(screen.getByRole('status').textContent).toBe('Saving the result…'));
});
const fixCases: [string, string][] = [
  ['turn_off_compare', 'Turn off comparison and run again'],
  ['shorten_period', 'Choose a shorter period'],
  ['narrow_filters', 'Add filters to narrow the report'],
  ['fewer_groupings', 'Use fewer groupings'],
  ['review_access', 'Edit the report'],
  ['edit_report', 'Edit the report'],
];
it.each(fixCases)('offers the %s fix and no Retry when the run is not retryable', async (fix, label) => {
  withGet((path) =>
    path.endsWith('/runs/f1')
      ? {
          run: {
            ...baseRun,
            id: 'f1',
            status: 'failed',
            phase: 'done',
            definition: { ...definition, compare: true },
            error: 'This report covers too many requests.',
            error_code: 'too_large',
            suggested_fix: fix,
            retryable: false,
          },
        }
      : undefined,
  );
  mount('/reports?run=f1');
  expect(await screen.findByText('This report covers too many requests.')).toBeTruthy();
  expect(screen.getByRole('button', { name: label })).toBeTruthy();
  expect(screen.queryByRole('button', { name: /^Retry/ })).toBeNull();
  expect(screen.getByRole('status').textContent).toBe('Failed');
});
it('turns comparison off and submits a new run from the frozen definition', async () => {
  const user = userEvent.setup();
  withGet((path) =>
    path.endsWith('/runs/f1')
      ? {
          run: {
            ...baseRun,
            id: 'f1',
            report_id: 'saved',
            status: 'failed',
            definition: { ...definition, compare: true },
            error: 'Comparing doubles the data read.',
            suggested_fix: 'turn_off_compare',
          },
        }
      : path.endsWith('/runs/f2')
        ? { run: { ...baseRun, id: 'f2', status: 'queued', queue_position: 1 } }
        : undefined,
  );
  mock.post.mockResolvedValue({ run: { ...baseRun, id: 'f2', status: 'queued', queue_position: 1 } });
  mount('/reports?run=f1');
  await user.click(await screen.findByRole('button', { name: 'Turn off comparison and run again' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs', {
      definition: { ...definition, compare: false },
      report_id: 'saved',
    }),
  );
  await waitFor(() => expect(screen.getByRole('status').textContent).toBe('Waiting in queue · position 1'));
});
it('opens the builder on the run settings to choose a shorter period', async () => {
  const user = userEvent.setup();
  withGet((path) =>
    path.endsWith('/runs/f1')
      ? { run: { ...baseRun, id: 'f1', status: 'failed', error: 'Too much data.', suggested_fix: 'shorten_period' } }
      : undefined,
  );
  mount('/reports?run=f1');
  await user.click(await screen.findByRole('button', { name: 'Choose a shorter period' }));
  expect(await screen.findByRole('button', { name: 'Generate report' })).toBeTruthy();
  expect(screen.getByText('Choose a shorter period, then generate the report again.')).toBeTruthy();
  expect((screen.getByLabelText('Period') as HTMLSelectElement).value).toBe('last_30_days');
});
it('offers Retry only for retryable runs, including expired ones', async () => {
  const user = userEvent.setup();
  withGet((path) =>
    path.endsWith('/runs/lost')
      ? {
          run: {
            ...baseRun,
            id: 'lost',
            status: 'failed',
            error: 'The server running this report stopped.',
            suggested_fix: 'retry',
            retryable: true,
          },
        }
      : path.endsWith('/runs/stuck')
        ? {
            run: {
              ...baseRun,
              id: 'stuck',
              status: 'failed',
              error: 'Something broke.',
              suggested_fix: 'retry',
              retryable: false,
            },
          }
        : path.endsWith('/runs/old')
          ? { run: { ...baseRun, id: 'old', status: 'expired', retryable: true } }
          : path.endsWith('/runs/again')
            ? { run: { ...baseRun, id: 'again', status: 'queued' } }
            : undefined,
  );
  mock.post.mockResolvedValue({ run: { ...baseRun, id: 'again', status: 'queued' } });
  mount('/reports?run=lost');
  await user.click(await screen.findByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs/lost/retry', {}));
  cleanup();
  mount('/reports?run=stuck');
  expect(await screen.findByText('Something broke.')).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull();
  expect(screen.getByRole('button', { name: 'Change report settings' })).toBeTruthy();
  cleanup();
  mount('/reports?run=old');
  expect(await screen.findByText(/This result is no longer stored/)).toBeTruthy();
  expect(screen.getByRole('status').textContent).toBe('Expired');
  expect(screen.getByRole('button', { name: 'Retry' })).toBeTruthy();
});
it('shows a pre-flight refusal inline next to Generate with the estimate and the fix', async () => {
  const user = userEvent.setup();
  mock.post.mockRejectedValueOnce(
    new ApiError(422, {
      code: 'too_large',
      message: 'This report is too large to run.',
      suggested_fix: 'turn_off_compare',
      estimate: { known: true, current_requests: 1240000, previous_requests: null, limit: 250000 },
    } as never),
  );
  mock.post.mockResolvedValueOnce({ run: { ...baseRun, id: 'ok', status: 'queued', queue_position: 1 } });
  withGet((path) => (path.endsWith('/runs/ok') ? { run: { ...baseRun, id: 'ok', status: 'queued' } } : undefined));
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  await user.click(screen.getByRole('checkbox', { name: 'Compare with another period' }));
  await user.click(screen.getByRole('button', { name: 'Generate report' }));
  expect(await screen.findByText('This report is too large to run.')).toBeTruthy();
  expect(screen.getByText('This report would read about 1,240,000 requests; limit 250,000.')).toBeTruthy();
  expect(screen.queryByRole('alert')).toBeNull();
  await user.click(screen.getByRole('button', { name: 'Turn off comparison and run again' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenLastCalledWith('/api/v1/reports/runs', { definition: { ...definition, compare: false } }),
  );
});
it('shows the too-many-active refusal inline with a way to the run list', async () => {
  const user = userEvent.setup();
  mock.post.mockRejectedValueOnce(
    new ApiError(429, {
      code: 'too_many_active',
      message: 'You already have 10 reports queued or running.',
      limit: 10,
    } as never),
  );
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByRole('button', { name: 'Generate report' }));
  expect(await screen.findByText('You already have 10 reports queued or running.')).toBeTruthy();
  await user.click(screen.getByRole('button', { name: 'See your runs' }));
  expect(await screen.findByRole('heading', { name: 'Run history' })).toBeTruthy();
});
it('pages run history with Load more and shows started time and duration', async () => {
  const user = userEvent.setup();
  withGet((path) => {
    if (!path.startsWith('/api/v1/reports/runs?')) return undefined;
    if (path.includes('status=active')) return { runs: [], next_cursor: null, has_more: false };
    if (path.includes('cursor=c2'))
      return {
        runs: [{ ...baseRun, id: 'p2', status: 'complete', definition: { ...definition, name: 'Older report' } }],
        next_cursor: null,
        has_more: false,
      };
    return {
      runs: [
        {
          ...baseRun,
          id: 'p1',
          status: 'complete',
          started_at: '2026-11-24T16:00:00Z',
          completed_at: '2026-11-24T16:01:12Z',
        },
        {
          ...baseRun,
          id: 'p3',
          status: 'complete',
          definition: { ...definition, name: 'Quick report' },
          // Took 0.42 s: never shown as "0 s".
          started_at: '2026-11-24T15:00:00.000Z',
          completed_at: '2026-11-24T15:00:00.420Z',
        },
      ],
      next_cursor: 'c2',
      has_more: true,
    };
  });
  mount('/reports?tab=Runs');
  expect(await screen.findByText('1 min 12 s')).toBeTruthy();
  expect(screen.getByText('under 1 s')).toBeTruthy();
  expect(screen.queryByText('0 s')).toBeNull();
  expect(mock.get).toHaveBeenCalledWith('/api/v1/reports/runs?limit=25');
  await user.click(screen.getByRole('button', { name: 'Load more' }));
  expect(await screen.findByRole('heading', { name: 'Older report' })).toBeTruthy();
  expect(mock.get).toHaveBeenCalledWith('/api/v1/reports/runs?limit=25&cursor=c2');
  expect(screen.getByText('Not started')).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
});
it('lets administrators switch run history to everyone', async () => {
  role = 'admin';
  const user = userEvent.setup();
  mount('/reports?tab=Runs');
  const mine = await screen.findByRole('button', { name: 'Mine' });
  expect(mine.getAttribute('aria-pressed')).toBe('true');
  expect(mock.get).not.toHaveBeenCalledWith(expect.stringContaining('all=true'));
  await user.click(screen.getByRole('button', { name: 'Everyone' }));
  await waitFor(() => expect(mock.get).toHaveBeenCalledWith('/api/v1/reports/runs?limit=25&all=true'));
  expect(mock.get).toHaveBeenCalledWith('/api/v1/reports/runs?status=active&limit=50&all=true');
});
it('does not show the Mine / Everyone toggle to non-administrators', async () => {
  mount('/reports?tab=Runs');
  await screen.findByRole('heading', { name: 'Run history' });
  expect(screen.queryByRole('button', { name: 'Everyone' })).toBeNull();
});
it('polls only active runs, refreshes history when a run finishes, then stops polling', async () => {
  let finished = false;
  let activePolls = 0;
  let historyReads = 0;
  const running = { ...baseRun, id: 'a1', status: 'running', phase: 'running', started_at: new Date().toISOString() };
  const done = { ...running, status: 'complete', phase: 'done', completed_at: new Date().toISOString() };
  withGet((path) => {
    if (!path.startsWith('/api/v1/reports/runs?')) return undefined;
    if (path.includes('status=active')) {
      activePolls++;
      if (activePolls >= 2) finished = true;
      return { runs: finished ? [] : [running], next_cursor: null, has_more: false };
    }
    historyReads++;
    return { runs: [finished ? done : running], next_cursor: null, has_more: false };
  });
  mount('/reports?tab=Runs');
  expect(await screen.findByRole('heading', { name: 'Usage overview' })).toBeTruthy();
  await waitFor(() => expect(screen.getByText('Ready')).toBeTruthy(), { timeout: 4500 });
  expect(historyReads).toBe(2);
  const polls = activePolls;
  await new Promise((resolve) => setTimeout(resolve, 2500));
  expect(activePolls).toBe(polls);
  expect(historyReads).toBe(2);
}, 10000);
it('shows each schedule last run time, status and plain failure reason', async () => {
  const user = userEvent.setup();
  const schedules = [
    {
      id: 's1',
      report_id: 'saved',
      frequency: 'daily',
      timezone: 'UTC',
      at: '09:00',
      weekday: 1,
      monthday: 1,
      enabled: true,
      next_run_at: '2026-11-25T09:00:00Z',
      last_run_id: 'sr1',
      last_run_at: '2026-11-24T09:00:00Z',
      last_status: 'failed',
      last_error: 'This report covers too many requests.',
      last_error_code: 'too_large',
    },
    {
      id: 's2',
      report_id: 'saved',
      frequency: 'weekly',
      timezone: 'UTC',
      at: '09:00',
      weekday: 1,
      monthday: 1,
      enabled: true,
      next_run_at: '2026-11-30T09:00:00Z',
      last_run_id: '',
      last_run_at: null,
      last_status: '',
      last_error: '',
      last_error_code: '',
    },
  ];
  withGet((path) =>
    path.endsWith('/schedules')
      ? { schedules }
      : path === '/api/v1/reports'
        ? { reports: [{ id: 'saved', owner_user_id: 'me', definition, revision: 1, shared: false }] }
        : path.endsWith('/runs/sr1')
          ? { run: { ...baseRun, id: 'sr1', status: 'failed', error: 'This report covers too many requests.' } }
          : undefined,
  );
  mount('/reports?tab=Schedules');
  expect((await screen.findAllByText(/^Last run: .+ · Failed$/)).length).toBeGreaterThan(0);
  expect(screen.getAllByText('This report covers too many requests.').length).toBeGreaterThan(0);
  expect(screen.getAllByText('Last run: not run yet').length).toBeGreaterThan(0);
  await user.click(screen.getAllByRole('button', { name: 'Open last run of Usage overview' })[0]!);
  await waitFor(() => expect(mock.get).toHaveBeenCalledWith('/api/v1/reports/runs/sr1'));
  expect(await screen.findByRole('status')).toBeTruthy();
});

// ---- Library "Run now" refused before queueing ----
function librarySaved(def = { ...definition, compare: true, period: 'last_30_days' as const }) {
  withGet((path) =>
    path === '/api/v1/reports'
      ? { reports: [{ id: 'saved', owner_user_id: 'me', definition: def, revision: 1, shared: false }] }
      : undefined,
  );
  return def;
}
function tooLarge(fix: string) {
  return new ApiError(422, {
    code: 'too_large',
    message: 'This report is too large to run.',
    suggested_fix: fix,
    estimate: { known: true, current_requests: 1240000, previous_requests: 900000, limit: 250000 },
  } as never);
}
it('a refused library run shows a calm notice for that report with fix actions, not an error', async () => {
  const user = userEvent.setup();
  librarySaved();
  mock.post.mockRejectedValueOnce(tooLarge('turn_off_compare'));
  mount();
  await user.click(await screen.findByRole('button', { name: 'Run Usage overview now' }));
  expect(await screen.findByRole('heading', { name: 'Usage overview did not start' })).toBeTruthy();
  const notice = screen.getByText('This report is too large to run.').closest('.report-preflight')!;
  expect(notice).toBeTruthy();
  expect(notice.closest('.banner-danger')).toBeNull();
  expect(screen.queryByRole('alert')).toBeNull();
  expect(screen.getByText(/about 1,240,000 requests \(previous period about 900,000\); limit 250,000/)).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Turn off comparison and run' })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Open in builder' })).toBeTruthy();
  await user.click(screen.getByRole('button', { name: 'Dismiss' }));
  expect(screen.queryByText('This report is too large to run.')).toBeNull();
});
it('"Turn off comparison and run" reruns the saved report with compare off', async () => {
  const user = userEvent.setup();
  const saved = librarySaved();
  mock.post.mockRejectedValueOnce(tooLarge('turn_off_compare'));
  mock.post.mockResolvedValueOnce({ run: { ...baseRun, id: 'ok', report_id: 'saved', status: 'queued' } });
  withGet((path) => (path.endsWith('/runs/ok') ? { run: { ...baseRun, id: 'ok', status: 'queued' } } : undefined));
  mount();
  await user.click(await screen.findByRole('button', { name: 'Run Usage overview now' }));
  await user.click(await screen.findByRole('button', { name: 'Turn off comparison and run' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenLastCalledWith('/api/v1/reports/runs', {
      definition: { ...saved, compare: false },
      report_id: 'saved',
    }),
  );
  expect(await screen.findByRole('button', { name: 'Back to reports' })).toBeTruthy();
});
it('"Open in builder" opens the saved report prefilled and points at the fix', async () => {
  const user = userEvent.setup();
  librarySaved({ ...definition, compare: false, period: 'last_30_days', name: 'Usage overview' });
  mock.post.mockRejectedValueOnce(tooLarge('shorten_period'));
  mount();
  await user.click(await screen.findByRole('button', { name: 'Run Usage overview now' }));
  expect(await screen.findByText('Open it in the builder to choose a shorter period.')).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Turn off comparison and run' })).toBeNull();
  await user.click(screen.getByRole('button', { name: 'Open in builder' }));
  expect(((await screen.findByLabelText('Report name')) as HTMLInputElement).value).toBe('Usage overview');
  expect((screen.getByLabelText('Period') as HTMLSelectElement).value).toBe('last_30_days');
  expect(screen.getByRole('button', { name: 'Update report' })).toBeTruthy();
  await waitFor(() => expect(document.activeElement?.id).toBe('report-period'));
  // The builder's live size check is a status region too; the fix hint is its own.
  expect(screen.getByText('Choose a shorter period, then generate the report again.').getAttribute('role')).toBe('status');
});
it('"Open in builder" for narrow_filters opens Customize report', async () => {
  const user = userEvent.setup();
  librarySaved({ ...definition, compare: false, period: 'last_30_days' });
  mock.post.mockRejectedValueOnce(tooLarge('narrow_filters'));
  mount();
  await user.click(await screen.findByRole('button', { name: 'Run Usage overview now' }));
  await user.click(await screen.findByRole('button', { name: 'Open in builder' }));
  await waitFor(() => expect((document.getElementById('report-customize') as HTMLDetailsElement).open).toBe(true));
});
it('a library run that fails for another reason keeps the error style', async () => {
  const user = userEvent.setup();
  librarySaved();
  mock.post.mockRejectedValueOnce(new ApiError(500, { code: 'internal', message: 'Something went wrong.' } as never));
  mount();
  await user.click(await screen.findByRole('button', { name: 'Run Usage overview now' }));
  const alert = await screen.findByRole('alert');
  expect(alert.className).toContain('banner-danger');
  expect(alert.textContent).toContain('Something went wrong.');
  expect(screen.queryByRole('button', { name: 'Open in builder' })).toBeNull();
});
it('report tabs stay on one row and scroll sideways on a phone, without a visible scrollbar', () => {
  const css = readFileSync('src/routes/reports.css', 'utf8');
  const tabs = /\n\.report-tabs \{([^}]*)\}/.exec(css)![1]!;
  expect(tabs).toMatch(/flex-wrap:\s*nowrap/);
  expect(tabs).toMatch(/overflow-x:\s*auto/);
  expect(tabs).toMatch(/scrollbar-width:\s*none/);
  expect(css).toMatch(/\.report-tabs::-webkit-scrollbar \{\s*display:\s*none/);
  expect(/\n\.report-tabs \.btn \{([^}]*)\}/.exec(css)![1]).toMatch(/flex:\s*0 0 auto/);
  expect(css).toMatch(/\.report-tabs \.btn:focus-visible \{[^}]*outline:/);
  // The refusal notice is calm: an info accent, never the danger color.
  const notice = /\.report-preflight \{([^}]*)\}/.exec(css)![1]!;
  expect(notice).toContain('--janus-color-info-border');
  expect(notice).not.toContain('danger');
});
it('scrolls the active report tab into view when the tab row overflows', async () => {
  const user = userEvent.setup();
  mount();
  const nav = screen.getByRole('navigation', { name: 'Report workspace' });
  const size = (el: Element, props: Record<string, number>) =>
    Object.entries(props).forEach(([k, v]) => Object.defineProperty(el, k, { configurable: true, value: v }));
  size(nav, { scrollWidth: 420, clientWidth: 358, offsetLeft: 0 });
  size(screen.getByRole('button', { name: 'Budgets' }), { offsetLeft: 340, offsetWidth: 76 });
  await user.click(screen.getByRole('button', { name: 'Budgets' }));
  expect(nav.scrollLeft).toBe(340 + 76 - 358 + 8);
});

// ---- Progress, time left, queue start, scheduled tag and precision ----
const progress = (percent: number, total = 1000) => ({
  done: (percent / 100) * total,
  total,
  percent,
  unit: 'rows',
  chunks_done: 2,
  chunks_total: 5,
});
it.each([
  ['planning', 'Planning…'],
  ['scanning', 'Reading data'],
  ['merging', 'Combining results'],
  ['running', 'Reading data'],
])('labels the %s phase as %s', async (phase, label) => {
  withGet((path) =>
    path.endsWith('/runs/p1') ? { run: { ...baseRun, id: 'p1', status: 'running', phase, started_at: null } } : undefined,
  );
  mount('/reports?run=p1');
  await waitFor(() => expect(screen.getByRole('status').textContent).toBe(label));
});
it('shows a progress bar with the server percent, estimating time left and rows read', async () => {
  withGet((path) =>
    path.endsWith('/runs/g1')
      ? {
          run: {
            ...baseRun,
            id: 'g1',
            status: 'running',
            phase: 'scanning',
            progress: progress(42),
            eta_seconds: null,
            rows_scanned: 1_234_567,
          },
        }
      : undefined,
  );
  mount('/reports?run=g1');
  const bar = await screen.findByRole('progressbar', { name: 'Report progress' });
  expect(bar.getAttribute('aria-valuenow')).toBe('42');
  expect(bar.getAttribute('aria-valuemin')).toBe('0');
  expect(bar.getAttribute('aria-valuemax')).toBe('100');
  expect(screen.getByText('42%')).toBeTruthy();
  expect(screen.getByText('Estimating time left…')).toBeTruthy();
  expect(screen.getByText('1.2 million requests read')).toBeTruthy();
});
it('shows no bar without a work total and formats or caps the time left', async () => {
  withGet((path) =>
    path.endsWith('/runs/e1')
      ? { run: { ...baseRun, id: 'e1', status: 'running', phase: 'planning', progress: progress(0, 0), eta_seconds: 41 } }
      : path.endsWith('/runs/e2')
        ? { run: { ...baseRun, id: 'e2', status: 'running', phase: 'scanning', progress: progress(10), eta_seconds: 170 } }
        : path.endsWith('/runs/e3')
          ? { run: { ...baseRun, id: 'e3', status: 'running', phase: 'scanning', progress: progress(1), eta_seconds: 90_000 } }
          : undefined,
  );
  mount('/reports?run=e1');
  expect(await screen.findByText('About 40 s left')).toBeTruthy();
  expect(screen.queryByRole('progressbar')).toBeNull();
  cleanup();
  mount('/reports?run=e2');
  expect(await screen.findByText('About 3 min left')).toBeTruthy();
  cleanup();
  mount('/reports?run=e3');
  expect(await screen.findByText('More than 6 hours left')).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/90000|1500 min|25 h/);
});
it('shows the queue start estimate and tags scheduled runs', async () => {
  withGet((path) =>
    path.endsWith('/runs/qs')
      ? {
          run: {
            ...baseRun,
            id: 'qs',
            status: 'queued',
            phase: 'queued',
            lane: 'schedule',
            queue_position: 2,
            eta_start_seconds: 65,
          },
        }
      : undefined,
  );
  mount('/reports?run=qs');
  await waitFor(() =>
    expect(screen.getByRole('status').textContent).toBe('Waiting in queue · position 2 · starts in about 1 min'),
  );
  expect(screen.getByText('Scheduled')).toBeTruthy();
  expect(screen.queryByRole('progressbar')).toBeNull();
});
it('offers Exact precision only for periods up to 7 days and sends the choice', async () => {
  const user = userEvent.setup();
  const queued = { ...baseRun, id: 'x1', status: 'queued', phase: 'queued' };
  withGet((path) => (path.endsWith('/runs/x1') ? { run: queued } : undefined));
  mock.post.mockResolvedValue({ run: queued });
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  const fast = screen.getByRole('radio', { name: 'Fast (estimated percentiles)' }) as HTMLInputElement;
  const exact = screen.getByRole('radio', { name: 'Exact (periods up to 7 days)' }) as HTMLInputElement;
  expect(fast.checked).toBe(true);
  // The template's 30-day period is too long for exact percentiles.
  expect(exact.disabled).toBe(true);
  expect(screen.getByText(/Exact is available for periods of 7 days or less/)).toBeTruthy();
  await user.selectOptions(screen.getByLabelText('Period'), 'last_7_days');
  expect(exact.disabled).toBe(false);
  await user.click(exact);
  expect(exact.checked).toBe(true);
  await user.click(screen.getByRole('button', { name: 'Generate report' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs', {
      definition: expect.objectContaining({ period: 'last_7_days', precision: 'exact' }),
    }),
  );
});
it('blocks Generate when Exact is kept and the period grows past 7 days', async () => {
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.click(screen.getByText('Customize report'));
  await user.selectOptions(screen.getByLabelText('Period'), 'last_7_days');
  await user.click(screen.getByRole('radio', { name: 'Exact (periods up to 7 days)' }));
  await user.selectOptions(screen.getByLabelText('Period'), 'previous_month');
  expect((screen.getByRole('radio', { name: 'Exact (periods up to 7 days)' }) as HTMLInputElement).disabled).toBe(true);
  expect(screen.getByRole('alert').textContent).toMatch(/Exact precision works only for periods up to 7 days/);
  expect((screen.getByRole('button', { name: 'Generate report' }) as HTMLButtonElement).disabled).toBe(true);
  await user.click(screen.getByRole('radio', { name: 'Fast (estimated percentiles)' }));
  expect((screen.getByRole('button', { name: 'Generate report' }) as HTMLButtonElement).disabled).toBe(false);
});

const estimateDefinition = (path: string) =>
  JSON.parse(new URLSearchParams(path.split('?')[1]).get('definition')!) as typeof definition & {
    compare: boolean;
    top_n?: Record<string, number>;
  };
it('previews the size as the draft changes and blocks Generate with the reason until the fix is applied', async () => {
  const user = userEvent.setup();
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) => {
    if (!path.startsWith('/api/v1/reports/estimate?')) return get(path);
    return (
      estimateDefinition(path).compare
        ? {
            admitted: false,
            cause: 'too_large',
            suggested_fix: 'turn_off_compare',
            message: 'With the comparison period this report would read about 1.4 million requests; the limit is 1 million.',
            estimate: { known: true, current_requests: 700000, limit: 1000000, total_requests: 700000 },
          }
        : {
            admitted: true,
            estimate: {
              known: true,
              current_requests: 1000,
              limit: 1000000,
              engine: 'planner',
              total_requests: 182345,
              estimated_seconds: 2.2,
            },
          }
    ) as never;
  });
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  expect(await screen.findByText('About 182,000 requests · about 2 s', undefined, { timeout: 3000 })).toBeTruthy();
  // Typing a name does not re-check: the name never changes the size.
  const calls = () => mock.get.mock.calls.filter(([p]) => p.startsWith('/api/v1/reports/estimate?')).length;
  const before = calls();
  await user.type(screen.getByRole('textbox', { name: 'Report name' }), ' 2');
  await new Promise((r) => setTimeout(r, 700));
  expect(calls()).toBe(before);
  await user.click(screen.getByText('Customize report'));
  await user.click(screen.getByLabelText('Compare with another period'));
  expect(await screen.findByText('Checking size…')).toBeTruthy();
  expect(await screen.findByText(/would read about 1.4 million requests/, undefined, { timeout: 3000 })).toBeTruthy();
  const generate = screen.getByRole('button', { name: 'Generate report' }) as HTMLButtonElement;
  expect(generate.disabled).toBe(true);
  expect(generate.getAttribute('aria-describedby')).toBe('report-preview');
  expect(document.getElementById('report-preview')?.textContent).toMatch(/limit is 1 million/);
  await user.click(screen.getByRole('button', { name: 'Turn off comparison' }));
  expect((screen.getByLabelText('Compare with another period') as HTMLInputElement).checked).toBe(false);
  expect(await screen.findByText('About 182,000 requests · about 2 s', undefined, { timeout: 3000 })).toBeTruthy();
  expect(generate.disabled).toBe(false);
});
it('hides a failed size check quietly and still lets Generate run', async () => {
  const user = userEvent.setup();
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) => {
    if (path.startsWith('/api/v1/reports/estimate?'))
      throw new ApiError(503, { message: 'busy', code: 'x', type: 'server_error' });
    return get(path);
  });
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await waitFor(() =>
    expect(mock.get).toHaveBeenCalledWith(expect.stringMatching(/^\/api\/v1\/reports\/estimate\?/), expect.anything()),
  );
  await waitFor(() => expect(document.getElementById('report-preview')?.textContent).toBe(''));
  expect(screen.queryByRole('alert')).toBeNull();
  expect((screen.getByRole('button', { name: 'Generate report' }) as HTMLButtonElement).disabled).toBe(false);
});
it('sends a period preset, Top N and the ranking metric with the run', async () => {
  const user = userEvent.setup();
  const queued = { id: 'tn', definition, status: 'queued', created_at: '2026-09-01T00:00:00Z' };
  const get = mock.get.getMockImplementation()!;
  mock.get.mockImplementation(async (path) => (path.endsWith('/runs/tn') ? ({ run: queued } as never) : get(path)));
  mock.post.mockResolvedValue({ run: queued });
  mount();
  await user.click(await screen.findByRole('button', { name: 'Use Usage overview' }));
  await user.selectOptions(screen.getByRole('combobox', { name: 'Period' }), 'this_quarter');
  await user.click(screen.getByText('Customize report'));
  await user.click(screen.getByRole('checkbox', { name: 'Spend' }));
  await user.click(screen.getByRole('checkbox', { name: 'Show only the top groups' }));
  const count = screen.getByRole('spinbutton', { name: 'Number of groups' });
  await user.clear(count);
  await user.type(count, '5');
  await user.selectOptions(screen.getByRole('combobox', { name: 'Rank groups by' }), 'cost_nanousd');
  // The size check sees the same settings.
  await waitFor(
    () => {
      const last = mock.get.mock.calls.filter(([p]) => p.startsWith('/api/v1/reports/estimate?')).at(-1)?.[0];
      expect(last && estimateDefinition(last).top_n).toEqual({ main: 5 });
    },
    { timeout: 3000 },
  );
  await user.click(screen.getByRole('button', { name: 'Generate report' }));
  await waitFor(() =>
    expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs', {
      definition: expect.objectContaining({
        period: 'this_quarter',
        start: '',
        end: '',
        metrics: ['requests', 'cost_nanousd'],
        top_n: { main: 5 },
        top_n_metric: 'cost_nanousd',
      }),
    }),
  );
});

it('drills into a row value as a new run and shows the way back', async () => {
  const get = mock.get.getMockImplementation()!;
  const frozen = { ...definition, period: 'custom', start: '2026-01-01T00:00:00Z', end: '2026-02-01T00:00:00Z' };
  const derived = {
    id: 'child',
    owner_user_id: 'me',
    status: 'queued',
    definition: { ...frozen, dimensions: ['user'], filters: { model: ['m1'] } },
    drill: {
      parent_run_id: 'root',
      root_run_id: 'root',
      root_name: 'Usage overview',
      path: [{ run_id: 'child', dimension: 'model', value: 'm1', label: 'Model One', next_dimension: 'user' }],
    },
    created_at: '2026-02-01T00:00:00Z',
    attempts: 0,
  };
  mock.get.mockImplementation(async (path) => {
    if (path === '/api/v1/reports/runs/root')
      return {
        run: { id: 'root', owner_user_id: 'me', status: 'complete', definition: frozen, result: { definition: frozen } },
      } as never;
    if (path === '/api/v1/reports/runs/child') return { run: derived } as never;
    return get(path);
  });
  mock.post.mockResolvedValue({ run: derived });
  const user = userEvent.setup();
  mount('/reports?run=root');
  // Not an administrator: no request-level link.
  await screen.findByRole('button', { name: 'Explore model' });
  expect(screen.queryByRole('link', { name: 'See requests' })).toBeNull();
  await user.click(screen.getByRole('button', { name: 'Drill by user' }));
  expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs/root/drill', {
    table: 'main',
    dimension: 'model',
    value: 'm1',
    next_dimension: 'user',
  });
  const crumbs = await screen.findByRole('navigation', { name: 'Drill-down path' });
  expect(crumbs.textContent).toContain('Usage overview');
  expect(crumbs.textContent).toContain('Model: Model One');
  await user.click(screen.getByRole('button', { name: 'Usage overview' }));
  await screen.findByRole('button', { name: 'Explore model' });
  expect(screen.queryByRole('navigation', { name: 'Drill-down path' })).toBeNull();
});

it('runs a drill level again with its breadcrumbs and filters', async () => {
  const get = mock.get.getMockImplementation()!;
  const frozen = { ...definition, period: 'custom', start: '2026-01-01T00:00:00Z', end: '2026-02-01T00:00:00Z' };
  const level = { ...frozen, dimensions: ['user'], filters: { model: ['m1'] } };
  const path = (runID: string) => ({
    parent_run_id: 'root',
    root_run_id: 'root',
    root_name: 'Usage overview',
    path: [{ run_id: runID, dimension: 'model', value: 'm1', label: 'Model One', next_dimension: 'user' }],
  });
  const child = {
    ...baseRun,
    id: 'child',
    status: 'complete',
    definition: level,
    result: { definition: level },
    drill: path('child'),
  };
  // The server's answers: Run again keeps the drill path; a plain new run of
  // the same definition would not.
  const again = { ...baseRun, id: 'again', status: 'queued', definition: level, drill: path('again') };
  const plain = { ...baseRun, id: 'plain', status: 'queued', definition: level };
  mock.get.mockImplementation(async (p) => {
    if (p === '/api/v1/reports/runs/child') return { run: child } as never;
    if (p === '/api/v1/reports/runs/again') return { run: again } as never;
    if (p === '/api/v1/reports/runs/plain') return { run: plain } as never;
    return get(p);
  });
  mock.post.mockImplementation(async (p) => {
    if (p === '/api/v1/reports/runs/child/rerun') return { run: again } as never;
    if (p === '/api/v1/reports/runs') return { run: plain } as never;
    throw new Error(`unexpected POST ${p}`);
  });
  const user = userEvent.setup();
  mount('/reports?run=child');
  expect((await screen.findByRole('navigation', { name: 'Drill-down path' })).textContent).toContain('Model: Model One');
  await user.click(screen.getByRole('button', { name: 'Run again' }));
  // The current drill level runs again, not a new top-level report.
  await waitFor(() => expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs/child/rerun', {}));
  expect(mock.post).not.toHaveBeenCalledWith('/api/v1/reports/runs', expect.anything());
  // The new run keeps the way back up.
  await waitFor(() => expect(screen.getByRole('status').textContent).toBe('Waiting in queue'));
  const crumbs = screen.getByRole('navigation', { name: 'Drill-down path' });
  expect(crumbs.textContent).toContain('Usage overview');
  expect(crumbs.textContent).toContain('Model: Model One');
  expect(crumbs.querySelector('button')?.textContent).toBe('Usage overview');
});

it("runs a saved report again with its current settings, not the old run's", async () => {
  const get = mock.get.getMockImplementation()!;
  const frozen = { ...definition, period: 'custom', start: '2026-01-01T00:00:00Z', end: '2026-02-01T00:00:00Z' };
  const old = { ...baseRun, id: 'old', report_id: 'r1', status: 'complete', definition: frozen, result: { definition: frozen } };
  // The owner edited the saved report after the run: a new name and filter.
  const current = { ...frozen, name: 'Chat usage', source_period: 'last_7_days', filters: { modality: ['chat'] } };
  const again = { ...baseRun, id: 'again', report_id: 'r1', status: 'queued', definition: current };
  mock.get.mockImplementation(async (p) => {
    if (p === '/api/v1/reports/runs/old') return { run: old } as never;
    if (p === '/api/v1/reports/runs/again') return { run: again } as never;
    return get(p);
  });
  mock.post.mockImplementation(async (p) => {
    if (p === '/api/v1/reports/runs/old/rerun')
      return { run: again, rerun: { source: 'saved_report', drill_dropped: false } } as never;
    throw new Error(`unexpected POST ${p}`);
  });
  const user = userEvent.setup();
  mount('/reports?run=old');
  await user.click(await screen.findByRole('button', { name: 'Run again' }));
  // The server picks the saved report's current settings; the SPA never
  // posts the old frozen definition as a new run.
  await waitFor(() => expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs/old/rerun', {}));
  expect(mock.post).not.toHaveBeenCalledWith('/api/v1/reports/runs', expect.anything());
  expect(await screen.findByRole('heading', { name: 'Chat usage' })).toBeTruthy();
  expect(screen.queryByRole('note')).toBeNull();
});

it('says why a drill level ran again as the whole report', async () => {
  const get = mock.get.getMockImplementation()!;
  const frozen = { ...definition, period: 'custom', start: '2026-01-01T00:00:00Z', end: '2026-02-01T00:00:00Z' };
  const level = { ...frozen, dimensions: ['user'], filters: { model: ['m1'] } };
  const child = {
    ...baseRun,
    id: 'child',
    status: 'complete',
    definition: level,
    result: { definition: level },
    drill: {
      parent_run_id: 'root',
      root_run_id: 'root',
      root_name: 'Usage overview',
      path: [{ run_id: 'child', dimension: 'model', value: 'm1', label: 'Model One', next_dimension: 'user' }],
    },
  };
  // The saved report no longer groups by model: the drill-down was dropped.
  const whole = { ...baseRun, id: 'whole', report_id: 'r1', status: 'queued', definition: { ...frozen, dimensions: ['team'] } };
  mock.get.mockImplementation(async (p) => {
    if (p === '/api/v1/reports/runs/child') return { run: child } as never;
    if (p === '/api/v1/reports/runs/whole') return { run: whole } as never;
    return get(p);
  });
  mock.post.mockImplementation(async (p) => {
    if (p === '/api/v1/reports/runs/child/rerun')
      return { run: whole, rerun: { source: 'saved_report', drill_dropped: true } } as never;
    throw new Error(`unexpected POST ${p}`);
  });
  const user = userEvent.setup();
  mount('/reports?run=child');
  await screen.findByRole('navigation', { name: 'Drill-down path' });
  await user.click(screen.getByRole('button', { name: 'Run again' }));
  expect((await screen.findByRole('note')).textContent).toBe(
    "This drill-down doesn't fit the saved report's current settings, so the whole report ran again with them.",
  );
  expect(screen.queryByRole('navigation', { name: 'Drill-down path' })).toBeNull();
});

it('administrators get a request log link from a report row', async () => {
  role = 'admin';
  const get = mock.get.getMockImplementation()!;
  const frozen = {
    ...definition,
    scope: 'organization',
    period: 'custom',
    start: '2026-01-01T00:00:00Z',
    end: '2026-02-01T00:00:00Z',
  };
  mock.get.mockImplementation(async (path) =>
    path === '/api/v1/reports/runs/org'
      ? ({
          run: {
            id: 'org',
            owner_user_id: 'me',
            status: 'complete',
            definition: frozen,
            result: { definition: frozen, start: frozen.start, end: frozen.end },
          },
        } as never)
      : get(path),
  );
  mount('/reports?run=org');
  const link = await screen.findByRole('link', { name: 'See requests' });
  const href = new URL(link.getAttribute('href')!, 'http://x');
  expect(href.pathname).toBe('/admin/requests');
  expect(href.searchParams.get('model_id')).toBe('m1');
  expect(href.searchParams.get('start')).toBe('2026-01-01T00:00:00.000Z');
  expect(href.searchParams.get('report')).toBe('Usage overview › Model: Model One');
});
it('duplicates a saved report as a new copy within the scope the person may use', async () => {
  const get = mock.get.getMockImplementation()!;
  const report = {
    id: 'shared1',
    owner_user_id: 'someone',
    shared: true,
    revision: 2,
    created_at: '',
    updated_at: '',
    definition: { ...definition, name: 'Team usage', scope: 'team', team_id: 't2' },
  };
  mock.get.mockImplementation(async (path) => (path === '/api/v1/reports' ? ({ reports: [report] } as never) : get(path)));
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Duplicate Team usage' }));
  expect((screen.getByRole('textbox', { name: 'Report name' }) as HTMLInputElement).value).toBe('Copy of Team usage');
  expect((screen.getByRole('combobox', { name: 'Scope' }) as HTMLSelectElement).value).toBe('self');
  expect(screen.getByText(/This copy covers only data you can report on/)).toBeTruthy();
  // Saving creates a new report rather than changing the original.
  mock.post.mockResolvedValue({ report: { ...report, id: 'new', owner_user_id: 'me' } } as never);
  await user.click(screen.getByRole('button', { name: 'Save report' }));
  await waitFor(() => expect(mock.post).toHaveBeenCalledWith('/api/v1/reports', expect.anything()));
  expect(mock.put).not.toHaveBeenCalled();
});
it('offers publishing to administrators only and lists organization templates in the gallery', async () => {
  const get = mock.get.getMockImplementation()!;
  const report = { id: 'r1', owner_user_id: 'me', shared: false, revision: 1, created_at: '', updated_at: '', definition };
  const org = {
    id: 'o1',
    name: 'Org usage review',
    question: 'How is the organization using models?',
    category: 'organization',
    version: 1,
    template: 'usage',
    sections: ['usage'],
    dimensions: ['model'],
    metrics: ['requests'],
    scope: 'organization',
    updated_at: '',
  };
  mock.get.mockImplementation(async (path) =>
    path === '/api/v1/reports'
      ? ({ reports: [report] } as never)
      : path === '/api/v1/reports/org-templates'
        ? ({ templates: [org] } as never)
        : get(path),
  );
  mount();
  expect(await screen.findByRole('article', { name: 'Org usage review' })).toBeTruthy();
  expect(screen.getByRole('heading', { name: /Organization templates/ })).toBeTruthy();
  expect(screen.queryByRole('button', { name: /as an organization template/ })).toBeNull();
  cleanup();
  role = 'admin';
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole('button', { name: 'Publish Usage overview as an organization template' }));
  expect(screen.getByRole('dialog', { name: 'Publish as organization template' })).toBeTruthy();
});
