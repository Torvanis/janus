// The run view must keep re-reading a queued or running report until it
// finishes, however it was opened, without a page reload. Fake timers drive
// every poll so the cadence and the stop conditions are exact.
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter, useNavigate } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../lib/api';
import { RUN_POLL, runPollInterval, type ReportRun } from '../lib/reports';
import Reports from './Reports';

vi.mock('../lib/api', async (original) => ({
  ...(await original<typeof import('../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), del: vi.fn() },
}));
vi.mock('../app/session', () => ({
  useLocalOnly: () => false,
  useFIPSEdition: () => false,
  useMe: () => ({ id: 'me', role: 'user', timezone: 'UTC', teams: [] }),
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
const mock = vi.mocked(api);
const RUN = '/api/v1/reports/runs/r1';

function run(status: ReportRun['status'], extra: Partial<ReportRun> = {}): ReportRun {
  const now = new Date().toISOString();
  return {
    id: 'r1',
    report_id: 'saved',
    owner_user_id: 'me',
    definition,
    created_at: now,
    status,
    ...(status === 'queued' ? { queue_position: 1 } : {}),
    ...(status !== 'queued' ? { started_at: now } : {}),
    ...(status === 'complete' ? { completed_at: now, result: {} } : {}),
    ...extra,
  } as unknown as ReportRun;
}

/** Each GET of the run returns the next state; the last one repeats. */
let states: ReportRun[] = [];
let runReads = 0;
let activeList: () => ReportRun[] = () => [];
let activeReads = 0;
let schedules: unknown[] = [];
let visibility: DocumentVisibilityState = 'visible';

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'Date'] });
  vi.resetAllMocks();
  states = [run('running'), run('complete')];
  runReads = 0;
  activeList = () => [];
  activeReads = 0;
  schedules = [];
  visibility = 'visible';
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility });
  mock.get.mockImplementation(async (path: string) => {
    if (path === RUN) {
      const next = states[Math.min(runReads, states.length - 1)]!;
      runReads++;
      return { run: next } as never;
    }
    if (path.endsWith('/catalog')) return catalog as never;
    if (path.split('?')[0]!.endsWith('/options')) return { dimensions: { model: [] } } as never;
    if (path === '/api/v1/reports') return { reports: [saved] } as never;
    if (path.endsWith('/schedules')) return { schedules } as never;
    if (path.startsWith('/api/v1/reports/runs?')) {
      if (path.includes('status=active')) {
        activeReads++;
        return { runs: activeList(), has_more: false } as never;
      }
      return { runs: [run('complete')], has_more: false } as never;
    }
    return {} as never;
  });
  mock.post.mockResolvedValue({ run: run('queued') } as never);
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

async function tick(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}
function Back() {
  const navigate = useNavigate();
  return <button onClick={() => navigate(-1)}>Browser back</button>;
}
function mount(entries: string[] = ['/reports']) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: 5_000 }, mutations: { retry: false } },
  });
  const view = render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={entries} initialIndex={entries.length - 1}>
        <Reports />
        <Back />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { client, ...view };
}
const status = () => document.querySelector('.report-run-status')?.textContent ?? '';
function setVisibility(next: DocumentVisibilityState) {
  visibility = next;
  act(() => {
    document.dispatchEvent(new Event('visibilitychange', { bubbles: true }));
  });
}
/** Seeded queued -> running on the next read -> complete renders the result without a reload. */
async function expectQueuedRunningComplete() {
  expect(status()).toMatch(/Waiting in queue · position 1/);
  // A little slack for the request and the render after each one-second poll.
  await tick(RUN_POLL.fastMs + 100);
  expect(status()).toMatch(/^Reading data/);
  await tick(RUN_POLL.fastMs + 100);
  expect(screen.getByText('Completed result')).toBeTruthy();
  expect(status()).toBe('Ready');
}

it('Library "Run now": the seeded queued run polls to running and complete without a reload', async () => {
  mount();
  await tick(10);
  fireEvent.click(screen.getByRole('button', { name: 'Run Usage overview now' }));
  await tick(10);
  expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/runs', { definition, report_id: 'saved' });
  // Shown straight from the POST response, before any GET of the run.
  expect(runReads).toBe(0);
  await expectQueuedRunningComplete();
  expect(runReads).toBe(2);
});

it('builder Generate: polls the seeded run to the finished result', async () => {
  mount();
  await tick(10);
  fireEvent.click(screen.getByRole('button', { name: 'Use Usage overview' }));
  await tick(10);
  fireEvent.click(screen.getByRole('button', { name: 'Generate report' }));
  await tick(10);
  expect(runReads).toBe(0);
  await expectQueuedRunningComplete();
});

it('Runs list "Open report": polls an active run until it finishes', async () => {
  activeList = () => (runReads < 3 ? [run('queued')] : []);
  states = [run('queued'), run('running'), run('complete')];
  mount(['/reports?tab=Runs']);
  await tick(10);
  fireEvent.click(screen.getAllByRole('button', { name: /^Open report: Usage overview/ })[0]!);
  await tick(10);
  await expectQueuedRunningComplete();
});

it('schedule "Open last run": polls the scheduled run until it finishes', async () => {
  schedules = [
    { id: 's1', report_id: 'saved', frequency: 'daily', timezone: 'UTC', at: '09:00', enabled: true, last_run_id: 'r1' },
  ];
  states = [run('queued'), run('running'), run('complete')];
  mount(['/reports?tab=Schedules']);
  await tick(10);
  fireEvent.click(screen.getByRole('button', { name: 'Open last run of Usage overview' }));
  await tick(10);
  await expectQueuedRunningComplete();
});

it('direct link to a run: polls from the first read to the result', async () => {
  states = [run('queued'), run('running'), run('complete')];
  mount(['/reports?run=r1']);
  await tick(10);
  await expectQueuedRunningComplete();
});

it('back navigation to a cached active run resumes polling', async () => {
  states = [run('queued')];
  mount(['/reports?run=r1']);
  await tick(10);
  expect(status()).toMatch(/Waiting in queue/);
  fireEvent.click(screen.getByRole('button', { name: 'Back to reports' }));
  await tick(10);
  const reads = runReads;
  await tick(10_000);
  // Nothing re-reads the run while it is not on screen.
  expect(runReads).toBe(reads);
  states = [run('running'), run('complete')];
  runReads = 0;
  fireEvent.click(screen.getByRole('button', { name: 'Browser back' }));
  await tick(10);
  // The cached queued state shows at once, then the poll takes over.
  expect(status()).toMatch(/Waiting in queue|Reading data/);
  await tick(RUN_POLL.fastMs * 2);
  expect(screen.getByText('Completed result')).toBeTruthy();
});

it('ticks the running clock locally between polls', async () => {
  states = [run('running', { started_at: new Date().toISOString() })];
  mount(['/reports?run=r1']);
  await tick(10);
  expect(status()).toBe('Reading data · under 1 s');
  await tick(3_000);
  expect(status()).toBe('Reading data · 3 s');
});

it('polls every second at first, then every 2 s, then every 5 s for long runs', async () => {
  states = [run('running')];
  mount(['/reports?run=r1']);
  await tick(10);
  expect(runReads).toBe(1);
  await tick(RUN_POLL.fastForMs);
  expect(runReads).toBe(1 + RUN_POLL.fastForMs / RUN_POLL.fastMs);
  const atTen = runReads;
  await tick(10_000);
  expect(runReads - atTen).toBeGreaterThanOrEqual(4);
  expect(runReads - atTen).toBeLessThanOrEqual(6);
  await tick(60_000);
  const atLong = runReads;
  await tick(20_000);
  expect(runReads - atLong).toBe(20_000 / RUN_POLL.slowMs);
});

it('keeps checking (slowly) in a hidden tab — the live bug — and re-reads at once when shown again', async () => {
  states = [run('queued')];
  mount(['/reports?run=r1']);
  await tick(10);
  setVisibility('hidden');
  await tick(RUN_POLL.fastMs);
  const hiddenFrom = runReads;
  await tick(RUN_POLL.hiddenMs * 2);
  // Still checked, but only every 15 s: a background tab never stays stale forever.
  expect(runReads - hiddenFrom).toBe(2);
  states = [run('complete')];
  setVisibility('visible');
  await tick(10);
  expect(screen.getByText('Completed result')).toBeTruthy();
});

it.each(['complete', 'failed', 'cancelled', 'expired'] as const)('stops polling once the run is %s', async (final) => {
  states = [run('queued'), run(final)];
  mount(['/reports?run=r1']);
  await tick(10);
  await tick(RUN_POLL.fastMs);
  expect(runReads).toBe(2);
  await tick(120_000);
  expect(runReads).toBe(2);
});

it('stops polling when the run view unmounts', async () => {
  states = [run('running')];
  const view = mount(['/reports?run=r1']);
  await tick(RUN_POLL.fastMs * 3);
  view.unmount();
  const reads = runReads;
  await tick(60_000);
  expect(runReads).toBe(reads);
});

it('a newly started run keeps the active-run list polling until it ends', async () => {
  // The list was empty before the run started; it must still follow the run.
  let started = false;
  let finishAt = Infinity;
  activeList = () => {
    if (!started) return [];
    if (activeReads >= finishAt) return [];
    return [run('running', { id: 'r1' })];
  };
  states = [run('running')];
  mount();
  await tick(10);
  expect(activeReads).toBe(1);
  await tick(10_000);
  // Nothing active: the list does not poll.
  expect(activeReads).toBe(1);
  started = true;
  fireEvent.click(screen.getByRole('button', { name: 'Run Usage overview now' }));
  await tick(10);
  fireEvent.click(screen.getByRole('button', { name: 'Back to reports' }));
  await tick(10);
  const back = activeReads;
  await tick(20_000);
  expect(activeReads - back).toBeGreaterThanOrEqual(10);
  finishAt = activeReads + 2;
  await tick(10_000);
  const ended = activeReads;
  await tick(60_000);
  expect(activeReads).toBe(ended);
});

it('runPollInterval: fast, normal, slow, hidden and stopped', () => {
  expect(runPollInterval(true, 0, false)).toBe(1_000);
  expect(runPollInterval(true, 9_999, false)).toBe(1_000);
  expect(runPollInterval(true, 10_000, false)).toBe(2_000);
  expect(runPollInterval(true, 60_000, false)).toBe(5_000);
  expect(runPollInterval(true, 0, true)).toBe(15_000);
  expect(runPollInterval(false, 0, false)).toBe(false);
  expect(runPollInterval(false, 0, true)).toBe(false);
});
