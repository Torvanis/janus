import { expect, it } from 'vitest';
import {
  durationSeconds,
  exactPrecisionAllowed,
  formatDuration,
  formatEstimate,
  formatRowsRead,
  formatStartEstimate,
  formatTimeLeft,
  progressPercent,
  runPhase,
  runProgressText,
  timeMs,
  type ReportRun,
} from './reports';

const base = {
  id: 'r',
  owner_user_id: 'me',
  definition: {} as ReportRun['definition'],
  created_at: '2026-11-24T16:00:00Z',
  attempts: 0,
};

it('formats durations in plain units and never negative', () => {
  expect(formatDuration(0)).toBe('under 1 s');
  expect(formatDuration(0.35)).toBe('under 1 s');
  expect(formatDuration(0.75)).toBe('under 1 s');
  expect(formatDuration(1)).toBe('1 s');
  expect(formatDuration(45.9)).toBe('45 s');
  expect(formatDuration(72)).toBe('1 min 12 s');
  expect(formatDuration(120)).toBe('2 min');
  expect(formatDuration(3725)).toBe('1 h 2 min');
  expect(formatDuration(7200)).toBe('2 h');
  expect(formatDuration(90061)).toBe('1 d 1 h');
  expect(formatDuration(-30)).toBe('under 1 s');
  expect(formatDuration(Number.NaN)).toBe('0 s');
});

it('treats missing and zero-value timestamps as no time at all', () => {
  expect(timeMs(null)).toBeNull();
  expect(timeMs('')).toBeNull();
  expect(timeMs('0001-01-01T00:00:00Z')).toBeNull();
  expect(timeMs('not a date')).toBeNull();
  expect(timeMs('2026-11-24T16:00:00Z')).toBe(Date.parse('2026-11-24T16:00:00Z'));
  expect(durationSeconds('0001-01-01T00:00:00Z', Date.parse('2026-11-24T16:00:00Z'))).toBeNull();
  expect(durationSeconds('2026-11-24T16:00:10Z', '2026-11-24T16:00:00Z')).toBe(0);
});

it('describes queued, running and finishing runs without inventing a clock', () => {
  const now = Date.parse('2026-11-24T16:01:12Z');
  // Regression: a queued run used to show "Elapsed 63931132800s" from a year-1 start time.
  expect(runProgressText({ ...base, status: 'queued', queue_position: null, started_at: '0001-01-01T00:00:00Z' }, now)).toBe(
    'Waiting in queue',
  );
  expect(runProgressText({ ...base, status: 'queued', queue_position: 3, started_at: null }, now)).toBe(
    'Waiting in queue · position 3',
  );
  expect(runProgressText({ ...base, status: 'running', phase: 'running', started_at: '2026-11-24T16:00:00Z' }, now)).toBe(
    'Reading data · 1 min 12 s',
  );
  expect(runProgressText({ ...base, status: 'running', phase: 'running', started_at: null }, now)).toBe('Reading data');
  expect(runProgressText({ ...base, status: 'running', phase: 'running', started_at: '0001-01-01T00:00:00Z' }, now)).toBe(
    'Reading data',
  );
  expect(runProgressText({ ...base, status: 'running', phase: 'running', started_at: '2026-11-24T18:00:00Z' }, now)).toBe(
    'Reading data · under 1 s',
  );
  expect(runProgressText({ ...base, status: 'running', phase: 'running', started_at: '2026-11-24T13:00:00Z' }, now)).toBe(
    'Reading data · 3 h 1 min',
  );
  expect(runProgressText({ ...base, status: 'running', phase: 'finishing', started_at: '2026-11-24T16:00:00Z' }, now)).toBe(
    'Saving the result…',
  );
});

it('formats a pre-flight estimate with grouped numbers', () => {
  expect(formatEstimate({ known: true, current_requests: 1240000, previous_requests: null, limit: 250000 })).toBe(
    'about 1,240,000 requests; limit 250,000',
  );
  expect(formatEstimate({ known: true, current_requests: 300000, previous_requests: 280000, limit: 250000 })).toBe(
    'about 300,000 requests (previous period about 280,000); limit 250,000',
  );
  expect(formatEstimate({ known: false, current_requests: 0, limit: 250000 })).toBe('');
  expect(formatEstimate(undefined)).toBe('');
});

it('names each phase and maps the legacy running and finishing phases', () => {
  const run = (phase: ReportRun['phase'], status: ReportRun['status'] = 'running') =>
    runProgressText({ ...base, status, phase, started_at: null }, null);
  expect(run('planning')).toBe('Planning…');
  expect(run('scanning')).toBe('Reading data');
  expect(run('merging')).toBe('Combining results');
  expect(run('saving')).toBe('Saving the result…');
  expect(run('running')).toBe('Reading data');
  expect(run('finishing')).toBe('Saving the result…');
  expect(run(undefined)).toBe('Reading data');
  expect(runPhase({ status: 'running', phase: 'finishing' })).toBe('saving');
  expect(runPhase({ status: 'running', phase: 'running' })).toBe('scanning');
  expect(runPhase({ status: 'queued', phase: 'planning' })).toBe('queued');
  expect(runPhase({ status: 'complete', phase: 'saving' })).toBe('done');
});

it('says time left only from the server estimate, rounded and capped', () => {
  expect(formatTimeLeft(null)).toBe('Estimating time left…');
  expect(formatTimeLeft(undefined)).toBe('Estimating time left…');
  expect(formatTimeLeft(-20)).toBe('Almost done');
  expect(formatTimeLeft(0)).toBe('Almost done');
  expect(formatTimeLeft(4)).toBe('About 5 s left');
  expect(formatTimeLeft(41)).toBe('About 40 s left');
  expect(formatTimeLeft(59)).toBe('About 60 s left');
  expect(formatTimeLeft(170)).toBe('About 3 min left');
  expect(formatTimeLeft(3 * 3600 + 22 * 60)).toBe('About 3 h 20 min left');
  expect(formatTimeLeft(6 * 3600)).toBe('About 6 h left');
  expect(formatTimeLeft(6 * 3600 + 1)).toBe('More than 6 hours left');
  expect(formatTimeLeft(1e9)).toBe('More than 6 hours left');
});

it('adds the queue start estimate only when the server gives one', () => {
  const queued = { ...base, status: 'queued' as const, queue_position: 2 };
  expect(runProgressText({ ...queued, eta_start_seconds: 70 }, null)).toBe(
    'Waiting in queue · position 2 · starts in about 1 min',
  );
  expect(runProgressText({ ...queued, eta_start_seconds: null }, null)).toBe('Waiting in queue · position 2');
  expect(runProgressText({ ...queued, queue_position: null, eta_start_seconds: 30 }, null)).toBe(
    'Waiting in queue · starts in about 30 s',
  );
  expect(formatStartEstimate(0)).toBe('starts soon');
  expect(formatStartEstimate(7 * 3600)).toBe('starts in more than 6 hours');
  expect(formatStartEstimate(undefined)).toBe('');
});

it('reads rows and progress in plain numbers, never inventing a total', () => {
  expect(formatRowsRead(1_234_567)).toBe('1.2 million requests read');
  expect(formatRowsRead(3412)).toBe('3,412 requests read');
  expect(formatRowsRead(1)).toBe('1 request read');
  expect(formatRowsRead(2_500_000_000)).toBe('2.5 billion requests read');
  expect(formatRowsRead(0)).toBe('');
  const progress = { done: 40, total: 100, percent: 40, unit: 'rows', chunks_done: 2, chunks_total: 5 };
  expect(progressPercent({ ...base, status: 'running', progress })).toBe(40);
  expect(progressPercent({ ...base, status: 'running', progress: { ...progress, total: 0, percent: 0 } })).toBeNull();
  expect(progressPercent({ ...base, status: 'running' })).toBeNull();
  expect(progressPercent({ ...base, status: 'running', progress: { ...progress, percent: 140 } })).toBe(100);
});

it('allows exact precision only for periods up to 7 days', () => {
  expect(exactPrecisionAllowed({ period: 'last_7_days' })).toBe(true);
  expect(exactPrecisionAllowed({ period: 'today' })).toBe(true);
  expect(exactPrecisionAllowed({ period: 'yesterday' })).toBe(true);
  expect(exactPrecisionAllowed({ period: 'this_month' })).toBe(false);
  expect(exactPrecisionAllowed({ period: 'last_30_days' })).toBe(false);
  expect(exactPrecisionAllowed({ period: 'previous_month' })).toBe(false);
  expect(exactPrecisionAllowed({ period: 'custom', start: '2026-11-01T00:00:00Z', end: '2026-11-08T00:00:00Z' })).toBe(true);
  expect(exactPrecisionAllowed({ period: 'custom', start: '2026-11-01T00:00:00Z', end: '2026-11-08T00:00:01Z' })).toBe(false);
  expect(exactPrecisionAllowed({ period: 'custom', start: '', end: '' })).toBe(false);
});
