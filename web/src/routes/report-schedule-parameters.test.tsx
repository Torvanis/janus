import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../lib/api';
import { describeParameterValues } from '../components/reports/ParameterPrompt';
import Reports from './Reports';

vi.mock('../lib/api', async (original) => ({
  ...(await original<typeof import('../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), del: vi.fn() },
}));
vi.mock('../app/session', () => ({
  useLocalOnly: () => false,
  useFIPSEdition: () => false,
  useMe: () => ({
    id: 'me',
    role: 'user',
    timezone: 'UTC',
    teams: [
      { id: 't1', name: 'Engineering', my_role: 'leader' },
      { id: 't2', name: 'Platform', my_role: 'leader' },
    ],
  }),
}));
vi.mock('./ReportResultView', () => ({ ReportResultView: () => <div>Completed result</div> }));

// A team report that asks for the team and the period each time it runs.
const definition = {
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
  parameters: ['team', 'period'],
};
const plain = { ...definition, name: 'Plain usage', scope: 'self', team_id: '', parameters: [] };
const catalog = { version: 1, templates: [definition], dimensions: [{ id: 'model', label: 'Model' }], metrics: [] };
const saved = { id: 'asks', owner_user_id: 'me', definition, revision: 1, shared: false };
const savedPlain = { id: 'plain', owner_user_id: 'me', definition: plain, revision: 1, shared: false };
const schedule = {
  id: 's1',
  report_id: 'asks',
  frequency: 'daily',
  timezone: 'UTC',
  at: '06:00',
  weekday: 1,
  monthday: 1,
  enabled: true,
  next_run_at: '2026-11-25T06:00:00Z',
  parameters: { team_id: 't2', period: 'previous_month' },
};
const options = {
  email_enabled: false,
  email_formats: ['link'],
  webhooks: [],
  attachment_max_mb: 10,
  share_default_days: 7,
  share_max_days: 14,
  can_snapshot: false,
  pause_after_failures: 3,
};

const mock = vi.mocked(api);
function serve(routes: Record<string, unknown>) {
  mock.get.mockImplementation(async (path: string) => {
    if (path in routes) return routes[path] as never;
    if (path.endsWith('/catalog')) return catalog as never;
    return { reports: [], runs: [], schedules: [], budgets: [] } as never;
  });
}
function mount() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={['/reports?tab=Schedules']}>
        <Reports />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  vi.resetAllMocks();
  serve({});
});
afterEach(cleanup);

describe('schedule answers to run-time questions', () => {
  it('asks the report questions and sends the answers with the schedule', async () => {
    serve({
      '/api/v1/reports': { reports: [saved, savedPlain] },
      '/api/v1/reports/schedules': { schedules: [] },
      '/api/v1/reports/delivery-options': options,
    });
    mock.post.mockResolvedValue({ schedule });
    const user = userEvent.setup();
    mount();
    // A report without questions shows none.
    await user.selectOptions(await screen.findByLabelText('Saved report'), 'plain');
    expect(screen.queryByRole('group', { name: 'Answers for every run' })).toBeNull();

    await user.selectOptions(screen.getByLabelText('Saved report'), 'asks');
    const answers = screen.getByRole('group', { name: 'Answers for every run' });
    // The saved report's own values are the starting answers.
    const team = within(answers).getByRole('combobox', { name: 'Team' }) as HTMLSelectElement;
    expect(team.value).toBe('t1');
    // A missing answer blocks saving and says what is needed.
    await user.selectOptions(team, '');
    expect(within(answers).getByText('Choose a team.')).toBeTruthy();
    expect((screen.getByRole('button', { name: 'Create schedule' }) as HTMLButtonElement).disabled).toBe(true);

    await user.selectOptions(team, 't2');
    await user.selectOptions(within(answers).getByRole('combobox', { name: 'Period' }), 'previous_month');
    await user.click(screen.getByRole('button', { name: 'Create schedule' }));
    await waitFor(() =>
      expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/schedules', {
        report_id: 'asks',
        frequency: 'daily',
        timezone: 'UTC',
        at: '09:00',
        weekday: 1,
        monthday: 1,
        enabled: true,
        parameters: { team_id: 't2', period: 'previous_month' },
      }),
    );
  });

  it('sends no parameters for a report that asks nothing', async () => {
    serve({
      '/api/v1/reports': { reports: [savedPlain] },
      '/api/v1/reports/schedules': { schedules: [] },
      '/api/v1/reports/delivery-options': options,
    });
    mock.post.mockResolvedValue({ schedule: { ...schedule, report_id: 'plain', parameters: undefined } });
    const user = userEvent.setup();
    mount();
    await user.selectOptions(await screen.findByLabelText('Saved report'), 'plain');
    await user.click(screen.getByRole('button', { name: 'Create schedule' }));
    await waitFor(() => expect(mock.post).toHaveBeenCalled());
    expect(mock.post.mock.calls[0]?.[1]).not.toHaveProperty('parameters');
  });

  it('shows bound answers in the list, edits them, and keeps them when pausing', async () => {
    serve({
      '/api/v1/reports': { reports: [saved] },
      '/api/v1/reports/schedules': { schedules: [schedule] },
      '/api/v1/reports/delivery-options': options,
    });
    mock.put.mockResolvedValue({ schedule });
    const user = userEvent.setup();
    mount();
    expect(await screen.findByText('Team: Platform · Period: Last month')).toBeTruthy();

    // Pausing from the list leaves the answers to the server (kept).
    await user.click(screen.getByRole('button', { name: 'Pause schedule' }));
    await waitFor(() => expect(mock.put).toHaveBeenCalledTimes(1));
    expect(mock.put.mock.calls[0]?.[1]).not.toHaveProperty('parameters');

    await user.click(screen.getByRole('button', { name: 'Edit schedule' }));
    const answers = screen.getByRole('group', { name: 'Answers for every run' });
    expect((within(answers).getByRole('combobox', { name: 'Team' }) as HTMLSelectElement).value).toBe('t2');
    await user.selectOptions(within(answers).getByRole('combobox', { name: 'Team' }), 't1');
    await user.click(screen.getByRole('button', { name: 'Update schedule' }));
    await waitFor(() => expect(mock.put).toHaveBeenCalledTimes(2));
    expect(mock.put.mock.calls[1]?.[0]).toBe('/api/v1/reports/schedules/s1');
    expect(mock.put.mock.calls[1]?.[1]).toMatchObject({ parameters: { team_id: 't1', period: 'previous_month' } });
  });

  it('says when a schedule paused because an answer is no longer allowed', async () => {
    const reason =
      "Paused because a question's answer is no longer allowed: the chosen team is not one the owner may report on. Change the schedule's answers, then resume.";
    serve({
      '/api/v1/reports': { reports: [saved] },
      '/api/v1/reports/schedules': {
        schedules: [{ ...schedule, paused_at: '2026-11-24T06:00:00Z', paused_reason: reason }],
      },
      '/api/v1/reports/delivery-options': options,
      '/api/v1/reports/schedules/s1/history': { schedule, next_run_at: null, runs: [] },
    });
    mount();
    expect((await screen.findAllByText('Paused: answers no longer allowed')).length).toBeGreaterThan(0);
    expect(screen.getByText(reason)).toBeTruthy();
    expect(screen.queryByText('Paused after failures')).toBeNull();
  });
});

describe('describeParameterValues', () => {
  const teams = [{ id: 't2', name: 'Platform' }];
  it('names each bound answer plainly', () => {
    expect(describeParameterValues({ parameters: ['team'] }, { team_id: 't2' }, teams)).toBe('Team: Platform');
    expect(describeParameterValues({ parameters: ['team'] }, { team_id: 'gone' }, teams)).toBe('Team: Unavailable team');
    expect(describeParameterValues({ parameters: ['model'] }, { models: ['a', 'b'] }, teams)).toBe('Models: a, b');
    expect(
      describeParameterValues(
        { parameters: ['period'] },
        { period: 'custom', start: '2026-10-01T00:00:00Z', end: '2026-11-01T00:00:00Z' },
        teams,
      ),
    ).toBe('Period: 2026-10-01 to 2026-11-01');
    expect(describeParameterValues({ parameters: [] }, { team_id: 't2' }, teams)).toBe('');
    expect(describeParameterValues({ parameters: ['team'] }, null, teams)).toBe('');
  });
});
