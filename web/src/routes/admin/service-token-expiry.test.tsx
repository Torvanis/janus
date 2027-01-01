/**
 * The expiry of a service token: a rename never touches it, removing it takes
 * the "Never expires" box, and a chosen day lasts until it ends where the
 * administrator is. The one-time value is only "Copied" when it was.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import { ToastProvider } from '../../components/ui';
import { endOfLocalDay } from '../../lib/format';
import { ServiceTokensPage } from './ServiceTokens';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

const token = {
  id: 'st-1',
  name: 'nightly',
  description: 'Batch job',
  prefix: 'janus_svc_x',
  created_by_user_id: 'u-1',
  created_at: '2026-01-01T00:00:00Z',
  last_used_at: '',
  expires_at: '2099-01-31T15:30:00Z',
  revoked_at: '',
  status: 'active',
  grant_count: 0,
  spend_30d_usd: 0,
  requests_30d: 0,
  tokens_in_30d: 0,
  tokens_out_30d: 0,
  errors_30d: 0,
  top_model_30d: '',
  model_count_30d: 0,
};

function open(path: string, expiresAt = token.expires_at) {
  const row = { ...token, expires_at: expiresAt };
  mocked.get.mockImplementation((async (p: string) =>
    p.endsWith('/st-1') ? { service_token: row, grants: [] } : { service_tokens: [row], total_count: 1 }) as never);
  return render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <ToastProvider>
        <MemoryRouter initialEntries={[path]}>
          <Routes>
            <Route path="/admin/service-tokens" element={<ServiceTokensPage />} />
            <Route path="/admin/service-tokens/:id" element={<ServiceTokensPage />} />
          </Routes>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}
const dialog = async () => within(await screen.findByRole('dialog'));
const saved = async () => {
  await waitFor(() => expect(mocked.patch).toHaveBeenCalled());
  expect(mocked.patch.mock.calls[0]![0]).toBe('/api/v1/admin/service-tokens/st-1');
  return mocked.patch.mock.calls[0]![1];
};

beforeEach(() => {
  vi.clearAllMocks();
  mocked.patch.mockResolvedValue({});
});
afterEach(() => {
  cleanup();
  vi.unstubAllEnvs();
  vi.unstubAllGlobals();
});

describe('editing a service token', () => {
  it('shows the expiry and leaves it out of a rename', async () => {
    open('/admin/service-tokens/st-1');
    const form = await dialog();
    expect(form.getByText(/Stops working .*2099/)).toBeTruthy();
    fireEvent.change(form.getByLabelText(/^Name/), { target: { value: 'nightly-2' } });
    fireEvent.click(form.getByRole('button', { name: 'Save' }));
    expect(await saved()).toEqual({ name: 'nightly-2', description: 'Batch job' });
  });

  it('removes the expiry only through "Never expires", and says so first', async () => {
    open('/admin/service-tokens/st-1');
    const form = await dialog();
    fireEvent.change(form.getByLabelText('Expires', { selector: 'input' }), { target: { value: '' } });
    expect((form.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(form.getByLabelText('Never expires'));
    expect(form.getByText(/Saving removes the expiry/)).toBeTruthy();
    fireEvent.click(form.getByRole('button', { name: 'Save' }));
    expect(await saved()).toMatchObject({ expires_at: '' });
  });

  it.each(['', '0001-01-01T00:00:00Z'])('puts a date back on a token that lost it (%j)', async (none) => {
    open('/admin/service-tokens/st-1', none);
    const form = await dialog();
    fireEvent.click(form.getByLabelText('Never expires'));
    fireEvent.change(form.getByLabelText('Expires', { selector: 'input' }), { target: { value: '2099-03-01' } });
    fireEvent.click(form.getByRole('button', { name: 'Save' }));
    expect(await saved()).toMatchObject({ expires_at: endOfLocalDay('2099-03-01') });
  });
});

describe('issuing a service token', () => {
  const issue = async (expires = '') => {
    mocked.post.mockResolvedValue({ value: 'janus_svc_secret', service_token: token });
    open('/admin/service-tokens');
    fireEvent.click(await screen.findByRole('button', { name: 'Issue token' }));
    const form = await dialog();
    fireEvent.change(form.getByLabelText(/^Name/), { target: { value: 'nightly' } });
    fireEvent.change(form.getByLabelText(/^Expires/), { target: { value: expires } });
    fireEvent.click(form.getByRole('button', { name: 'Issue token' }));
    await screen.findByText('janus_svc_secret');
  };

  it('works until the end of the chosen day where the administrator is', async () => {
    vi.stubEnv('TZ', 'America/New_York');
    await issue('2027-01-31');
    expect(mocked.post.mock.calls[0]![1]).toMatchObject({ expires_at: '2027-02-01T04:59:59.000Z' });
  });

  it('says "Copied" only when the value was copied', async () => {
    // Plain http: no clipboard API. First the fallback fails too, then it works.
    vi.stubGlobal('navigator', { ...navigator, clipboard: undefined });
    const exec = vi.fn(() => false);
    Object.defineProperty(document, 'execCommand', { value: exec, configurable: true });
    await issue();
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }));
    expect(await screen.findByText(/did not allow the copy/)).toBeTruthy();
    expect(screen.queryByText(/Copied/)).toBeNull();
    exec.mockReturnValue(true);
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }));
    expect(await screen.findByText('✓ Copied')).toBeTruthy();
    expect(exec).toHaveBeenCalledWith('copy');
  });
});
