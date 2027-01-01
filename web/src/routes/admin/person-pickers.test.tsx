/**
 * Grants, quotas and rate limits find a person by searching on the server, so
 * somebody past the first page of the directory can be chosen too.
 */
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import { ToastProvider } from '../../components/ui';
import { GrantsPage } from './Grants';
import { AdminQuotasPage } from './Quotas';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

beforeEach(() => {
  vi.clearAllMocks();
  mocked.post.mockResolvedValue({});
  mocked.get.mockImplementation((async (path: string) => {
    const url = new URL(path, 'http://x');
    if (url.pathname === '/api/v1/admin/users') {
      // The first page never holds her; only a search does.
      const zoe = [{ id: 'u-215', name: 'Zoe Last', email: 'zoe@example.com' }];
      return { users: url.searchParams.get('search')?.toLowerCase().startsWith('zoe') ? zoe : [] };
    }
    if (url.pathname === '/api/v1/admin/models')
      return { models: [{ id: 'm-1', name: 'small', status: 'enabled', upstream_name: 'x' }] };
    if (url.pathname === '/api/v1/admin/managed-models') return { managed_models: [] };
    if (url.pathname === '/api/v1/admin/quotas') return { quotas: [], metrics: [], windows: [] };
    if (url.pathname === '/api/v1/admin/rate-limits') return { rules: [], enforcement_enabled: true };
    return { grants: [], groups: [], teams: [], service_tokens: [] };
  }) as never);
});
afterEach(cleanup);

function open(node: React.ReactNode) {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <ToastProvider>
        <MemoryRouter>{node}</MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}
const start = async (button: string) => {
  await userEvent.click((await screen.findAllByRole('button', { name: button }))[0]!);
  return within(await screen.findByRole('dialog'));
};
const pickZoe = async (dialog: ReturnType<typeof within>) => {
  await userEvent.type(dialog.getByRole('combobox', { name: 'Person' }), 'zoe');
  await userEvent.click(await dialog.findByRole('option', { name: /Zoe Last/ }));
};

it('grants a model to a person beyond the first page', async () => {
  open(<GrantsPage />);
  const dialog = await start('Grant access');
  await userEvent.selectOptions(dialog.getByRole('listbox'), ['model:m-1']);
  await userEvent.selectOptions(dialog.getAllByRole('combobox')[0]!, 'user');
  await pickZoe(dialog);
  await userEvent.click(dialog.getByRole('button', { name: 'Grant access' }));
  await waitFor(() =>
    expect(mocked.post).toHaveBeenCalledWith(
      '/api/v1/admin/grants',
      expect.objectContaining({ grantee_type: 'user', grantee_id: 'u-215' }),
    ),
  );
});

it('sets a quota for a person beyond the first page', async () => {
  open(<AdminQuotasPage />);
  const dialog = await start('New quota');
  await pickZoe(dialog);
  await userEvent.click(dialog.getByRole('button', { name: 'Create quota' }));
  await waitFor(() =>
    expect(mocked.post).toHaveBeenCalledWith('/api/v1/admin/quotas', expect.objectContaining({ subject_id: 'u-215' })),
  );
});

it('limits one person, and never everybody because a typed name was not picked', async () => {
  open(<AdminQuotasPage />);
  const dialog = await start('New rate limit');
  await userEvent.selectOptions(dialog.getAllByRole('combobox')[1]!, 'one');
  await userEvent.type(dialog.getByRole('combobox', { name: 'Person' }), 'zo');
  const create = dialog.getByRole('button', { name: 'Create rate limit' }) as HTMLButtonElement;
  expect(create.disabled).toBe(true);
  await userEvent.clear(dialog.getByRole('combobox', { name: 'Person' }));
  await pickZoe(dialog);
  await userEvent.click(create);
  await waitFor(() =>
    expect(mocked.post).toHaveBeenCalledWith(
      '/api/v1/admin/rate-limits',
      expect.objectContaining({ subject_type: 'user', subject_id: 'u-215' }),
    ),
  );
});
