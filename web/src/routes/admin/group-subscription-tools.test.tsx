import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import AdminRoutes from './AdminRoutes';
import { api } from '../../lib/api';
import { ToastProvider } from '../../components/ui';

vi.mock('../../app/session', () => ({
  useSession: () => ({ me: { id: 'me', role: 'admin' }, refresh: vi.fn() }),
  useMe: () => ({ id: 'me', role: 'admin' }),
  useLocalOnly: () => false,
  useLicensed: () => true,
  useDefaultMetric: () => 'tokens',
}));
vi.mock('../../lib/api', async (original) => ({
  ...(await original<typeof import('../../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() },
}));

let groups: Array<Record<string, unknown>>;
beforeEach(() => {
  groups = [
    { id: 'g1', name: 'Contractors', from_idp: false, member_count: 3, subscription_tools: 'allow' },
    { id: 'g2', name: 'idp-students', from_idp: true, member_count: 9, subscription_tools: 'block' },
  ];
  vi.mocked(api.get).mockImplementation(async (url) => {
    if (url === '/api/v1/admin/groups') return { groups } as never;
    if (url === '/api/v1/admin/admin-groups') return { admin_groups: [], env_admin_groups: [] } as never;
    if (url === '/api/v1/admin/teams' || url === '/api/v1/teams') return { teams: [] } as never;
    if (url === '/api/v1/team-requests') return { requests: [] } as never;
    if (url.startsWith('/api/v1/admin/users')) return { users: [], has_more: false } as never;
    throw new Error(`Unexpected GET ${url}`);
  });
  vi.mocked(api.patch).mockImplementation(async (url, body) => {
    const id = String(url).split('/').pop();
    groups = groups.map((g) => (g.id === id ? { ...g, ...(body as object) } : g));
    return { id, updated: true } as never;
  });
});
afterEach(() => {
  cleanup();
  vi.resetAllMocks();
});

function mount(path: string) {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <ToastProvider>
        <MemoryRouter initialEntries={[path]}>
          <Routes>
            <Route path="/admin/*" element={<AdminRoutes />} />
          </Routes>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

it('shows each group’s subscription AI tools rule with one line of help', async () => {
  mount('/admin/users?tab=groups');
  const contractors = await screen.findByRole('combobox', { name: 'Subscription AI tools for Contractors' });
  expect((contractors as HTMLSelectElement).value).toBe('allow');
  const students = screen.getByRole('combobox', { name: 'Subscription AI tools for idp-students' });
  // Identity-provider groups get the setting too (it is Janus policy, not membership).
  expect((students as HTMLSelectElement).value).toBe('block');
  expect(screen.getByRole('columnheader', { name: 'Subscription AI tools' })).toBeTruthy();
  expect(screen.getAllByText('Blocked')).toHaveLength(1);
  expect(screen.getByText(/Block stops all of a member’s requests and points them to Janus Chat/)).toBeTruthy();
  expect(screen.getByText(/Child Safety always blocks them/)).toBeTruthy();
});

it('saves a change through the groups API and confirms it', async () => {
  mount('/admin/users?tab=groups');
  const contractors = await screen.findByRole('combobox', { name: 'Subscription AI tools for Contractors' });
  fireEvent.change(contractors, { target: { value: 'block' } });
  await waitFor(() => expect(api.patch).toHaveBeenCalledWith('/api/v1/admin/groups/g1', { subscription_tools: 'block' }));
  await screen.findByText('Subscription AI tools blocked for Contractors.');
  await waitFor(() => expect(screen.getAllByText('Blocked')).toHaveLength(2));
});
