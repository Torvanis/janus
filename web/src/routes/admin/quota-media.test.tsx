import { beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import { ToastProvider } from '../../components/ui';
import { AdminQuotasPage } from './Quotas';
import { QuotaPage } from '../Quota';
import { QuotaLine } from '../chat/Estimate';
import { formatQuotaValue } from '../../lib/format';
import type { QuotaStatus } from '../../lib/types';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return {
    ...actual,
    api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() },
  };
});

const mocked = vi.mocked(api);

const metrics = [
  { value: 'tokens_in', label: 'Input tokens', group: 'Text and requests', unit: 'count' },
  { value: 'cost_usd', label: 'Spend (USD)', group: 'Text and requests', unit: 'usd' },
  { value: 'image_count', label: 'Images made', group: 'Pictures', unit: 'count' },
  { value: 'image_cost_usd', label: 'Picture spend (USD)', group: 'Pictures', unit: 'usd' },
  { value: 'video_count', label: 'Videos made', group: 'Video', unit: 'count' },
  { value: 'video_minutes', label: 'Video minutes', group: 'Video', unit: 'minutes' },
  { value: 'sound_minutes', label: 'Sound minutes', group: 'Sound (speech, music)', unit: 'minutes' },
];

function quota(over: Partial<QuotaStatus>): QuotaStatus {
  return {
    id: 'q-1',
    metric: 'video_minutes',
    metric_label: 'video minutes',
    window: 'monthly',
    window_label: 'per month',
    subject_type: 'user',
    subject_name: 'Ada',
    model_name: 'All models',
    breach_behavior: 'let_finish',
    limit_value: 1800,
    current_value: 450,
    limit_display: 30,
    current_display: 7.5,
    unit: 'minutes',
    media_kind: 'video',
    percent: 25,
    at_risk: false,
    breached: false,
    reset_at: '2026-12-01T00:00:00Z',
    alert_thresholds: [80, 95],
    alert_thresholds_custom: false,
    ...over,
  };
}

function wrap(node: React.ReactNode) {
  return render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <ToastProvider>
        <MemoryRouter initialEntries={['/']}>{node}</MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  cleanup();
  vi.clearAllMocks();
  mocked.get.mockImplementation((path: string) => {
    if (path.startsWith('/api/v1/admin/quotas')) {
      return Promise.resolve({
        quotas: [
          quota({}),
          quota({
            id: 'q-2',
            metric: 'image_count',
            metric_label: 'images',
            window_label: 'per day',
            unit: 'count',
            limit_value: 20,
            current_value: 5,
            media_kind: 'image',
          }),
        ],
        metrics,
        windows: [{ value: 'daily', label: 'Per day' }],
      });
    }
    if (path.startsWith('/api/v1/admin/users')) return Promise.resolve({ users: [{ id: 'u-1', name: 'Ada', email: 'ada@x' }] });
    if (path.startsWith('/api/v1/admin/teams')) return Promise.resolve({ teams: [] });
    if (path.startsWith('/api/v1/admin/models')) return Promise.resolve({ models: [] });
    if (path.startsWith('/api/v1/admin/managed-models')) return Promise.resolve({ managed_models: [] });
    if (path.startsWith('/api/v1/admin/rate-limits')) return Promise.resolve({ rules: [], enforcement_enabled: true });
    if (path.startsWith('/api/v1/dashboard/quota')) return Promise.resolve({ quotas: [quota({})] });
    return Promise.resolve({});
  });
  mocked.post.mockResolvedValue({});
});

describe('media quotas', () => {
  it('formats minutes, dollars and counts', () => {
    expect(formatQuotaValue('minutes', 1800)).toBe('30 min');
    expect(formatQuotaValue('minutes', 90)).toBe('1.5 min');
    expect(formatQuotaValue('minutes', 9)).toBe('9 sec');
    expect(formatQuotaValue('count', 20)).toBe('20');
    expect(formatQuotaValue('usd', 2_500_000_000)).toContain('2.50');
  });

  it('lists media quotas in their units and creates a video-minutes limit in minutes', async () => {
    const user = userEvent.setup();
    wrap(<AdminQuotasPage />);
    expect(await screen.findByText('30 min')).toBeTruthy();
    expect(screen.getByText('20')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'New quota' }));
    const dialog = await screen.findByRole('dialog');
    const metric = within(dialog).getByRole('option', { name: 'Video minutes' }).closest('select') as HTMLSelectElement;
    // Grouped under plain headings.
    const groups = Array.from(metric.querySelectorAll('optgroup')).map((g) => g.label);
    expect(groups).toEqual(['Text and requests', 'Pictures', 'Video', 'Sound (speech, music)']);
    await user.selectOptions(metric, 'video_minutes');
    expect(within(dialog).getByText('Limit (minutes)')).toBeTruthy();
    expect(within(dialog).getByText(/text chat is not affected/)).toBeTruthy();
    const limit = within(dialog).getByRole('spinbutton') as HTMLInputElement;
    expect(limit.value).toBe('30');
    await user.clear(limit);
    await user.type(limit, '2.5');
    await user.type(within(dialog).getByRole('combobox', { name: 'Person' }), 'ada');
    await user.click(await within(dialog).findByRole('option', { name: /Ada/ }));
    await user.click(within(dialog).getByRole('button', { name: 'Create quota' }));
    expect(mocked.post).toHaveBeenCalledWith(
      '/api/v1/admin/quotas',
      expect.objectContaining({ metric: 'video_minutes', limit_value: 2.5, subject_id: 'u-1' }),
    );
  });

  it('shows a personal media quota with a usage bar in minutes', async () => {
    wrap(<QuotaPage />);
    expect(await screen.findByText('7.5 min')).toBeTruthy();
    expect(screen.getByText(/30 min/)).toBeTruthy();
    expect(screen.getByRole('progressbar').getAttribute('aria-valuenow')).toBe('25');
  });

  it('a used-up media quota never says messages are refused', () => {
    render(<QuotaLine quota={quota({ breached: true, percent: 100 })} />);
    const line = screen.getByRole('status').textContent ?? '';
    expect(line).toContain("Chat can't make more videos");
    expect(line).not.toContain('new messages are refused');
  });
});
