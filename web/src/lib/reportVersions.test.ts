import { describe, expect, it } from 'vitest';
import { describeChanges } from './reportVersions';
import type { ReportDefinition } from './reports';

const base: ReportDefinition = {
  version: 1,
  name: 'Team spend',
  template: 'spend',
  scope: 'team',
  team_id: 't1',
  period: 'last_7_days',
  timezone: 'UTC',
  compare: false,
  group_mode: 'historical',
  dimensions: ['model'],
  metrics: ['requests'],
  filters: {},
  sections: ['summary'],
  scenario_discount_percent: 0,
};

describe('describeChanges', () => {
  it('names a changed period in plain words', () => {
    expect(describeChanges(base, { ...base, period: 'last_30_days' })).toEqual(['Period: Last 7 days → Last 30 days']);
  });

  it('lists added and removed metrics with catalog labels', () => {
    const lines = describeChanges(base, { ...base, metrics: ['cost_usd'] }, { cost_usd: 'Cost', requests: 'Requests' });
    expect(lines).toEqual(['Metrics: added Cost; removed Requests']);
  });

  it('falls back to readable ids and reports reordering', () => {
    expect(describeChanges({ ...base, dimensions: ['model', 'user'] }, { ...base, dimensions: ['user', 'model'] })).toEqual([
      'Group by: order changed',
    ]);
    expect(describeChanges(base, { ...base, sections: ['summary', 'top_users'] })).toEqual(['Sections: added Top users']);
  });

  it('covers scope, team, compare, team membership, filters, discount and name', () => {
    const after: ReportDefinition = {
      ...base,
      name: 'Org spend',
      scope: 'organization',
      compare: true,
      group_mode: 'current',
      filters: { model: ['gpt-4o'] },
      scenario_discount_percent: 10,
    };
    expect(describeChanges(base, after, { model: 'Model' })).toEqual([
      'Name: Team spend → Org spend',
      'Who: Team → Organization',
      'Compare with the previous period: Off → On',
      'Team membership: At the time of each request → As of today',
      'Filter Model: added gpt-4o',
      'What-if discount: 0% → 10%',
    ]);
    expect(describeChanges(base, { ...base, team_id: 't2' })).toEqual(['Team: a different team']);
  });

  it('shows custom dates and returns nothing when settings are equal', () => {
    const custom = { ...base, period: 'custom' as const, start: '2026-11-01T00:00:00Z', end: '2026-11-08T00:00:00Z' };
    expect(describeChanges(base, custom)).toEqual(['Period: Last 7 days → 2026-11-01 to 2026-11-08']);
    expect(describeChanges(base, { ...base })).toEqual([]);
  });

  it('uses no version-control words', () => {
    const lines = describeChanges(base, { ...base, period: 'previous_month', metrics: [] }).join(' ');
    expect(lines).not.toMatch(/\b(revert|commit|diff)\b/i);
  });
});
