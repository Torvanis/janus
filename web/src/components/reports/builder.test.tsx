import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { useState } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import type { ReportDefinition, ReportOptions, ReportPreflight } from '../../lib/reports';
import { dayRange, rangeDays, zonedMidnight } from '../../lib/reportPeriods';
import { ChipSelect, GroupingChips } from './ChipSelect';
import { PeriodPicker, periodPatch, retimePatch } from './PeriodPicker';
import {
  PREVIEW_DEBOUNCE_MS,
  ReportPreview,
  formatRequests,
  formatSeconds,
  previewFix,
  previewSummary,
  useReportPreview,
} from './ReportPreview';
import { FilterPicker } from './FilterPicker';
import { TopNControl } from './TopNControl';

vi.mock('../../lib/api', async (original) => ({
  ...(await original<typeof import('../../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), del: vi.fn() },
}));
const mock = vi.mocked(api);

const definition: ReportDefinition = {
  version: 1,
  name: 'Usage',
  template: 'usage',
  scope: 'self',
  period: 'last_30_days',
  timezone: 'UTC',
  compare: false,
  group_mode: 'historical',
  dimensions: ['model'],
  metrics: ['requests', 'cost_usd'],
  filters: {},
  sections: [],
  scenario_discount_percent: 0,
};

beforeEach(() => vi.resetAllMocks());
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe('ChipSelect', () => {
  function Harness({ initial = ['requests'] }: { initial?: string[] }) {
    const [values, setValues] = useState(initial);
    return (
      <>
        <ChipSelect
          label="Metrics"
          values={values}
          options={[
            { id: 'requests', label: 'Requests' },
            { id: 'errors', label: 'Errors' },
          ]}
          onChange={setValues}
        />
        <output>{values.join(',')}</output>
      </>
    );
  }
  it('selects and deselects with a click', async () => {
    const user = userEvent.setup();
    render(<Harness />);
    expect(screen.getByRole('group', { name: 'Metrics' })).toBeTruthy();
    const errors = screen.getByRole('checkbox', { name: 'Errors' });
    expect(errors.getAttribute('aria-checked')).toBe('false');
    await user.click(errors);
    expect(errors.getAttribute('aria-checked')).toBe('true');
    expect(screen.getByRole('status').textContent).toBe('requests,errors');
    await user.click(screen.getByRole('checkbox', { name: 'Requests' }));
    expect(screen.getByRole('status').textContent).toBe('errors');
  });
  it('toggles from the keyboard with Space and Enter', async () => {
    const user = userEvent.setup();
    render(<Harness />);
    await user.tab();
    expect(document.activeElement).toBe(screen.getByRole('checkbox', { name: 'Requests' }));
    await user.keyboard(' ');
    expect(screen.getByRole('status').textContent).toBe('');
    await user.tab();
    await user.keyboard('{Enter}');
    expect(screen.getByRole('status').textContent).toBe('errors');
  });
  it('keeps a saved value the catalog no longer lists until it is removed', async () => {
    const user = userEvent.setup();
    render(<Harness initial={['retired']} />);
    const kept = screen.getByRole('checkbox', { name: 'No longer available (retired)' });
    expect(kept.getAttribute('aria-checked')).toBe('true');
    await user.click(kept);
    expect(screen.getByRole('status').textContent).toBe('');
  });
});

describe('GroupingChips', () => {
  const options = ['model', 'user', 'team', 'day'].map((id) => ({ id, label: id[0]!.toUpperCase() + id.slice(1) }));
  function Harness() {
    const [values, setValues] = useState<string[]>([]);
    return (
      <>
        <GroupingChips options={options} values={values} onChange={setValues} />
        <output>{values.join(',')}</output>
      </>
    );
  }
  it('adds up to three groupings in order and removes one', async () => {
    const user = userEvent.setup();
    render(<Harness />);
    for (const id of ['user', 'model', 'day'])
      await user.selectOptions(screen.getByRole('combobox', { name: 'Add grouping' }), id);
    expect(screen.getByRole('status').textContent).toBe('user,model,day');
    expect(screen.queryByRole('combobox', { name: 'Add grouping' })).toBeNull();
    expect(screen.getByText(/Up to 3 groupings/)).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Remove grouping Model' }));
    expect(screen.getByRole('status').textContent).toBe('user,day');
    const add = screen.getByRole('combobox', { name: 'Add grouping' });
    expect([...add.querySelectorAll('option')].map((o) => o.textContent)).toEqual(['Choose…', 'Model', 'Team']);
  });
});

describe('periods', () => {
  it('maps every preset to its server period and clears explicit dates', () => {
    for (const p of [
      'today',
      'yesterday',
      'last_7_days',
      'last_30_days',
      'last_90_days',
      'this_month',
      'previous_month',
      'this_quarter',
      'previous_quarter',
      'year_to_date',
    ] as const) {
      expect(periodPatch(p, { ...definition, period: 'custom', start: 'x', end: 'y', source_period: 'last_7_days' })).toEqual({
        period: p,
        start: '',
        end: '',
        source_period: undefined,
      });
    }
  });
  it('starts Custom as the last 7 whole days in the report timezone', () => {
    // 02:00 UTC on Nov 10 is still Nov 9 in New York.
    const now = Date.parse('2026-11-10T02:00:00Z');
    expect(periodPatch('custom', { ...definition, timezone: 'America/New_York' }, now)).toEqual({
      period: 'custom',
      source_period: undefined,
      start: '2026-11-03T05:00:00Z',
      end: '2026-11-10T05:00:00Z',
    });
  });
  it('converts whole local days across a DST change', () => {
    expect(zonedMidnight('2026-03-08', 'America/New_York')).toBe('2026-03-08T05:00:00Z');
    expect(zonedMidnight('2026-03-09', 'America/New_York')).toBe('2026-03-09T04:00:00Z');
    expect(zonedMidnight('2026-07-01', 'Asia/Kolkata')).toBe('2026-06-30T18:30:00Z');
    const r = dayRange('2026-03-01', '2026-03-31', 'America/New_York');
    expect(r).toEqual({ start: '2026-03-01T05:00:00Z', end: '2026-04-01T04:00:00Z' });
    expect(rangeDays(r.start, r.end, 'America/New_York')).toEqual({ from: '2026-03-01', to: '2026-03-31' });
  });
  it('keeps custom dates on the same calendar days when the timezone changes', () => {
    const d = { ...definition, period: 'custom' as const, ...dayRange('2026-09-01', '2026-09-02', 'UTC') };
    expect(retimePatch(d, 'Asia/Tokyo')).toEqual({
      timezone: 'Asia/Tokyo',
      start: '2026-08-31T15:00:00Z',
      end: '2026-09-02T15:00:00Z',
    });
    expect(retimePatch({ ...definition }, 'Asia/Tokyo')).toEqual({ timezone: 'Asia/Tokyo' });
  });
  it('shows one date-range control in the report timezone for Custom', async () => {
    const user = userEvent.setup();
    function Harness() {
      const [d, setD] = useState<ReportDefinition>({ ...definition, timezone: 'Europe/Paris' });
      return (
        <>
          <PeriodPicker value={d} onChange={(patch) => setD((x) => ({ ...x, ...patch }))} />
          <output>{`${d.period} ${d.start ?? ''} ${d.end ?? ''}`}</output>
        </>
      );
    }
    render(<Harness />);
    const period = screen.getByRole('combobox', { name: 'Period' });
    expect([...period.querySelectorAll('option')].map((o) => o.textContent)).toEqual([
      'Today',
      'Yesterday',
      'Last 7 days',
      'Last 30 days',
      'Last 90 days',
      'This month',
      'Last month',
      'This quarter',
      'Last quarter',
      'Year to date',
      'Custom dates',
    ]);
    expect(screen.queryByLabelText('From')).toBeNull();
    await user.selectOptions(period, 'custom');
    expect(screen.getByRole('group', { name: 'Dates' })).toBeTruthy();
    expect(screen.getByText(/Whole days in Europe\/Paris, both days included/)).toBeTruthy();
    expect(document.querySelectorAll('input[type="datetime-local"]')).toHaveLength(0);
    fireEvent.change(screen.getByLabelText('From'), { target: { value: '2026-07-01' } });
    fireEvent.change(screen.getByLabelText('To'), { target: { value: '2026-07-31' } });
    expect(screen.getByRole('status').textContent).toBe('custom 2026-06-30T22:00:00Z 2026-07-31T22:00:00Z');
    expect((screen.getByLabelText('To') as HTMLInputElement).value).toBe('2026-07-31');
    await user.selectOptions(period, 'this_quarter');
    expect(screen.getByRole('status').textContent).toBe('this_quarter  ');
  });
  it('says when a copied run interval does not start on a whole day', () => {
    render(
      <PeriodPicker
        value={{ ...definition, period: 'custom', start: '2026-09-01T12:30:00Z', end: '2026-09-03T12:30:00Z' }}
        onChange={() => {}}
      />,
    );
    expect(screen.getByText(/changing a date uses whole days/)).toBeTruthy();
    expect((screen.getByLabelText('From') as HTMLInputElement).value).toBe('2026-09-01');
  });
});

describe('preview text and fixes', () => {
  const pre = (estimate: Partial<ReportPreflight['estimate']>, admitted = true): ReportPreflight => ({
    admitted,
    estimate: { known: true, current_requests: 0, limit: 0, ...estimate },
  });
  it('rounds counts and times so an estimate never looks exact', () => {
    expect(formatRequests(182_345)).toBe('182,000 requests');
    expect(formatRequests(1_234_567)).toBe('1.2 million requests');
    expect(formatRequests(1)).toBe('1 request');
    expect(formatRequests(940)).toBe('940 requests');
    expect(formatSeconds(0.2)).toBe('less than a second');
    expect(formatSeconds(2.4)).toBe('about 2 s');
    expect(formatSeconds(250)).toBe('about 4 min');
    expect(formatSeconds(4800)).toBe('about 1 h 20 min');
  });
  it('summarizes the total, the comparison period and the time', () => {
    expect(previewSummary(pre({ total_requests: 182_000, estimated_seconds: 2 }), false)).toBe(
      'About 182,000 requests · about 2 s',
    );
    expect(
      previewSummary(pre({ total_requests: 182_000, previous_total_requests: 1_200_000, estimated_seconds: null }), true),
    ).toBe('About 182,000 requests and 1.2 million in the comparison period');
    expect(previewSummary(pre({ total_requests: 0, estimated_seconds: 0.1 }), false)).toBe(
      'No matching requests · less than a second',
    );
  });
  it('turns the server suggestion into a one-click fix for the draft', () => {
    expect(previewFix('turn_off_compare', { ...definition, compare: true })).toEqual({
      label: 'Turn off comparison',
      patch: { compare: false },
    });
    expect(previewFix('turn_off_compare', definition)).toBeNull();
    expect(previewFix('shorten_period', definition)).toEqual({
      label: 'Use the last 7 days',
      patch: { period: 'last_7_days', start: '', end: '', source_period: undefined },
    });
    expect(previewFix('shorten_period', { ...definition, period: 'last_7_days' })?.label).toBe('Use yesterday only');
    expect(previewFix('shorten_period', { ...definition, period: 'today' })).toEqual({
      label: 'Choose a shorter period',
      focus: 'shorten_period',
    });
    expect(previewFix('fewer_groupings', { ...definition, dimensions: ['model', 'user'] })?.patch).toEqual({
      dimensions: ['model'],
    });
    expect(previewFix('narrow_filters', definition)?.focus).toBe('narrow_filters');
    expect(previewFix('retry', definition)).toBeNull();
  });
});

describe('useReportPreview', () => {
  function Harness({ initial }: { initial: ReportDefinition }) {
    const [d, setD] = useState(initial);
    const preview = useReportPreview(d);
    return (
      <>
        <ReportPreview
          id="p"
          definition={d}
          preview={preview}
          onApply={(patch) => setD((x) => ({ ...x, ...patch }))}
          onFocus={() => {}}
        />
        <button onClick={() => setD((x) => ({ ...x, compare: !x.compare }))}>toggle</button>
        <button onClick={() => setD((x) => ({ ...x, dimensions: [...x.dimensions, `d${x.dimensions.length}`] }))}>edit</button>
        <span data-testid="refused">{String(preview.refused)}</span>
      </>
    );
  }
  const mountHook = (d = definition) =>
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <Harness initial={d} />
      </QueryClientProvider>,
    );
  const estimateCalls = () => mock.get.mock.calls.filter(([path]) => path.startsWith('/api/v1/reports/estimate?'));
  const sent = (i: number) =>
    JSON.parse(new URLSearchParams(estimateCalls()[i]![0].split('?')[1]).get('definition')!) as ReportDefinition;

  it('checks once after edits settle and cancels a check the next edit makes stale', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const signals: AbortSignal[] = [];
    mock.get.mockImplementation((_path, opts) => {
      signals.push(opts!.signal!);
      return new Promise(() => {}) as never;
    });
    mountHook();
    // Opening checks right away.
    await waitFor(() => expect(estimateCalls()).toHaveLength(1));
    expect(screen.getByText('Checking size…')).toBeTruthy();
    // Three quick edits: no request until 600 ms after the last one.
    for (let i = 0; i < 3; i++) {
      fireEvent.click(screen.getByRole('button', { name: 'edit' }));
      await act(async () => {
        await vi.advanceTimersByTimeAsync(200);
      });
    }
    expect(estimateCalls()).toHaveLength(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(PREVIEW_DEBOUNCE_MS);
    });
    await waitFor(() => expect(estimateCalls()).toHaveLength(2));
    expect(sent(1).dimensions).toEqual(['model', 'd1', 'd2', 'd3']);
    // The first, now stale, check was aborted.
    expect(signals[0]!.aborted).toBe(true);
    expect(signals[1]!.aborted).toBe(false);
  });

  it('shows the refusal with its fix, applies the fix and re-checks', async () => {
    const user = userEvent.setup();
    mock.get.mockImplementation(async (path) => {
      const d = JSON.parse(new URLSearchParams(path.split('?')[1]).get('definition')!) as ReportDefinition;
      return (
        d.compare
          ? {
              admitted: false,
              cause: 'too_large',
              suggested_fix: 'turn_off_compare',
              message: 'This report with its comparison would read too many requests.',
              estimate: { known: true, current_requests: 900_000, limit: 250_000, total_requests: 900_000 },
            }
          : {
              admitted: true,
              estimate: { known: true, current_requests: 1, limit: 1, total_requests: 182_000, estimated_seconds: 2 },
            }
      ) as never;
    });
    mountHook({ ...definition, compare: true });
    expect(await screen.findByText('This report with its comparison would read too many requests.')).toBeTruthy();
    expect(screen.getByTestId('refused').textContent).toBe('true');
    await user.click(screen.getByRole('button', { name: 'Turn off comparison' }));
    expect(await screen.findByText('About 182,000 requests · about 2 s', undefined, { timeout: 3000 })).toBeTruthy();
    expect(screen.getByTestId('refused').textContent).toBe('false');
    expect(sent(estimateCalls().length - 1).compare).toBe(false);
  });

  it('hides the line quietly when the check fails', async () => {
    mock.get.mockRejectedValue(new Error('boom'));
    mountHook();
    await waitFor(() => expect(estimateCalls()).toHaveLength(1));
    await waitFor(() => expect(screen.queryByText('Checking size…')).toBeNull());
    expect(screen.getByRole('status').textContent).toBe('');
    expect(screen.getByTestId('refused').textContent).toBe('false');
  });
});

describe('FilterPicker', () => {
  const options: ReportOptions = {
    dimensions: {
      user: [{ id: 'u1', label: 'Alice Smith' }],
      provider: [
        { id: 'openai', label: 'OpenAI' },
        { id: 'anthropic', label: 'Anthropic' },
      ],
    },
    sampled: { user: true },
    unavailable: ['provider'],
  };
  function Harness({ id }: { id: string }) {
    const [values, setValues] = useState<string[]>([]);
    return (
      <>
        <FilterPicker
          id={id}
          label={id === 'user' ? 'User' : 'Provider'}
          options={options}
          scope="team"
          teamId="t1"
          values={values}
          onChange={setValues}
        />
        <output>{values.join(',')}</output>
      </>
    );
  }
  it('searches users on the server as you type, once the typing pauses', async () => {
    const user = userEvent.setup();
    mock.get.mockResolvedValue({ dimensions: { user: [{ id: 'u9', label: 'Ali Baba' }] } } as never);
    render(<Harness id="user" />);
    expect(screen.getByText('Some choices may be missing.')).toBeTruthy();
    await user.type(screen.getByRole('combobox', { name: 'Filter User' }), 'ali');
    await user.click(await screen.findByRole('option', { name: 'Ali Baba' }));
    const calls = mock.get.mock.calls.map(([p]) => p).filter((p) => p.includes('q='));
    expect(calls).toEqual(['/api/v1/reports/options?scope=team&team_id=t1&dim=user&q=ali&limit=50']);
    expect(screen.getAllByRole('status').at(-1)!.textContent).toBe('u9');
  });
  it('searches a complete short list without asking the server', async () => {
    const user = userEvent.setup();
    render(<Harness id="provider" />);
    expect(screen.getByText(/Choices can’t be listed right now. Some choices may be missing./)).toBeTruthy();
    await user.type(screen.getByRole('combobox', { name: 'Filter Provider' }), 'anth');
    await user.click(await screen.findByRole('option', { name: 'Anthropic' }));
    expect(screen.getAllByRole('status').at(-1)!.textContent).toBe('anthropic');
    expect(mock.get).not.toHaveBeenCalled();
  });
});

describe('TopNControl', () => {
  function Harness() {
    const [d, setD] = useState<ReportDefinition>({ ...definition, top_n: { executive: 5 } });
    return (
      <>
        <TopNControl
          value={d}
          metrics={[
            { id: 'requests', label: 'Requests' },
            { id: 'cost_usd', label: 'Spend' },
          ]}
          onChange={(patch) => setD((x) => ({ ...x, ...patch }))}
        />
        <output>{JSON.stringify({ top_n: d.top_n, top_n_metric: d.top_n_metric })}</output>
      </>
    );
  }
  it('writes the main table cap and ranking metric, keeping other tables', async () => {
    const user = userEvent.setup();
    render(<Harness />);
    const out = () => JSON.parse(screen.getByRole('status').textContent!) as Partial<ReportDefinition>;
    await user.click(screen.getByRole('checkbox', { name: 'Show only the top groups' }));
    expect(out().top_n).toEqual({ executive: 5, main: 10 });
    const count = screen.getByRole('spinbutton', { name: 'Number of groups' });
    await user.clear(count);
    await user.type(count, '25');
    expect(out().top_n).toEqual({ executive: 5, main: 25 });
    await user.selectOptions(screen.getByRole('combobox', { name: 'Rank groups by' }), 'cost_usd');
    expect(out().top_n_metric).toBe('cost_usd');
    await user.click(screen.getByRole('checkbox', { name: 'Show only the top groups' }));
    expect(out().top_n).toEqual({ executive: 5 });
  });
});

it('keeps builder controls inside a 390 px phone', () => {
  const css = readFileSync(join(__dirname, 'builder.css'), 'utf8');
  expect(css).toMatch(/\.report-chips \{[^}]*flex-wrap: wrap;/);
  expect(css).toMatch(/\.report-chip \{[^}]*max-width: 100%;[^}]*overflow-wrap: anywhere;/);
  expect(css).toMatch(/\.report-date-range-inputs \{[^}]*flex-wrap: wrap;/);
  expect(css).toMatch(/\.report-preview \{[^}]*flex-wrap: wrap;[^}]*min-height: 1\.75rem;/);
  expect(css).toMatch(/\.report-top-n-inputs \{[^}]*flex-wrap: wrap;/);
  // Touch targets: chips and their remove buttons stay finger-sized.
  expect(css).toMatch(/\.report-chip \{[^}]*min-height: 36px;/);
  expect(css).toMatch(/\.report-chip-remove \{[^}]*min-width: 28px;/);
  expect(css).not.toMatch(/(?<!max-)width:\s*\d{3,}px/);
});
