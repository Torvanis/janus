import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router-dom';
import { api } from '../../lib/api';
import {
  formatSeconds,
  reportOpsAttention,
  summariesGuardNotes,
  summariesThrough,
  type ReportOpsSnapshot,
} from '../../lib/reportOps';
import { ReportOperationsPage } from './ReportOperations';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

const retention = {
  result_days: 30,
  run_days: 180,
  deleted_user_reports: 'transfer' as const,
  transfer_to_user_id: '',
  audit_all_views: false,
};

function calm(): ReportOpsSnapshot {
  return {
    generated_at: '2026-11-24T12:00:00Z',
    slots: { max: 2, schedule_slots: 1, running: 0 },
    queue_by_lane: { interactive: 0, schedule: 0 },
    queue: [],
    queue_blocker: '',
    running: [],
    failure_window: '24h',
    failures_total: 0,
    failures: [],
    summaries: {
      initialized: true,
      complete_to: '2026-11-24T11:00:00Z',
      lag_seconds: 3600,
      backfill_done: true,
      hours_done: 10,
      hours_total: 10,
      stale: false,
    },
    retention,
  };
}

function busy(): ReportOpsSnapshot {
  return {
    ...calm(),
    slots: { max: 1, schedule_slots: 0, running: 1 },
    queue_by_lane: { interactive: 1, schedule: 0 },
    queue: [
      {
        run_id: 'q1',
        report_name: 'Weekly spend',
        owner_user_id: 'u2',
        owner_name: 'Dana Diaz',
        lane: 'interactive',
        position: 1,
        queued_at: '2026-11-24T11:58:00Z',
        waiting_seconds: 125,
        resuming: false,
      },
    ],
    queue_blocker: 'All 1 report slots are in use (JANUS_REPORT_MAX_CONCURRENT). Waiting reports start as running ones finish.',
    running: [
      {
        run_id: 'r1',
        report_name: 'Monthly models',
        owner_user_id: 'u3',
        owner_name: 'Sam Lee',
        lane: 'schedule',
        phase: 'scanning',
        progress: { done: 30, total: 100, percent: 30, unit: 'rows', chunks_done: 3, chunks_total: 10 },
        started_at: '2026-11-24T11:50:00Z',
        running_seconds: 600,
        worker: 'janus-reports-0-ab12',
        heartbeat_at: '2026-11-24T11:58:45Z',
        heartbeat_age_seconds: 75,
        attempts: 1,
        stale: true,
        blocker:
          'No update from janus-reports-0-ab12 for 75 s. If that worker stopped, another worker takes the run over in about 45 s.',
      },
    ],
    failures_total: 3,
    failures: [
      {
        cause: 'timeout',
        count: 2,
        latest_run_id: 'f1',
        latest_message: 'The report took longer than the 10 minutes limit and was stopped.',
        latest_at: '2026-11-24T10:00:00Z',
        latest_retryable: true,
        latest_owner_name: 'Dana Diaz',
      },
      {
        cause: 'too_large',
        count: 1,
        latest_run_id: 'f2',
        latest_message: 'This report reads more requests than one run can handle.',
        latest_at: '2026-11-24T09:00:00Z',
        latest_retryable: false,
        latest_owner_name: 'Sam Lee',
      },
    ],
    summaries: {
      initialized: true,
      complete_to: '2026-11-24T08:00:00Z',
      lag_seconds: 14400,
      backfill_done: false,
      hours_done: 600,
      hours_total: 1200,
      stale: true,
    },
  };
}

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <ReportOperationsPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe('Report operations', () => {
  beforeEach(() => {
    mocked.post.mockResolvedValue({});
    mocked.put.mockImplementation((_p: string, body: unknown) => Promise.resolve({ retention: body }));
  });
  afterEach(() => {
    cleanup();
    vi.clearAllMocks();
  });

  it('shows a calm verdict when nothing needs attention', async () => {
    mocked.get.mockResolvedValue(calm());
    renderPage();
    expect(await screen.findByText('All report work is moving normally.')).toBeTruthy();
    expect(screen.getByText('Nothing is running.')).toBeTruthy();
    expect(screen.getByText('No reports are waiting.')).toBeTruthy();
    expect(screen.getByText('No reports failed in the last 24 hours.')).toBeTruthy();
    expect(mocked.get).toHaveBeenCalledWith('/api/v1/admin/reports/operations');
  });

  it('reads normal summary lag as "Summarized through <hour>", not as being behind', async () => {
    const hour = new Date();
    hour.setMinutes(0, 0, 0);
    mocked.get.mockResolvedValue({
      ...calm(),
      summaries: { ...calm().summaries, complete_to: hour.toISOString(), lag_seconds: 1909, stale: false },
    });
    renderPage();
    expect(await screen.findByText('All report work is moving normally.')).toBeTruthy();
    const card = screen.getByText('Summarized through', { selector: '.report-ops-stat span' }).closest('.report-ops-stat')!;
    const time = hour.toLocaleTimeString('en-US', { hour: 'numeric', minute: '2-digit' });
    expect(card.querySelector('.report-ops-stat-value')!.textContent).toBe(time);
    expect(card.textContent).toContain('Newer minutes are read live');
    expect(card.textContent).not.toMatch(/behind/i);
    expect(screen.getByText('Failed (24 h)')).toBeTruthy();
    expect(screen.queryByText('Failed in the last 24 hours')).toBeNull();
  });

  it('warns that summaries are behind only when the server calls them stale', async () => {
    mocked.get.mockResolvedValue(busy());
    renderPage();
    expect(await screen.findByText('Worth a look')).toBeTruthy();
    const card = screen.getByText('Summarized through', { selector: '.report-ops-stat span' }).closest('.report-ops-stat')!;
    expect(card.querySelector('.report-ops-stat-value')!.textContent).toMatch(/^\d{1,2}:00 [AP]M$|^[A-Z][a-z]{2} \d{1,2}$/);
    expect(within(card as HTMLElement).getByText('4 h behind')).toBeTruthy();
    expect(card.textContent).not.toContain('Newer minutes are read live');
  });

  it('explains capped and late-repaired summary hours in plain words, and stays quiet otherwise', async () => {
    const now = new Date(2026, 10, 24, 14, 31, 49);
    expect(summariesGuardNotes(calm().summaries, now)).toEqual([]);
    expect(summariesGuardNotes({ ...calm().summaries, capped_hours: 0, late_repairs: 0 }, now)).toEqual([]);
    const notes = summariesGuardNotes(
      { ...calm().summaries, capped_hours: 3, late_repairs: 1, late_repaired_at: new Date(2026, 10, 24, 9, 0).toISOString() },
      now,
    );
    expect(notes).toEqual([
      '3 busy hours in the last 30 days had too many endpoints or apps to summarize; reports by endpoint or app read them from the request log.',
      '1 hour was summarized again after late requests arrived (latest 9:00 AM).',
    ]);
    mocked.get.mockResolvedValue({ ...calm(), summaries: { ...calm().summaries, capped_hours: 1 } });
    renderPage();
    expect(await screen.findByText(/1 busy hour in the last 30 days/)).toBeTruthy();
    expect(screen.getByText('All report work is moving normally.')).toBeTruthy();
    expect(document.body.textContent).not.toMatch(/cube|chunk|lease/i);
  });

  it('names the newest summarized hour by time within a day and by date before', () => {
    const now = new Date(2026, 10, 24, 14, 31, 49);
    expect(summariesThrough(new Date(2026, 10, 24, 14, 0).toISOString(), now)).toBe('2:00 PM');
    expect(summariesThrough(new Date(2026, 10, 24, 0, 0).toISOString(), now)).toBe('12:00 AM');
    expect(summariesThrough(new Date(2026, 10, 23, 22, 0).toISOString(), now)).toBe('10:00 PM');
    expect(summariesThrough(new Date(2026, 10, 23, 23, 0).toISOString(), new Date(2026, 10, 24, 0, 0, 1))).toBe('11:00 PM');
    expect(summariesThrough(new Date(2026, 10, 23, 13, 0).toISOString(), now)).toBe('Nov 23');
    expect(summariesThrough(null, now)).toBe('—');
    expect(summariesThrough('not a time', now)).toBe('—');
  });

  it('names the blocker of a stale run, the queue and failures, with plain words', async () => {
    mocked.get.mockResolvedValue(busy());
    renderPage();
    expect(await screen.findByText('Worth a look')).toBeTruthy();
    expect(screen.getByText('Last update 1 min 15 s ago')).toBeTruthy();
    expect(screen.getByText('No recent update')).toBeTruthy();
    expect(screen.getAllByText(/No update from janus-reports-0-ab12 for 75 s/).length).toBeGreaterThan(0);
    expect(screen.getByText('Reading data')).toBeTruthy();
    expect(screen.getByText('part 3 of 10')).toBeTruthy();
    expect(screen.getByText('Took too long')).toBeTruthy();
    expect(screen.getByText('Running it again would fail the same way.')).toBeTruthy();
    expect(screen.getByText(/600 of 1,200 hours \(50%\)/)).toBeTruthy();
    const text = document.body.textContent ?? '';
    expect(text).not.toMatch(/\b(cube|lease|chunk)s?\b/i);
  });

  it('cancels a running or waiting run after confirming', async () => {
    mocked.get.mockResolvedValue(busy());
    const user = userEvent.setup();
    renderPage();
    await user.click(await screen.findByRole('button', { name: 'Cancel Weekly spend for Dana Diaz' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(/Dana Diaz will see it as canceled/)).toBeTruthy();
    await user.click(within(dialog).getByRole('button', { name: 'Confirm' }));
    await waitFor(() => expect(mocked.post).toHaveBeenCalledWith('/api/v1/reports/runs/q1/cancel', {}));
  });

  it('runs a retryable failure again for its owner', async () => {
    mocked.get.mockResolvedValue(busy());
    const user = userEvent.setup();
    renderPage();
    await user.click(await screen.findByRole('button', { name: 'Run again for Dana Diaz' }));
    await waitFor(() => expect(mocked.post).toHaveBeenCalledWith('/api/v1/admin/reports/runs/f1/retry', {}));
    expect(await screen.findByText('Queued again')).toBeTruthy();
    expect(screen.getAllByRole('link', { name: 'View' })[0]?.getAttribute('href')).toBe('/reports?run=f1');
  });

  it('saves retention settings', async () => {
    mocked.get.mockResolvedValue(calm());
    const user = userEvent.setup();
    renderPage();
    const results = await screen.findByLabelText('Keep results for (days)', { selector: 'input' });
    const save = screen.getByRole('button', { name: 'Save retention' });
    expect((save as HTMLButtonElement).disabled).toBe(true);
    await user.clear(results);
    await user.type(results, '14');
    await user.selectOptions(
      screen.getByLabelText('When a person is deleted, their saved reports', { selector: 'select' }),
      'delete',
    );
    await user.click(save);
    await waitFor(() =>
      expect(mocked.put).toHaveBeenCalledWith('/api/v1/admin/reports/retention', {
        ...retention,
        result_days: 14,
        deleted_user_reports: 'delete',
      }),
    );
  });

  it('formats durations and ranks attention', () => {
    expect(formatSeconds(12)).toBe('12 s');
    expect(formatSeconds(125)).toBe('2 min 5 s');
    expect(formatSeconds(7440)).toBe('2 h 4 min');
    expect(formatSeconds(3 * 86400 + 7200)).toBe('3 d 2 h');
    expect(formatSeconds(null)).toBe('—');
    expect(reportOpsAttention(calm())).toEqual([]);
    expect(reportOpsAttention(busy())).toHaveLength(4);
  });

  it('keeps a 390 px phone layout: stats two per row, fields stacked, nothing forces width', () => {
    const css = readFileSync(join(__dirname, 'report-operations.css'), 'utf8');
    const narrow = /@media \(max-width: 900px\) \{([\s\S]*?)\n\}/.exec(css)?.[1] ?? '';
    expect(narrow).toMatch(/\.report-ops-stats \{\s*grid-template-columns: repeat\(2, minmax\(0, 1fr\)\);/);
    expect(narrow).toMatch(/\.report-ops-fields \{\s*grid-template-columns: minmax\(0, 1fr\);/);
    expect(css).toMatch(/\.report-ops-stats > \* \{\s*min-width: 0;/);
    expect(css).not.toMatch(/min-width:\s*[1-9]\d{2,}px/);
    expect(css).not.toMatch(/(?<!max-)width:\s*[4-9]\d{2}px/);
  });
});
