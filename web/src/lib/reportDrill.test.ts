import { describe, expect, it } from 'vitest';
import type { ReportDefinition } from './reports';
import { bucketRange, drillCrumbs, listText, nextDimensionChoices, requestLogLink, type ReportDrill } from './reportDrill';

const label = (id: string) => ({ team: 'Team', model: 'Model', user: 'User', project: 'Project', day: 'Day' })[id] ?? id;

function definition(patch: Partial<ReportDefinition> = {}): ReportDefinition {
  return {
    version: 1,
    name: 'Executive overview',
    template: 'executive',
    scope: 'organization',
    period: 'custom',
    start: '2026-11-01T00:00:00Z',
    end: '2026-12-01T00:00:00Z',
    timezone: 'UTC',
    compare: false,
    group_mode: 'historical',
    dimensions: ['team'],
    metrics: ['requests'],
    filters: {},
    sections: [],
    scenario_discount_percent: 0,
    ...patch,
  };
}
const params = (href: string) => new URLSearchParams(href.split('?')[1]);

describe('drill crumbs', () => {
  it('names the starting report, then one crumb per level; the last is current', () => {
    const drill: ReportDrill = {
      parent_run_id: 'r1',
      root_run_id: 'r0',
      root_name: 'Executive overview',
      path: [
        { run_id: 'r1', dimension: 'team', value: 't-eng', label: 'Engineering', next_dimension: 'model' },
        { run_id: 'r2', dimension: 'model', value: 'gpt-x', label: '', next_dimension: 'user' },
      ],
    };
    expect(drillCrumbs(drill, label)).toEqual([
      { runID: 'r0', text: 'Executive overview', current: false },
      { runID: 'r1', text: 'Team: Engineering', current: false },
      { runID: 'r2', text: 'Model: gpt-x', current: true },
    ]);
    expect(drillCrumbs(null, label)).toEqual([]);
  });
});

describe('next groupings', () => {
  const catalog = ['user', 'team', 'model', 'day', 'project', 'status'].map((id) => ({ id, label: label(id) }));
  it('suggests common groupings and leaves out the drilled and one-value dimensions', () => {
    const { suggested, more } = nextDimensionChoices(
      'team',
      definition({ filters: { model: ['gpt-x'], project: ['a', 'b'] } }),
      catalog,
    );
    expect(suggested.map((c) => c.id)).toEqual(['user', 'day']);
    expect(more.map((c) => c.id)).toEqual(['project', 'status']);
  });
});

describe('request log link', () => {
  it('carries the period, the filters and the picked value', () => {
    const run = {
      owner_user_id: 'u-owner',
      definition: definition({ filters: { status: ['429'] } }),
      result: { start: '2026-11-01T00:00:00Z', end: '2026-12-01T00:00:00Z' },
    };
    const link = requestLogLink(run, { dimension: 'model', value: 'm-1' }, label, 'Executive overview › Model: gpt-x');
    expect(link.href.startsWith('/admin/requests?')).toBe(true);
    expect(link.notApplied).toEqual([]);
    const p = params(link.href);
    expect(Object.fromEntries(p)).toEqual({
      range: 'custom',
      start: '2026-11-01T00:00:00.000Z',
      end: '2026-11-30T23:59:59.999Z',
      model_id: 'm-1',
      status: '429',
      report: 'Executive overview › Model: gpt-x',
    });
  });

  it('keeps a personal or team report to its person or team', () => {
    const self = requestLogLink({ owner_user_id: 'u-owner', definition: definition({ scope: 'self' }) }, null, label);
    expect(params(self.href).get('user')).toBe('u-owner');
    const team = requestLogLink(
      { owner_user_id: 'u-owner', definition: definition({ scope: 'team', team_id: 't-ops' }) },
      { dimension: 'user', value: 'u-2' },
      label,
    );
    expect(params(team.href).get('team')).toBe('t-ops');
    expect(params(team.href).get('user')).toBe('u-2');
  });

  it('names the filters the request log cannot apply instead of dropping them', () => {
    const link = requestLogLink(
      {
        owner_user_id: 'u',
        definition: definition({ filters: { project: ['apollo'], model: ['a', 'b'], team: ['(unknown)'] } }),
      },
      { dimension: 'user', value: 'u-2' },
      label,
    );
    expect(link.notApplied).toEqual(['Model', 'Project', 'Team']);
    const p = params(link.href);
    expect(p.get('unfiltered')).toBe('model, project and team');
    expect(p.get('user')).toBe('u-2');
    expect(p.has('model_id')).toBe(false);
    expect(p.has('team')).toBe(false);
  });

  it('narrows the period to a picked day in the report timezone', () => {
    // US daylight saving time ends on 2026-11-01: that day is 25 hours long.
    const link = requestLogLink(
      { owner_user_id: 'u', definition: definition({ timezone: 'America/New_York', start: '2026-10-01T04:00:00Z' }) },
      { dimension: 'day', value: '2026-11-01' },
      label,
    );
    const p = params(link.href);
    expect(p.get('start')).toBe('2026-11-01T04:00:00.000Z');
    expect(p.get('end')).toBe('2026-11-02T04:59:59.999Z');
    expect(link.notApplied).toEqual([]);
  });

  it('reads week and month buckets', () => {
    expect(bucketRange('week', '2026-11-16', 'UTC')).toEqual([Date.UTC(2026, 10, 16), Date.UTC(2026, 10, 23)]);
    expect(bucketRange('month', '2026-12', 'Europe/Zurich')).toEqual([Date.UTC(2026, 10, 30, 23), Date.UTC(2026, 11, 31, 23)]);
    expect(bucketRange('day', 'yesterday', 'UTC')).toBeNull();
  });

  it('lists in plain words', () => {
    expect(listText(['Project'])).toBe('project');
    expect(listText(['Project', 'Endpoint'])).toBe('project and endpoint');
  });
});
