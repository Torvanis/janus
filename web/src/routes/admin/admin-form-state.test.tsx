/**
 * Admin forms start from what is stored every time they open: nothing typed
 * and canceled comes back, and nothing typed for one item reaches another.
 */
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import type { Model, Upstream } from '../../lib/types';
import { ToastProvider } from '../../components/ui';
import { ManagedModelsPage } from './ManagedModels';
import { RateCardDialog } from './RateCardDialog';
import { UpstreamsPage } from './Upstreams';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

const client = () => new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
function page(path: string, routes: Record<string, React.ReactNode>) {
  return render(
    <QueryClientProvider client={client()}>
      <ToastProvider>
        <MemoryRouter initialEntries={[path]}>
          <Routes>
            {Object.entries(routes).map(([p, el]) => (
              <Route key={p} path={p} element={el} />
            ))}
          </Routes>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  cleanup();
  vi.clearAllMocks();
  mocked.patch.mockResolvedValue({});
});

const alias = (id: string, name: string, description: string) => ({
  id,
  name,
  description,
  status: 'enabled',
  kind: 'alias',
  target_model_id: 'm-1',
  target_model_name: 'small',
  target_public_name: 'small',
  target_upstream_name: 'local',
  modalities: ['text'],
  fallback_model_id: '',
  fallback_triggers: [],
  grant_count: 0,
  updated_at: '2026-09-01T00:00:00Z',
  spend_30d_usd: 0,
  requests_30d: 0,
  tokens_in_30d: 0,
  tokens_out_30d: 0,
  distinct_principals_30d: 0,
});

describe('managed model form', () => {
  beforeEach(() => {
    mocked.get.mockImplementation((async (path: string) =>
      path.startsWith('/api/v1/admin/managed-models')
        ? { managed_models: [alias('a', 'alias-a', 'First'), alias('b', 'alias-b', 'Second')], total_count: 2 }
        : { models: [{ id: 'm-1', name: 'small', status: 'enabled', upstream_name: 'local' }] }) as never);
  });
  const edit = async (name: string) => {
    const row = (await screen.findByText(name)).closest('tr')!;
    await userEvent.click(within(row).getByRole('button', { name: 'Edit' }));
    return within(await screen.findByRole('dialog'));
  };

  it('never saves what was typed for one alias onto the next', async () => {
    page('/', { '/': <ManagedModelsPage /> });
    let form = await edit('alias-a');
    await userEvent.type(form.getByLabelText(/^Name/), '-renamed');
    await userEvent.type(form.getByLabelText(/^Description/), ' changed');
    await userEvent.click(form.getByRole('button', { name: 'Cancel' }));
    form = await edit('alias-b');
    await userEvent.click(form.getByRole('button', { name: 'Save' }));
    await waitFor(() =>
      expect(mocked.patch).toHaveBeenCalledWith(
        '/api/v1/admin/managed-models/b',
        expect.objectContaining({ name: 'alias-b', description: 'Second' }),
      ),
    );
  });

  it('clears a description', async () => {
    page('/', { '/': <ManagedModelsPage /> });
    const form = await edit('alias-a');
    await userEvent.clear(form.getByLabelText(/^Description/));
    await userEvent.click(form.getByRole('button', { name: 'Save' }));
    await waitFor(() =>
      expect(mocked.patch).toHaveBeenCalledWith('/api/v1/admin/managed-models/a', expect.objectContaining({ description: '' })),
    );
  });
});

describe('rate card form', () => {
  const model = (usdIn: number) =>
    ({
      id: 'm-1',
      name: 'beta-small',
      adapter_type: 'openai',
      upstream_name: 'OpenAI',
      rate_in_nanousd: usdIn * 1e9,
      rate_out_nanousd: 2e9,
      rate_cached_nanousd: 0,
      rate_cache_write_5m_nanousd: 0,
      rate_cache_write_1h_nanousd: 0,
    }) as Model;

  it('shows the current price when the same model is opened again', () => {
    const qc = client();
    const ui = (m: Model | null) => (
      <QueryClientProvider client={qc}>
        <ToastProvider>
          <RateCardDialog model={m} onClose={() => {}} onSaved={() => {}} />
        </ToastProvider>
      </QueryClientProvider>
    );
    const input = () => screen.getByLabelText(/^Input — USD per million tokens/) as HTMLInputElement;
    const { rerender } = render(ui(model(1)));
    expect(input().value).toBe('1');
    rerender(ui(null));
    rerender(ui(model(9)));
    expect(input().value).toBe('9');
  });
});

describe('upstream form', () => {
  it('forgets canceled edits and a typed API key', async () => {
    const upstream = {
      id: 'up-1',
      name: 'Anthropic',
      adapter_type: 'anthropic',
      base_url: 'https://api.anthropic.example',
      api_key_mask: '',
      has_api_key: true,
      enabled: true,
      model_count: 0,
    } as Upstream;
    mocked.get.mockImplementation((async (path: string) => {
      if (path === '/api/v1/admin/upstreams') return { upstreams: [upstream], adapter_types: ['anthropic'] };
      if (path.startsWith('/api/v1/admin/models')) return { models: [], counts: {}, modalities: [] };
      return {};
    }) as never);
    page('/admin/upstreams/up-1', { '/admin/upstreams': <UpstreamsPage />, '/admin/upstreams/:id': <UpstreamsPage /> });
    const key = () => screen.getByRole('dialog').querySelector('input[type=password]') as HTMLInputElement;
    const name = () => within(screen.getByRole('dialog')).getByLabelText(/^Name/) as HTMLInputElement;
    await screen.findByRole('dialog');
    await userEvent.type(name(), ' draft');
    await userEvent.type(key(), 'sk-typed');
    await userEvent.click(screen.getByRole('button', { name: 'Close panel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await userEvent.click(screen.getByRole('button', { name: 'Edit' }));
    await screen.findByRole('dialog');
    expect(name().value).toBe('Anthropic');
    expect(key().value).toBe('');
  });
});
