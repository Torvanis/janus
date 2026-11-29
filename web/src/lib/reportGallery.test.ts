import { describe, expect, it } from 'vitest';
import type { Catalog, ReportDefinition } from './reports';
import {
  copyName,
  duplicateDefinition,
  filterGallery,
  galleryChips,
  galleryItems,
  groupGallery,
  templateQuestions,
  whatYouGet,
  type OrgTemplate,
} from './reportGallery';

const def = (template: string, name: string, extra: Partial<ReportDefinition> = {}): ReportDefinition => ({
  version: 1,
  name,
  template,
  scope: 'self',
  team_id: '',
  period: 'last_30_days',
  start: '',
  end: '',
  timezone: 'UTC',
  compare: false,
  group_mode: 'historical',
  dimensions: ['day'],
  metrics: ['requests', 'cost_usd'],
  filters: {},
  sections: [template],
  scenario_discount_percent: 0,
  ...extra,
});
const ids =
  'executive usage adoption portfolio quotas reliability efficiency integrations governance data_quality team_usage forecast chargeback security provider_sla migration credentials'.split(
    ' ',
  );
const catalog: Catalog = {
  version: 1,
  dimensions: [
    { id: 'day', label: 'Day', unit: '', description: '' },
    { id: 'team', label: 'Team', unit: '', description: '' },
  ],
  metrics: [
    { id: 'requests', label: 'Requests', unit: 'count', description: '' },
    { id: 'cost_usd', label: 'Recorded cost (USD)', unit: 'USD', description: '' },
  ],
  templates: ids.map((id) => def(id, id === 'forecast' ? 'Spend forecast' : `T ${id}`)),
};
const org: OrgTemplate = {
  id: 'o1',
  name: 'Monthly team spend',
  question: 'Which teams spent the most?',
  category: 'spending',
  version: 2,
  template: 'usage',
  sections: ['forecast'],
  dimensions: ['team'],
  metrics: ['cost_usd'],
  scope: 'organization',
  updated_at: '2026-11-01T00:00:00Z',
};

describe('template gallery', () => {
  it('places every built-in template in a category and gives each one a question', () => {
    const items = galleryItems(catalog, []);
    expect(items).toHaveLength(17);
    for (const id of ids) expect(templateQuestions[id]).toBeTruthy();
    const groups = groupGallery(items);
    expect(groups.map((g) => g.label)).toEqual([
      'Spending and budgets',
      'Usage and adoption',
      'Reliability and performance',
      'Security and governance',
      'Data quality',
    ]);
    expect(groups.reduce((n, g) => n + g.items.length, 0)).toBe(17);
    expect(groups.find((g) => g.id === 'security')!.items.map((i) => i.builtin!.template)).toEqual([
      'governance',
      'security',
      'credentials',
    ]);
  });

  it('puts organization templates first in their category and adds the organization group when used', () => {
    const items = galleryItems(catalog, [org, { ...org, id: 'o2', name: 'Board pack', category: 'organization' }]);
    const groups = groupGallery(items);
    expect(groups[0]!.items[0]!.kind).toBe('organization');
    expect(groups[0]!.items[0]!.name).toBe('Monthly team spend');
    expect(groups.at(-1)!.label).toBe('Organization templates');
    expect(galleryChips(items).map((c) => `${c.label} ${c.count}`)).toEqual([
      'All 19',
      'Spending and budgets 5',
      'Usage and adoption 6',
      'Reliability and performance 3',
      'Security and governance 3',
      'Data quality 1',
      'Organization templates 1',
    ]);
    // An unknown category from the server lands in Organization templates.
    expect(galleryItems(catalog, [{ ...org, category: 'other' }])[0]!.category).toBe('organization');
  });

  it('searches names, questions and what you get, and narrows by chip', () => {
    const items = galleryItems(catalog, [org]);
    expect(filterGallery(items, 'teams spent', 'all').map((i) => i.name)).toEqual(['Monthly team spend']);
    expect(filterGallery(items, 'BUDGET', 'all').map((i) => i.name)).toContain('Spend forecast');
    expect(filterGallery(items, '', 'reliability')).toHaveLength(3);
    expect(filterGallery(items, 'teams spent', 'reliability')).toHaveLength(0);
    // "What you get" (sections) is searchable too.
    expect(filterGallery(items, 'forecast section', 'all').map((i) => i.name)).toEqual(['Monthly team spend', 'Spend forecast']);
  });

  it('describes what a template produces in one line', () => {
    expect(whatYouGet(org, catalog)).toBe('Spend forecast section · by team · recorded cost (USD)');
    expect(whatYouGet({ template: 'x', sections: ['a', 'b', 'c'], dimensions: [], metrics: [] })).toBe(
      'a, b and 1 more sections',
    );
  });
});

describe('duplicate', () => {
  it('names a copy and numbers repeats', () => {
    expect(copyName('Usage')).toBe('Copy of Usage');
    expect(copyName('Copy of Usage', ['Copy of Usage'])).toBe('Copy of Usage (2)');
    expect(copyName('Usage', ['copy of usage', 'Copy of Usage (2)'])).toBe('Copy of Usage (3)');
  });

  it('keeps a copy within the scope the person may use', () => {
    const team = def('usage', 'Team report', { scope: 'team', team_id: 't9', parameters: ['team', 'model'] });
    const mine = duplicateDefinition(team, { admin: false, ledTeams: ['t1'] });
    expect(mine.narrowed).toBe(true);
    expect(mine.definition).toMatchObject({ name: 'Copy of Team report', scope: 'self', team_id: '', parameters: ['model'] });
    expect(duplicateDefinition(team, { admin: false, ledTeams: ['t9'] }).definition.scope).toBe('team');
    const orgWide = def('usage', 'Org', { scope: 'organization' });
    expect(duplicateDefinition(orgWide, { admin: false, ledTeams: [] }).definition.scope).toBe('self');
    expect(duplicateDefinition(orgWide, { admin: true, ledTeams: [] })).toMatchObject({
      narrowed: false,
      definition: { scope: 'organization' },
    });
  });
});
