import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../lib/api';
import type { ReportDefinition } from '../lib/reports';
import type { ReportVersion } from '../lib/reportVersions';
import { ReportVersions } from './ReportVersions';

vi.mock('../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

const v1def: ReportDefinition = {
  version: 1,
  name: 'Spend',
  template: 'spend',
  scope: 'self',
  period: 'last_7_days',
  timezone: 'UTC',
  compare: false,
  group_mode: 'historical',
  dimensions: ['model'],
  metrics: ['requests'],
  filters: {},
  sections: [],
  scenario_discount_percent: 0,
};
const v2def: ReportDefinition = { ...v1def, period: 'last_30_days', metrics: ['requests', 'cost_usd'] };

const versions: ReportVersion[] = [
  {
    report_id: 'r1',
    revision: 2,
    definition: v2def,
    shared: false,
    author_user_id: 'u1',
    author_name: 'Ada Admin',
    restored_from: null,
    created_at: '2026-11-20T10:00:00Z',
    current: true,
  },
  {
    report_id: 'r1',
    revision: 1,
    definition: v1def,
    shared: false,
    author_user_id: 'u2',
    author_name: 'Olu Owner',
    restored_from: null,
    created_at: '2026-11-19T10:00:00Z',
    current: false,
  },
];

function renderVersions(canRestore: boolean) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ReportVersions report={{ id: 'r1', revision: 2, definition: v2def }} canRestore={canRestore} />
    </QueryClientProvider>,
  );
}

describe('ReportVersions', () => {
  beforeEach(() => {
    mocked.get.mockImplementation((path: string) => {
      if (path === '/api/v1/reports/r1/revisions') return Promise.resolve({ revisions: versions, current_revision: 2 });
      if (path === '/api/v1/reports/catalog')
        return Promise.resolve({
          version: 1,
          templates: [],
          dimensions: [],
          metrics: [{ id: 'cost_usd', label: 'Cost', unit: 'usd', description: '' }],
        });
      return Promise.reject(new Error(`unexpected ${path}`));
    });
    mocked.post.mockResolvedValue({ report: { revision: 3 } });
  });
  afterEach(() => {
    cleanup();
    vi.clearAllMocks();
  });

  it('loads nothing until opened, then lists who changed what and when', async () => {
    const user = userEvent.setup();
    renderVersions(true);
    expect(mocked.get).not.toHaveBeenCalled();
    await user.click(screen.getByRole('button', { name: 'Versions of Spend' }));
    const panel = await screen.findByRole('dialog', { name: 'Versions of Spend' });
    expect(await within(panel).findByText('Version 2')).toBeTruthy();
    expect(within(panel).getByText('Current')).toBeTruthy();
    expect(within(panel).getByText(/Ada Admin/)).toBeTruthy();
    expect(within(panel).getByText('First version')).toBeTruthy();
    await user.click(within(panel).getByRole('button', { name: 'What changed in version 2' }));
    const changes = within(panel).getByRole('list', { name: 'Changes in version 2' });
    expect(within(changes).getByText('Period: Last 7 days → Last 30 days')).toBeTruthy();
    await waitFor(() => expect(within(changes).getByText('Metrics: added Cost')).toBeTruthy());
    expect(panel.textContent ?? '').not.toMatch(/\b(revert|commit|diff)\b/i);
  });

  it('restores an older version after confirming, guarding against concurrent edits', async () => {
    const user = userEvent.setup();
    renderVersions(true);
    await user.click(screen.getByRole('button', { name: 'Versions of Spend' }));
    const panel = await screen.findByRole('dialog', { name: 'Versions of Spend' });
    expect(within(panel).queryByRole('button', { name: 'Restore version 2' })).toBeNull();
    await user.click(await within(panel).findByRole('button', { name: 'Restore version 1' }));
    const confirm = await screen.findByRole('dialog', { name: 'Restore version 1?' });
    expect(within(confirm).getByText(/saved as a new version/)).toBeTruthy();
    await user.click(within(confirm).getByRole('button', { name: 'Restore' }));
    await waitFor(() => expect(mocked.post).toHaveBeenCalledWith('/api/v1/reports/r1/revisions/1/restore', { revision: 2 }));
    expect(await screen.findByText('Restored. The report now uses those settings.')).toBeTruthy();
  });

  it('offers no restore to people who cannot edit the report', async () => {
    const user = userEvent.setup();
    renderVersions(false);
    await user.click(screen.getByRole('button', { name: 'Versions of Spend' }));
    const panel = await screen.findByRole('dialog', { name: 'Versions of Spend' });
    await within(panel).findByText('Version 1');
    expect(within(panel).queryByRole('button', { name: /Restore/ })).toBeNull();
  });

  it('wraps on a 390 px phone instead of widening the drawer', () => {
    const css = readFileSync(join(__dirname, 'report-versions.css'), 'utf8');
    expect(css).toMatch(/\.report-version-actions \{[^}]*flex-wrap: wrap;/);
    expect(css).toMatch(/\.report-version \{[^}]*min-width: 0;/);
    expect(css).toMatch(/\.report-version-changes \{[^}]*overflow-wrap: anywhere;/);
    expect(css).not.toMatch(/(?<!max-)width:\s*\d{3,}px/);
  });
});
