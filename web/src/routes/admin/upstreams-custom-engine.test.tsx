/**
 * Upstreams drawer for a custom engine upstream: the Models tab hosts the
 * model builder, and closing the drawer or switching to Settings while the
 * builder holds unsaved edits asks first (Leave / Keep editing).
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import type { Upstream } from '../../lib/types';
import { ToastProvider } from '../../components/ui';
import { UpstreamsPage } from './Upstreams';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return {
    ...actual,
    api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() },
  };
});

const mocked = vi.mocked(api);

const engine: Upstream = {
  id: 'up-e',
  name: 'Engine',
  adapter_type: 'custom_engine',
  base_url: 'http://engine:8000',
  api_key_mask: '',
  has_api_key: false,
  enabled: true,
  last_check_at: '2026-12-01T00:00:00Z',
  last_error: '',
  last_latency_ms: 10,
  model_count: 0,
  created_at: '2026-12-01T00:00:00Z',
};

const base = '/api/v1/admin/upstreams/up-e/custom-engine';

function renderDrawer() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ToastProvider>
        <MemoryRouter initialEntries={['/admin/upstreams/up-e']}>
          <Routes>
            <Route path="/admin/upstreams" element={<UpstreamsPage />} />
            <Route path="/admin/upstreams/:id" element={<UpstreamsPage />} />
          </Routes>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

const drawer = () => screen.getByRole('dialog', { name: 'Edit Engine' });

/** Opens the Models tab and starts a new model with an edited name. */
async function startEditing() {
  renderDrawer();
  await screen.findByRole('dialog', { name: 'Edit Engine' });
  await userEvent.click(within(drawer()).getByRole('button', { name: 'Models' }));
  await userEvent.click(await screen.findByRole('button', { name: 'Add model' }));
  await userEvent.type(await screen.findByRole('combobox', { name: 'Engine model name' }), 'flux');
}

const leaveDialog = () => screen.queryByRole('dialog', { name: 'Leave without saving?' });

describe('Upstreams drawer: custom engine Models tab', () => {
  beforeEach(() => {
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    mocked.get.mockImplementation((path: string) => {
      if (path.startsWith('/api/v1/admin/upstreams?') || path === '/api/v1/admin/upstreams') {
        return Promise.resolve({ upstreams: [engine], adapter_types: ['custom_engine'] });
      }
      if (path === '/api/v1/admin/models?upstream_id=up-e') return Promise.resolve({ models: [], counts: {}, modalities: [] });
      if (path === '/api/v1/admin/certificates') return Promise.resolve({ untrusted_tls_available: false });
      if (path === `${base}/models`) return Promise.resolve({ models: [] });
      if (path === `${base}/engine-models`) return Promise.resolve({ models: [], message: '' });
      if (path === '/api/v1/admin/custom-engine/presets') return Promise.resolve([]);
      return Promise.reject(new Error(`unexpected GET ${path}`));
    });
  });
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    vi.clearAllMocks();
  });

  it('shows a Models tab for a custom engine upstream that opens the model builder', async () => {
    renderDrawer();
    await screen.findByRole('dialog', { name: 'Edit Engine' });
    const tabs = within(drawer()).getByRole('navigation');
    expect(within(tabs).getByRole('button', { name: 'Settings' })).toBeTruthy();
    await userEvent.click(within(tabs).getByRole('button', { name: 'Models' }));
    expect(await screen.findByRole('button', { name: 'Add model' })).toBeTruthy();
  });

  it('asks before switching to Settings; Keep editing keeps the edits, Leave switches', async () => {
    await startEditing();
    await userEvent.click(within(drawer()).getByRole('button', { name: 'Settings' }));

    const dialog = await screen.findByRole('dialog', { name: 'Leave without saving?' });
    expect(within(dialog).getByText('Your changes to flux will be lost.')).toBeTruthy();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Keep editing' }));
    await waitFor(() => expect(leaveDialog()).toBeNull());
    expect((screen.getByRole('combobox', { name: 'Engine model name' }) as HTMLInputElement).value).toBe('flux');

    await userEvent.click(within(drawer()).getByRole('button', { name: 'Settings' }));
    await userEvent.click(
      within(await screen.findByRole('dialog', { name: 'Leave without saving?' })).getByRole('button', { name: 'Leave' }),
    );
    await waitFor(() => expect(leaveDialog()).toBeNull());
    expect(screen.queryByRole('combobox', { name: 'Engine model name' })).toBeNull();
    expect(within(drawer()).getByRole('button', { name: 'Settings' }).getAttribute('aria-current')).toBe('page');
  });

  it('asks before closing the drawer with Escape or ×; Leave closes it', async () => {
    await startEditing();
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(await screen.findByRole('dialog', { name: 'Leave without saving?' })).toBeTruthy();
    expect(drawer()).toBeTruthy();
    // Escape on the dialog closes only the dialog.
    fireEvent.keyDown(window, { key: 'Escape' });
    await waitFor(() => expect(leaveDialog()).toBeNull());
    expect(drawer()).toBeTruthy();

    await userEvent.click(within(drawer()).getByRole('button', { name: 'Close panel' }));
    await userEvent.click(
      within(await screen.findByRole('dialog', { name: 'Leave without saving?' })).getByRole('button', { name: 'Leave' }),
    );
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Edit Engine' })).toBeNull());
  });

  it('closes without asking when the builder has no edits', async () => {
    renderDrawer();
    await screen.findByRole('dialog', { name: 'Edit Engine' });
    await userEvent.click(within(drawer()).getByRole('button', { name: 'Models' }));
    await userEvent.click(await screen.findByRole('button', { name: 'Add model' }));
    await screen.findByRole('combobox', { name: 'Engine model name' });
    await userEvent.click(within(drawer()).getByRole('button', { name: 'Close panel' }));
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Edit Engine' })).toBeNull());
    expect(leaveDialog()).toBeNull();
  });
});
