import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../lib/api';
import { describeDelivery, emptyDelivery, shareDayChoices } from '../lib/reportDelivery';
import Reports from './Reports';

vi.mock('../lib/api', async (original) => ({
  ...(await original<typeof import('../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), del: vi.fn() },
}));
let role = 'user';
vi.mock('../app/session', () => ({
  useLocalOnly: () => false,
  useFIPSEdition: () => false,
  useMe: () => ({ id: 'me', role, timezone: 'UTC', teams: [{ id: 't1', name: 'Engineering', my_role: 'leader' }] }),
}));
vi.mock('./ReportResultView', () => ({ ReportResultView: () => <div>Completed result</div> }));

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
const catalog = { version: 1, templates: [definition], dimensions: [{ id: 'model', label: 'Model' }], metrics: [] };
const saved = { id: 'saved', owner_user_id: 'me', definition, revision: 1, shared: false };
const schedule = {
  id: 's1',
  report_id: 'saved',
  frequency: 'daily',
  timezone: 'UTC',
  at: '06:00',
  weekday: 1,
  monthday: 1,
  enabled: true,
  next_run_at: '2026-11-25T06:00:00Z',
};
const options = {
  email_enabled: true,
  email_formats: ['link', 'xlsx', 'csv'],
  webhooks: [{ id: 'h1', name: 'Finance channel', kind: 'slack' }],
  attachment_max_mb: 10,
  share_default_days: 7,
  share_max_days: 14,
  can_snapshot: false,
  pause_after_failures: 3,
};
const dana = { type: 'user', id: 'u2', name: 'Dana Diaz', detail: 'dana@example.com' };

const mock = vi.mocked(api);
type Routes = Record<string, unknown>;
/** Answers GETs by exact path (query string included) or path prefix ending in '*'. */
function serve(routes: Routes) {
  mock.get.mockImplementation(async (path: string) => {
    if (path in routes) return routes[path] as never;
    for (const [k, v] of Object.entries(routes)) if (k.endsWith('*') && path.startsWith(k.slice(0, -1))) return v as never;
    if (path.endsWith('/catalog')) return catalog as never;
    return { reports: [], runs: [], schedules: [], budgets: [] } as never;
  });
}
function mount(entry: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <Reports />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  role = 'user';
  vi.resetAllMocks();
  serve({});
});
afterEach(cleanup);

describe('schedule delivery', () => {
  it('picks recipients and channels and sends the delivery plan with the schedule', async () => {
    serve({
      '/api/v1/reports': { reports: [saved] },
      '/api/v1/reports/schedules': { schedules: [] },
      '/api/v1/reports/delivery-options': options,
      '/api/v1/reports/recipients?type=user*': { recipients: [dana] },
    });
    mock.post.mockResolvedValue({ schedule });
    const user = userEvent.setup();
    mount('/reports?tab=Schedules');
    await user.selectOptions(await screen.findByLabelText('Saved report'), 'saved');
    // Turning a way to tell people on without anyone to tell is refused before saving.
    await user.click(screen.getByRole('checkbox', { name: 'Tell them in the app' }));
    expect(screen.getByRole('note').textContent).toBe('Add at least one person, team or group to tell.');
    await user.click(screen.getByRole('button', { name: 'Create schedule' }));
    expect(await screen.findByText(/Add at least one person, team or group to tell, or turn off/)).toBeTruthy();
    expect(mock.post).not.toHaveBeenCalled();

    await user.type(screen.getByRole('combobox', { name: 'Add people' }), 'Dan');
    await user.click(await screen.findByRole('option', { name: /Dana Diaz/ }));
    expect(within(screen.getByRole('list', { name: 'Chosen recipients' })).getByText(/Dana Diaz/)).toBeTruthy();
    await user.click(screen.getByRole('checkbox', { name: 'Send an email' }));
    await user.selectOptions(screen.getByRole('combobox', { name: 'Email contents' }), 'csv');
    expect(screen.getByText('Files larger than 10 MB are sent as a link instead.')).toBeTruthy();
    await user.click(screen.getByRole('checkbox', { name: 'Finance channel' }));
    await user.click(screen.getByRole('button', { name: 'Create schedule' }));
    await waitFor(() =>
      expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/schedules', {
        report_id: 'saved',
        frequency: 'daily',
        timezone: 'UTC',
        at: '09:00',
        weekday: 1,
        monthday: 1,
        enabled: true,
        delivery: {
          recipients: [{ type: 'user', id: 'u2', name: 'Dana Diaz' }],
          in_app: true,
          email: true,
          email_format: 'csv',
          webhooks: ['h1'],
        },
      }),
    );
    expect(mock.get).toHaveBeenCalledWith('/api/v1/reports/recipients?type=user&q=Dan');
  });

  it('says email is not set up and keeps the email box off', async () => {
    serve({
      '/api/v1/reports': { reports: [saved] },
      '/api/v1/reports/delivery-options': { ...options, email_enabled: false, webhooks: [] },
    });
    mount('/reports?tab=Schedules');
    const email = (await screen.findByRole('checkbox', { name: 'Send an email' })) as HTMLInputElement;
    await waitFor(() => expect(email.disabled).toBe(true));
    expect(screen.getByText('Email is not set up on this server. An administrator can set it up.')).toBeTruthy();
    expect(screen.getByText(/No webhook destinations yet/)).toBeTruthy();
  });

  it('describes a saved plan in one line and leaves an unchanged plan out of the update', async () => {
    const plan = {
      recipients: [
        { type: 'user', id: 'u2', name: 'Dana Diaz' },
        { type: 'team', id: 't1', name: 'Engineering' },
      ],
      in_app: true,
      email: true,
      email_format: 'xlsx',
      webhooks: ['h1', 'gone'],
    };
    serve({
      '/api/v1/reports': { reports: [saved] },
      '/api/v1/reports/schedules': { schedules: [{ ...schedule, delivery: plan }] },
      '/api/v1/reports/delivery-options': options,
    });
    mock.put.mockResolvedValue({ schedule });
    const user = userEvent.setup();
    mount('/reports?tab=Schedules');
    expect(
      await screen.findByText(
        'Tells 2 recipients in the app and by email with an Excel file · Posts to Finance channel · Posts to a removed webhook',
      ),
    ).toBeTruthy();
    await user.click(screen.getByRole('button', { name: /^Edit/ }));
    expect(within(screen.getByRole('list', { name: 'Chosen recipients' })).getAllByRole('listitem')).toHaveLength(2);
    await user.click(screen.getByRole('button', { name: /Save schedule|Update schedule/ }));
    await waitFor(() => expect(mock.put).toHaveBeenCalled());
    expect(mock.put.mock.calls[0]?.[1]).not.toHaveProperty('delivery');
  });
});

describe('delivery history and pausing', () => {
  const history = {
    next_run_at: '2026-11-25T06:00:00Z',
    runs: [
      {
        run_id: 'r1',
        status: 'complete',
        error: '',
        created_at: '2026-11-24T06:00:00Z',
        completed_at: '2026-11-24T06:01:00Z',
        delivery_status: 'partial',
        deliveries: [
          { id: 'd1', channel: 'email', recipient_label: 'Dana Diaz', status: 'sent', attempts: 1, error: '', detail: '' },
          {
            id: 'd2',
            channel: 'webhook',
            recipient_label: 'Finance channel',
            status: 'failed',
            attempts: 3,
            error: 'The webhook answered HTTP 404',
            detail: '',
          },
          {
            id: 'd3',
            channel: 'webhook',
            recipient_label: 'Ops channel',
            status: 'pending',
            attempts: 1,
            next_attempt_at: '2026-11-24T06:05:00Z',
            error: 'The webhook could not be reached; it will be tried again',
            detail: '',
          },
          {
            id: 'd4',
            channel: 'email',
            recipient_label: 'Bob',
            status: 'no_access',
            attempts: 1,
            error: '',
            detail: 'Sent a short notice instead of the report.',
          },
          { id: 'd5', channel: 'in_app', recipient_label: 'Sam', status: 'pending', attempts: 0, error: '', detail: '' },
        ],
      },
      {
        run_id: 'r0',
        status: 'failed',
        error: 'The report took longer than the 10 minutes limit and was stopped.',
        created_at: '2026-11-23T06:00:00Z',
        completed_at: null,
        delivery_status: '',
        deliveries: [],
      },
    ],
  };

  it('lists each delivery with a plain status and sends a failed one again', async () => {
    serve({
      '/api/v1/reports': { reports: [saved] },
      '/api/v1/reports/schedules': { schedules: [schedule] },
      '/api/v1/reports/schedules/s1/history': history,
      '/api/v1/reports/runs/r1': { run: { id: 'r1', owner_user_id: 'me', definition, status: 'complete', result: {} } },
    });
    mock.post.mockResolvedValue({});
    const user = userEvent.setup();
    mount('/reports?tab=Schedules');
    await user.click(await screen.findByRole('button', { name: 'Show delivery history of Usage overview' }));
    const panel = await screen.findByLabelText('Delivery history of Usage overview');
    await within(panel).findByText('Some deliveries failed');
    for (const label of ['Sent', 'Failed', 'Trying again soon', 'Not sent: no access', 'Waiting to send'])
      expect(within(panel).getByText(label)).toBeTruthy();
    expect(within(panel).getByText('The webhook answered HTTP 404')).toBeTruthy();
    expect(within(panel).getByText(/it will be tried again Next try/)).toBeTruthy();
    expect(within(panel).getByText('Sent a short notice instead of the report.')).toBeTruthy();
    expect(within(panel).getByText('The report took longer than the 10 minutes limit and was stopped.')).toBeTruthy();
    // Only the failed delivery offers Send again.
    expect(within(panel).getAllByRole('button', { name: /^Send again/ })).toHaveLength(1);
    await user.click(within(panel).getByRole('button', { name: 'Send again to Finance channel' }));
    await waitFor(() => expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/deliveries/d2/resend', {}));
    await user.click(within(panel).getByRole('button', { name: 'Open report' }));
    expect(await screen.findByText('Completed result')).toBeTruthy();
  });

  it('shows why a schedule paused itself and resumes it', async () => {
    serve({
      '/api/v1/reports': { reports: [saved] },
      '/api/v1/reports/schedules': {
        schedules: [
          {
            ...schedule,
            next_run_at: null,
            consecutive_failures: 3,
            paused_at: '2026-11-24T06:02:00Z',
            paused_reason: 'Paused after 3 failed runs in a row. The last one took too long.',
          },
        ],
      },
    });
    mock.post.mockResolvedValue({});
    const user = userEvent.setup();
    mount('/reports?tab=Schedules');
    expect(await screen.findByText('Paused after 3 failed runs in a row. The last one took too long.')).toBeTruthy();
    expect(screen.getAllByText(/Paused after failures/).length).toBeGreaterThan(0);
    await user.click(screen.getByRole('button', { name: 'Resume Usage overview' }));
    await waitFor(() => expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/schedules/s1/resume', {}));
  });

  it('names the problem and offers Try again when Resume fails', async () => {
    serve({
      '/api/v1/reports': { reports: [saved] },
      '/api/v1/reports/schedules': { schedules: [{ ...schedule, paused_at: '2026-11-24T06:02:00Z', paused_reason: '' }] },
    });
    mock.post.mockRejectedValue(new Error('The saved report was deleted.'));
    const user = userEvent.setup();
    mount('/reports?tab=Schedules');
    expect(await screen.findByText('This schedule paused itself after repeated failures.')).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Resume Usage overview' }));
    expect(await screen.findByText('The saved report was deleted.')).toBeTruthy();
    expect((screen.getByRole('button', { name: 'Resume Usage overview' }) as HTMLButtonElement).disabled).toBe(false);
  });
});

describe('sharing a run', () => {
  const run = {
    id: 'r1',
    owner_user_id: 'me',
    definition,
    status: 'complete',
    created_at: '2026-11-24T10:00:00Z',
    result: {},
  };
  const existing = {
    id: 'sh1',
    run_id: 'r1',
    created_by: 'me',
    created_by_name: 'Me',
    target_type: 'team',
    target_id: 't1',
    target_name: 'Engineering',
    snapshot: false,
    expires_at: '2026-12-01T10:00:00Z',
    created_at: '2026-11-24T10:00:00Z',
    revoked_at: null,
  };

  it('lets an administrator share a snapshot with a person for a bounded number of days', async () => {
    role = 'admin';
    serve({
      '/api/v1/reports/runs/r1': { run },
      '/api/v1/reports/delivery-options': { ...options, can_snapshot: true },
      '/api/v1/reports/runs/r1/shares': { shares: [existing] },
      '/api/v1/reports/recipients?type=user*': { recipients: [dana] },
    });
    mock.post.mockResolvedValue({
      share: { ...existing, id: 'sh2', target_type: 'user', target_id: 'u2', target_name: 'Dana Diaz', snapshot: true },
    });
    const user = userEvent.setup();
    mount('/reports?run=r1');
    await screen.findByText('Completed result');
    await user.click(screen.getByRole('button', { name: 'Share' }));
    const sheet = await screen.findByRole('dialog', { name: 'Share this report' });
    const days = within(sheet).getByRole('combobox', { name: 'Available for' }) as HTMLSelectElement;
    await waitFor(() => expect([...days.options].map((o) => o.textContent)).toEqual(['1 day', '7 days', '14 days']));
    expect(days.value).toBe('7');
    const share = within(sheet).getByRole('button', { name: 'Share' }) as HTMLButtonElement;
    expect(share.disabled).toBe(true);
    await user.type(within(sheet).getByRole('combobox', { name: 'Person' }), 'Da');
    await user.click(await screen.findByRole('option', { name: /Dana Diaz/ }));
    await user.selectOptions(days, '14');
    await user.click(within(sheet).getByRole('checkbox', { name: /Share a snapshot/ }));
    await user.click(share);
    await waitFor(() =>
      expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs/r1/shares', {
        target_type: 'user',
        target_id: 'u2',
        days: 14,
        snapshot: true,
      }),
    );
    expect(await within(sheet).findByText(/^Shared with Dana Diaz until/)).toBeTruthy();
  });

  it('offers no snapshot to people who are not administrators and shares with everyone', async () => {
    serve({
      '/api/v1/reports/runs/r1': { run },
      '/api/v1/reports/delivery-options': options,
      '/api/v1/reports/runs/r1/shares': { shares: [] },
    });
    mock.post.mockResolvedValue({ share: { ...existing, target_type: 'organization', target_name: 'Everyone' } });
    const user = userEvent.setup();
    mount('/reports?run=r1');
    await user.click(await screen.findByRole('button', { name: 'Share' }));
    const sheet = await screen.findByRole('dialog', { name: 'Share this report' });
    expect(await within(sheet).findByText('Not shared yet.')).toBeTruthy();
    expect(within(sheet).queryByRole('checkbox', { name: /snapshot/i })).toBeNull();
    await user.click(within(sheet).getByRole('button', { name: 'Everyone' }));
    await user.click(within(sheet).getByRole('button', { name: 'Share' }));
    await waitFor(() =>
      expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs/r1/shares', {
        target_type: 'organization',
        target_id: '',
        days: 7,
        snapshot: false,
      }),
    );
  });

  it('stops sharing', async () => {
    serve({
      '/api/v1/reports/runs/r1': { run },
      '/api/v1/reports/delivery-options': options,
      '/api/v1/reports/runs/r1/shares': { shares: [existing] },
    });
    mock.del.mockResolvedValue(undefined);
    const user = userEvent.setup();
    mount('/reports?run=r1');
    await user.click(await screen.findByRole('button', { name: 'Share' }));
    const sheet = await screen.findByRole('dialog', { name: 'Share this report' });
    await user.click(await within(sheet).findByRole('button', { name: 'Stop sharing with Engineering' }));
    await waitFor(() => expect(mock.del).toHaveBeenCalledWith('/api/v1/reports/shares/sh1'));
    expect(await within(sheet).findByText('Sharing stopped.')).toBeTruthy();
  });

  it('hides Share from people who do not own the run', async () => {
    serve({ '/api/v1/reports/runs/r1': { run: { ...run, owner_user_id: 'someone' } } });
    mount('/reports?run=r1');
    await screen.findByText('Completed result');
    expect(screen.queryByRole('button', { name: 'Share' })).toBeNull();
  });

  it('tells a viewer who shared the run, until when, and that it is a snapshot', async () => {
    serve({
      '/api/v1/reports/runs/r1': {
        run: { ...run, owner_user_id: 'someone' },
        share: { ...existing, created_by_name: 'Olivia Owner', snapshot: true },
      },
    });
    mount('/reports?run=r1');
    const note = await screen.findByRole('note');
    expect(note.textContent).toMatch(/^Shared with you by Olivia Owner until Dec 1, 2026\./);
    expect(within(note).getByText('Snapshot')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Share' })).toBeNull();
  });
});

describe('shared with me', () => {
  it('lists runs shared with me in the library and opens one', async () => {
    serve({
      '/api/v1/reports/shared': {
        shares: [
          {
            id: 'sh9',
            run_id: 'r9',
            created_by: 'u3',
            created_by_name: 'Olivia Owner',
            target_type: 'user',
            target_id: 'me',
            target_name: 'Me',
            snapshot: false,
            expires_at: '2026-12-01T10:00:00Z',
            created_at: '2026-11-24T10:00:00Z',
            revoked_at: null,
            report_name: 'Weekly spend',
          },
        ],
      },
      '/api/v1/reports/runs/r9': { run: { id: 'r9', owner_user_id: 'u3', definition, status: 'complete', result: {} } },
    });
    const user = userEvent.setup();
    mount('/reports');
    const section = (await screen.findByRole('heading', { name: 'Shared with me' })).closest('section')!;
    expect(within(section).getByText('Weekly spend')).toBeTruthy();
    expect(within(section).getByText(/from Olivia Owner · until Dec 1, 2026/)).toBeTruthy();
    await user.click(within(section).getByRole('button', { name: 'Open Weekly spend from Olivia Owner' }));
    await waitFor(() => expect(mock.get).toHaveBeenCalledWith('/api/v1/reports/runs/r9'));
    expect(await screen.findByText('Completed result')).toBeTruthy();
  });

  it('stays out of the way when nothing is shared', async () => {
    mount('/reports');
    await screen.findByRole('heading', { name: 'Saved reports' });
    await waitFor(() => expect(mock.get).toHaveBeenCalledWith('/api/v1/reports/shared'));
    expect(screen.queryByRole('heading', { name: 'Shared with me' })).toBeNull();
  });
});

describe('delivery words', () => {
  it('keeps share lengths within the limit and describes plans plainly', () => {
    expect(shareDayChoices(7, 30)).toEqual([1, 7, 30]);
    expect(shareDayChoices(7, 14)).toEqual([1, 7, 14]);
    expect(shareDayChoices(3, 3)).toEqual([1, 3]);
    expect(describeDelivery(emptyDelivery())).toBe('Only you are told, in the app');
    expect(
      describeDelivery({ ...emptyDelivery(), recipients: [{ type: 'group', id: 'g' }], email: true, email_format: 'link' }),
    ).toBe('Tells 1 recipient by email');
  });
});
