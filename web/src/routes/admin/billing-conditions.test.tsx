import { beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import type { Model, Upstream, UsageEvent } from '../../lib/types';
import { ToastProvider } from '../../components/ui';
import { UpstreamsPage } from './Upstreams';
import { ModelDrawer } from './ModelDrawer';
import { RequestDetail } from '../shared';
import { conditionErrors, conditionsPatch, sameConditions } from './BillingConditionsFields';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return {
    ...actual,
    api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() },
  };
});
vi.mock('../../app/session', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../app/session')>()),
  useLocalOnly: () => false,
}));

const mocked = vi.mocked(api);

const upstream: Upstream = {
  id: 'up-1',
  name: 'OpenAI private',
  adapter_type: 'openai_compatible',
  base_url: 'https://api.openai.example',
  api_key_mask: 'sk-…cdef',
  has_api_key: true,
  enabled: true,
  last_check_at: '2026-12-01T00:00:00Z',
  last_error: '',
  last_latency_ms: 42,
  model_count: 0,
  created_at: '2026-12-01T00:00:00Z',
  billing_conditions: { tier: 'spot' },
};

const model = {
  id: 'm-1',
  upstream_id: 'up-1',
  upstream_name: 'OpenAI private',
  adapter_type: 'openai_compatible',
  name: 'gpt-x',
  display_name: '',
  status: 'enabled',
  modalities: ['chat'],
  rate_in_nanousd: 1e9,
  rate_out_nanousd: 2e9,
  rate_cached_nanousd: 0,
  rate_cache_write_5m_nanousd: 0,
  rate_cache_write_1h_nanousd: 0,
  context_window: 0,
  rate_effective_from: '2026-12-01T00:00:00Z',
  discovered_at: '2026-12-01T00:00:00Z',
  grant_count: 0,
} as unknown as Model;

function client() {
  return new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
}

beforeEach(() => {
  cleanup();
  vi.clearAllMocks();
  mocked.get.mockImplementation((path: string) => {
    if (path === '/api/v1/admin/upstreams')
      return Promise.resolve({ upstreams: [upstream], adapter_types: ['openai_compatible'] });
    if (path.startsWith('/api/v1/admin/models')) return Promise.resolve({ models: [], counts: {}, modalities: [] });
    return Promise.reject(new Error(`unexpected GET ${path}`));
  });
  mocked.put.mockResolvedValue({ upstream });
  mocked.patch.mockResolvedValue({ model });
});

describe('billing conditions grammar', () => {
  it('lower-cases, drops blanks and refuses what the server refuses', () => {
    expect(conditionsPatch({ tier: ' Private ', geo: '' })).toEqual({ tier: 'private' });
    expect(conditionErrors({ tier: 'private inference', geo: '-us' })).toEqual({
      tier: expect.any(String),
      geo: expect.any(String),
    });
    expect(sameConditions({ tier: 'SPOT', geo: '' }, { tier: 'spot' })).toBe(true);
    expect(sameConditions({ tier: '', geo: '' }, undefined)).toBe(true);
  });
});

describe('Upstream drawer: Billing conditions', () => {
  function renderUpstream() {
    return render(
      <QueryClientProvider client={client()}>
        <ToastProvider>
          <MemoryRouter initialEntries={['/admin/upstreams/up-1']}>
            <Routes>
              <Route path="/admin/upstreams" element={<UpstreamsPage />} />
              <Route path="/admin/upstreams/:id" element={<UpstreamsPage />} />
            </Routes>
          </MemoryRouter>
        </ToastProvider>
      </QueryClientProvider>,
    );
  }

  it('shows the saved conditions with plain help and saves a change', async () => {
    renderUpstream();
    const drawer = await screen.findByRole('dialog', { name: 'Edit OpenAI private' });
    expect(within(drawer).getByText('Billing conditions')).toBeTruthy();
    expect(
      within(drawer).getByText(/Use when this account is billed differently, e\.g\. Spot, Private Inference or a US-only region/),
    ).toBeTruthy();
    const tier = within(drawer).getByLabelText('Service tier', { selector: 'input' }) as HTMLInputElement;
    expect(tier.value).toBe('spot');
    const user = userEvent.setup();
    await user.clear(tier);
    await user.type(tier, 'Private');
    await user.type(within(drawer).getByLabelText('Region', { selector: 'input' }), 'us');
    await user.click(within(drawer).getByRole('button', { name: 'Save changes' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const [path, body] = mocked.put.mock.calls[0] as [string, Record<string, unknown>];
    expect(path).toBe('/api/v1/admin/upstreams/up-1');
    expect(body.billing_conditions).toEqual({ tier: 'private', geo: 'us' });
  });

  it('refuses a malformed value inline without a request', async () => {
    renderUpstream();
    const drawer = await screen.findByRole('dialog', { name: 'Edit OpenAI private' });
    const user = userEvent.setup();
    const tier = within(drawer).getByLabelText('Service tier', { selector: 'input' });
    await user.clear(tier);
    await user.type(tier, 'private inference');
    await user.click(within(drawer).getByRole('button', { name: 'Save changes' }));
    expect(await within(drawer).findByText(/Use lower-case letters, digits/)).toBeTruthy();
    expect(mocked.put).not.toHaveBeenCalled();
  });

  it('leaves the conditions out of the request when they did not change', async () => {
    renderUpstream();
    const drawer = await screen.findByRole('dialog', { name: 'Edit OpenAI private' });
    const user = userEvent.setup();
    const name = within(drawer).getAllByRole('textbox')[0]!;
    await user.type(name, ' 2');
    await user.click(within(drawer).getByRole('button', { name: 'Save changes' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const body = mocked.put.mock.calls[0]![1] as Record<string, unknown>;
    expect('billing_conditions' in body).toBe(false);
  });
});

describe('Model drawer: Billing conditions', () => {
  it('saves the model override, and an empty form clears it', async () => {
    const { unmount } = render(
      <QueryClientProvider client={client()}>
        <ToastProvider>
          <MemoryRouter>
            <ModelDrawer model={model} onClose={() => undefined} onSaved={() => undefined} />
          </MemoryRouter>
        </ToastProvider>
      </QueryClientProvider>,
    );
    expect(screen.getByText(/Overrides the upstream's billing conditions for this model/)).toBeTruthy();
    const user = userEvent.setup();
    await user.type(screen.getByLabelText('Region', { selector: 'input' }), 'us');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.patch).toHaveBeenCalled());
    expect(mocked.patch.mock.calls[0]).toEqual(['/api/v1/admin/models/m-1', { billing_conditions: { geo: 'us' } }]);
    unmount();

    cleanup();
    mocked.patch.mockClear();
    render(
      <QueryClientProvider client={client()}>
        <ToastProvider>
          <MemoryRouter>
            <ModelDrawer
              model={{ ...model, billing_conditions: { geo: 'us' } }}
              onClose={() => undefined}
              onSaved={() => undefined}
            />
          </MemoryRouter>
        </ToastProvider>
      </QueryClientProvider>,
    );
    await user.clear(screen.getByLabelText('Region', { selector: 'input' }));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.patch).toHaveBeenCalled());
    expect(mocked.patch.mock.calls[0]![1]).toEqual({ billing_conditions: {} });
  });
});

describe('Request detail: what was billed', () => {
  it('lists the modality parts with rates, the conditions and their source, and searches', () => {
    const event = {
      created_at: '2026-12-18T12:00:00Z',
      modality: 'chat',
      model: 'gemini-live-2.5-flash',
      http_status: 200,
      tokens_in: 1300,
      tokens_out: 50,
      cost_nanousd: 4_000_000,
      token_accounting_method: 'upstream_reported',
      billing_detail: {
        conditions: { tier: 'private', geo: 'us' },
        condition_sources: { tier: 'upstream', geo: 'response' },
        tokens: [
          { modality: 'audio', kind: 'in', tokens: 1200, rate_nanousd: 3e9, line: 'rate_in_audio_nanousd@tier=private' },
          { modality: 'text', kind: 'in', tokens: 100, rate_nanousd: 5e8, line: 'rate_in_nanousd@tier=private' },
        ],
        searches: 2,
        search_cost_nanousd: 28_000_000,
        search_line: 'provider',
      },
    } as unknown as UsageEvent;
    render(
      <MemoryRouter>
        <RequestDetail event={event} />
      </MemoryRouter>,
    );
    const charges = screen.getAllByTestId('billing-charge').map((el) => el.textContent);
    expect(charges[0]).toMatch(/^Audio input 1,200 tokens × \$3\.00\d* per million · rate_in_audio_nanousd@tier=private$/);
    expect(charges[1]).toMatch(/^Text input 100 tokens × \$0\.50\d* per million/);
    const conditions = screen.getAllByTestId('billing-condition').map((el) => el.textContent);
    expect(conditions).toEqual(['region us · reported by the provider', 'tier private · set on the upstream']);
    expect(screen.getByText(/2 search\(es\), \$0\.028/)).toBeTruthy();
    expect(screen.getByText(/at the provider's published fee/)).toBeTruthy();
  });

  it('says 1 token, not 1 tokens, for a one-token part', () => {
    const event = {
      created_at: '2026-12-18T12:00:00Z',
      modality: 'chat',
      model: 'gpt-4o-audio-preview',
      http_status: 200,
      tokens_in: 1,
      tokens_out: 2,
      cost_nanousd: 1_000,
      token_accounting_method: 'upstream_reported',
      billing_detail: {
        tokens: [
          { modality: 'audio', kind: 'in', tokens: 1, rate_nanousd: 3e9, line: 'rate_in_audio_nanousd' },
          { modality: 'text', kind: 'out', tokens: 2, rate_nanousd: 5e8, line: 'rate_out_nanousd' },
        ],
      },
    } as unknown as UsageEvent;
    render(
      <MemoryRouter>
        <RequestDetail event={event} />
      </MemoryRouter>,
    );
    const charges = screen.getAllByTestId('billing-charge').map((el) => el.textContent);
    expect(charges[0]).toMatch(/^Audio input 1 token × \$3\.00\d* per million · rate_in_audio_nanousd$/);
    expect(charges[1]).toMatch(/^Text output 2 tokens × /);
  });

  it('shows nothing extra for a plain request', () => {
    render(
      <MemoryRouter>
        <RequestDetail event={{ created_at: '2026-12-18T12:00:00Z', modality: 'chat', http_status: 200 } as UsageEvent} />
      </MemoryRouter>,
    );
    expect(screen.queryByText('Billed as')).toBeNull();
    expect(screen.queryByText('Billing conditions')).toBeNull();
  });
});
