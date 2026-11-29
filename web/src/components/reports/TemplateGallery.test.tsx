import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api, ApiError } from '../../lib/api';
import type { Catalog, ReportDefinition, SavedReport } from '../../lib/reports';
import type { OrgTemplate } from '../../lib/reportGallery';
import { PublishTemplateDialog, TemplateGallery } from './TemplateGallery';

vi.mock('../../lib/api', async (original) => ({
  ...(await original<typeof import('../../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), del: vi.fn() },
}));
const mock = vi.mocked(api);

const def = (template: string, name: string): ReportDefinition => ({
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
  dimensions: ['model'],
  metrics: ['requests'],
  filters: {},
  sections: [template],
  scenario_discount_percent: 0,
});
const catalog: Catalog = {
  version: 1,
  dimensions: [{ id: 'model', label: 'Model', unit: '', description: '' }],
  metrics: [{ id: 'requests', label: 'Requests', unit: 'count', description: '' }],
  templates: [def('usage', 'Usage'), def('forecast', 'Spend forecast'), def('reliability', 'Reliability')],
};
const org: OrgTemplate = {
  id: 'o1',
  name: 'Team spend review',
  question: 'Which teams spent the most?',
  category: 'spending',
  version: 3,
  template: 'usage',
  sections: ['usage'],
  dimensions: ['model'],
  metrics: ['requests'],
  scope: 'organization',
  updated_at: '2026-11-01T00:00:00Z',
  updated_by_name: 'Ada',
};
const saved: SavedReport = {
  id: 'r1',
  owner_user_id: 'me',
  definition: def('usage', 'My usage'),
  shared: false,
  revision: 1,
  created_at: '',
  updated_at: '',
};

function mount(node: React.ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  render(<QueryClientProvider client={client}>{node}</QueryClientProvider>);
}
beforeEach(() => vi.resetAllMocks());
afterEach(cleanup);

it('groups templates by category with badges, search and category chips', async () => {
  const user = userEvent.setup();
  mount(<TemplateGallery catalog={catalog} orgTemplates={[org]} admin={false} savedReports={[]} onStart={vi.fn()} />);
  const groups = screen.getAllByRole('heading', { level: 3 }).map((h) => h.textContent);
  expect(groups).toEqual(['Spending and budgets 2', 'Usage and adoption 1', 'Reliability and performance 1']);
  const spending = screen.getByRole('region', { name: /Spending and budgets/ });
  const cards = within(spending).getAllByRole('article');
  expect(cards.map((c) => c.getAttribute('aria-label'))).toEqual(['Team spend review', 'Spend forecast']);
  expect(within(cards[0]!).getByText('Organization')).toBeTruthy();
  expect(within(cards[1]!).getByText('Built-in')).toBeTruthy();
  expect(within(cards[0]!).getByText('Which teams spent the most?')).toBeTruthy();
  expect(within(cards[1]!).getByText('Will spending stay within budget by the end of the month?')).toBeTruthy();
  expect(within(cards[1]!).getByText(/Spend forecast section · by model · requests/)).toBeTruthy();

  await user.type(screen.getByRole('searchbox', { name: 'Search templates' }), 'errors');
  expect(screen.getAllByRole('article').map((c) => c.getAttribute('aria-label'))).toEqual(['Reliability']);
  expect(screen.getByText('1 of 4 templates')).toBeTruthy();
  await user.clear(screen.getByRole('searchbox', { name: 'Search templates' }));

  const chips = screen.getByRole('group', { name: 'Template categories' });
  await user.click(within(chips).getByRole('button', { name: /Usage and adoption/ }));
  expect(
    within(chips)
      .getByRole('button', { name: /Usage and adoption/ })
      .getAttribute('aria-pressed'),
  ).toBe('true');
  expect(screen.getAllByRole('article').map((c) => c.getAttribute('aria-label'))).toEqual(['Usage']);
  await user.type(screen.getByRole('searchbox', { name: 'Search templates' }), 'nothing like this');
  expect(screen.getByText('No templates match your search.')).toBeTruthy();
  await user.click(screen.getByRole('button', { name: 'Clear search' }));
  expect(screen.getAllByRole('article')).toHaveLength(4);
});

it('opens built-in templates at once and duplicates them as a copy', async () => {
  const user = userEvent.setup();
  const onStart = vi.fn();
  mount(<TemplateGallery catalog={catalog} orgTemplates={[]} admin={false} savedReports={[]} onStart={onStart} />);
  await user.click(screen.getByRole('button', { name: 'Use Usage' }));
  expect(onStart).toHaveBeenLastCalledWith({ definition: catalog.templates[0] });
  await user.click(screen.getByRole('button', { name: 'Duplicate Usage' }));
  expect(onStart.mock.lastCall![0].definition.name).toBe('Copy of Usage');
  expect(mock.post).not.toHaveBeenCalled();
});

it('fits organization templates to the person through the server and shows what changed', async () => {
  const user = userEvent.setup();
  const onStart = vi.fn();
  const fitted = { ...def('usage', 'Team spend review'), scope: 'self' as const };
  mock.post.mockResolvedValue({ definition: fitted, adjustments: ['It now covers only your own activity.'] } as never);
  mount(<TemplateGallery catalog={catalog} orgTemplates={[org]} admin={false} savedReports={[]} onStart={onStart} />);
  await user.click(screen.getByRole('button', { name: 'Use Team spend review' }));
  await waitFor(() => expect(onStart).toHaveBeenCalled());
  expect(mock.post).toHaveBeenCalledWith('/api/v1/reports/org-templates/o1/use', {});
  expect(onStart.mock.lastCall![0]).toEqual({ definition: fitted, notice: 'It now covers only your own activity.' });
  await user.click(screen.getByRole('button', { name: 'Duplicate Team spend review' }));
  await waitFor(() => expect(onStart.mock.lastCall![0].definition.name).toBe('Copy of Team spend review'));
  // People who are not administrators get no publishing controls.
  expect(screen.queryByRole('button', { name: /Edit Team spend review/ })).toBeNull();
  expect(screen.queryByRole('button', { name: /Unpublish/ })).toBeNull();
  expect(screen.queryByText(/Version 3/)).toBeNull();
});

it('reports a template the server refuses instead of opening it', async () => {
  const user = userEvent.setup();
  const onStart = vi.fn();
  mock.post.mockRejectedValue(
    new ApiError(422, {
      code: 'template_unavailable',
      type: 'invalid_request_error',
      message: 'This template cannot be used with your access.',
    }),
  );
  mount(<TemplateGallery catalog={catalog} orgTemplates={[org]} admin={false} savedReports={[]} onStart={onStart} />);
  await user.click(screen.getByRole('button', { name: 'Use Team spend review' }));
  expect((await screen.findByRole('alert')).textContent).toContain('cannot be used with your access');
  expect(onStart).not.toHaveBeenCalled();
});

it('lets administrators edit (a new version) and unpublish organization templates', async () => {
  const user = userEvent.setup();
  mock.put.mockResolvedValue({ template: { ...org, version: 4, question: 'Who spent most?' } } as never);
  mock.del.mockResolvedValue(undefined as never);
  mount(<TemplateGallery catalog={catalog} orgTemplates={[org]} admin savedReports={[saved]} onStart={vi.fn()} />);
  expect(screen.getByText('Version 3 · updated by Ada')).toBeTruthy();
  await user.click(screen.getByRole('button', { name: 'Edit Team spend review' }));
  const dialog = screen.getByRole('dialog', { name: 'Edit Team spend review' });
  const question = within(dialog).getByRole('textbox', { name: /Question it answers/ });
  await user.clear(question);
  await user.type(question, 'Who spent most?');
  await user.selectOptions(within(dialog).getByRole('combobox', { name: /Report settings/ }), 'r1');
  await user.click(within(dialog).getByRole('button', { name: 'Save new version' }));
  await waitFor(() =>
    expect(mock.put).toHaveBeenCalledWith('/api/v1/reports/org-templates/o1', {
      name: 'Team spend review',
      question: 'Who spent most?',
      category: 'spending',
      version: 3,
      report_id: 'r1',
    }),
  );
  expect(await within(dialog).findByText('Team spend review is updated (version 4).')).toBeTruthy();
  await user.click(within(dialog).getByRole('button', { name: 'Done' }));

  await user.click(screen.getByRole('button', { name: 'Unpublish Team spend review' }));
  await user.click(screen.getByRole('button', { name: 'Confirm' }));
  await waitFor(() => expect(mock.del).toHaveBeenCalledWith('/api/v1/reports/org-templates/o1'));
});

it('publishes a saved report with a name, question and category', async () => {
  const user = userEvent.setup();
  mock.post
    .mockRejectedValueOnce(
      new ApiError(409, {
        code: 'name_taken',
        type: 'invalid_request_error',
        message: 'Another organization template already has this name. Choose a different name.',
      }),
    )
    .mockResolvedValueOnce({ template: { ...org, name: 'Usage by model', version: 1 } } as never);
  mount(<PublishTemplateDialog mode={{ kind: 'publish', report: saved }} savedReports={[]} onClose={vi.fn()} />);
  const dialog = screen.getByRole('dialog', { name: 'Publish as organization template' });
  const name = within(dialog).getByRole('textbox', { name: /Template name/ });
  expect((name as HTMLInputElement).value).toBe('My usage');
  expect((within(dialog).getByRole('combobox', { name: 'Category' }) as HTMLSelectElement).value).toBe('organization');
  await user.clear(name);
  expect(within(dialog).getByRole('button', { name: 'Publish' })).toHaveProperty('disabled', true);
  await user.type(name, 'Usage by model');
  await user.type(within(dialog).getByRole('textbox', { name: /Question it answers/ }), 'Which models are used most?');
  await user.selectOptions(within(dialog).getByRole('combobox', { name: 'Category' }), 'usage');
  await user.click(within(dialog).getByRole('button', { name: 'Publish' }));
  expect((await within(dialog).findByRole('alert')).textContent).toContain('already has this name');
  await user.click(within(dialog).getByRole('button', { name: 'Publish' }));
  expect(await within(dialog).findByText("Usage by model is now in everyone's template gallery.")).toBeTruthy();
  expect(mock.post).toHaveBeenLastCalledWith('/api/v1/reports/org-templates', {
    name: 'Usage by model',
    question: 'Which models are used most?',
    category: 'usage',
    report_id: 'r1',
  });
});
