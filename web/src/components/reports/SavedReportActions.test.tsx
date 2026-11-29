import { cleanup, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { readFileSync } from 'node:fs';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { SavedReportActions } from './SavedReportActions';

const drillCSS = readFileSync('src/components/reports/drill.css', 'utf8');

function viewport(narrow: boolean) {
  vi.stubGlobal(
    'matchMedia',
    vi.fn((query: string) => ({
      matches: narrow && query === '(max-width: 600px)',
      media: query,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    })),
  );
}

beforeEach(() => {
  // The Versions panel loads on open; these tests only need it to open.
  vi.stubGlobal(
    'fetch',
    vi.fn(() => new Promise(() => {})),
  );
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const report = {
  id: 'saved',
  revision: 3,
  definition: {
    version: 1,
    name: 'Usage overview',
    template: 'usage',
    scope: 'self',
    period: 'last_30_days',
    timezone: 'UTC',
    compare: false,
    group_mode: 'historical',
    dimensions: ['model'],
    metrics: ['requests'],
    filters: {},
    sections: [],
    scenario_discount_percent: 0,
  },
} as never;

function mount(extra: Partial<Parameters<typeof SavedReportActions>[0]> = {}) {
  const handlers = {
    onOpenLatest: vi.fn(),
    onRun: vi.fn(),
    onEdit: vi.fn(),
    onDuplicate: vi.fn(),
    onPublish: vi.fn(),
    onSchedule: vi.fn(),
    onDelete: vi.fn(),
  };
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <SavedReportActions
        report={report}
        canRestore
        running={false}
        runDisabled={false}
        editLabel="Edit"
        {...handlers}
        {...extra}
      />
    </QueryClientProvider>,
  );
  return handlers;
}

const secondary = [
  'Edit Usage overview',
  'Duplicate Usage overview',
  'Versions of Usage overview',
  'Publish Usage overview as an organization template',
  'Schedule Usage overview',
  'Delete Usage overview',
];

it('keeps every action inline on wide screens', () => {
  viewport(false);
  mount();
  for (const name of ['Open latest Usage overview', 'Run Usage overview now', ...secondary]) {
    expect(screen.getByRole('button', { name })).toBeTruthy();
  }
  expect(screen.queryByRole('button', { name: 'More actions for Usage overview' })).toBeNull();
});

it('shows the two primary actions and More on phones, with the rest in a sheet', async () => {
  viewport(true);
  const user = userEvent.setup();
  const h = mount();
  expect(screen.getByRole('button', { name: 'Open latest Usage overview' })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Run Usage overview now' })).toBeTruthy();
  for (const name of secondary) expect(screen.queryByRole('button', { name })).toBeNull();

  const more = screen.getByRole('button', { name: 'More actions for Usage overview' });
  expect(more.textContent).toBe('More');
  expect(more.getAttribute('aria-haspopup')).toBe('dialog');
  expect(more.getAttribute('aria-expanded')).toBe('false');
  await user.click(more);
  expect(more.getAttribute('aria-expanded')).toBe('true');
  const sheet = screen.getByRole('dialog', { name: 'Usage overview' });
  // Portaled above the top bar and the phone tab bar.
  expect(sheet.parentElement).toBe(document.body);
  for (const name of secondary) expect(within(sheet).getByRole('button', { name })).toBeTruthy();
  // Delete sits apart from the other actions.
  const del = within(sheet).getByRole('button', { name: 'Delete Usage overview' });
  expect(del.closest('.report-library-sheet-danger')).toBeTruthy();
  expect(within(sheet.querySelector('.report-library-sheet-actions') as HTMLElement).queryByText('Delete')).toBeNull();
  // Focus starts in the sheet; Escape closes it and returns focus to More.
  expect(sheet.contains(document.activeElement)).toBe(true);
  await user.keyboard('{Escape}');
  expect(screen.queryByRole('dialog')).toBeNull();
  expect(document.activeElement).toBe(more);

  // A sheet action closes the sheet and runs.
  await user.click(more);
  await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Edit Usage overview' }));
  expect(h.onEdit).toHaveBeenCalledOnce();
  expect(screen.queryByRole('dialog')).toBeNull();

  // Versions opens its panel from the sheet.
  await user.click(more);
  await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Versions of Usage overview' }));
  expect(screen.getByRole('dialog', { name: 'Versions of Usage overview' })).toBeTruthy();
});

it('still confirms Delete from the phone sheet', async () => {
  viewport(true);
  const user = userEvent.setup();
  const h = mount();
  const more = screen.getByRole('button', { name: 'More actions for Usage overview' });
  await user.click(more);
  await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Delete Usage overview' }));
  const confirm = screen.getByRole('dialog', { name: 'Delete Usage overview' });
  expect(confirm.textContent).toContain('removes the saved definition');
  expect(h.onDelete).not.toHaveBeenCalled();
  await user.click(within(confirm).getByRole('button', { name: 'Cancel' }));
  expect(h.onDelete).not.toHaveBeenCalled();
  await user.click(more);
  await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Delete Usage overview' }));
  await user.click(screen.getByRole('button', { name: 'Confirm' }));
  expect(h.onDelete).toHaveBeenCalledOnce();
});

it('offers only what the viewer may do, and Run now leads when there is no finished run', async () => {
  viewport(true);
  const user = userEvent.setup();
  mount({ onOpenLatest: undefined, onPublish: undefined, onSchedule: undefined, onDelete: undefined, editLabel: 'Use' });
  expect(screen.queryByRole('button', { name: 'Open latest Usage overview' })).toBeNull();
  expect(screen.getByRole('button', { name: 'Run Usage overview now' }).className).toContain('btn-primary');
  await user.click(screen.getByRole('button', { name: 'More actions for Usage overview' }));
  const sheet = screen.getByRole('dialog');
  expect(within(sheet).getByRole('button', { name: 'Use Usage overview' })).toBeTruthy();
  for (const name of ['Publish Usage overview as an organization template', 'Schedule Usage overview', 'Delete Usage overview']) {
    expect(within(sheet).queryByRole('button', { name })).toBeNull();
  }
  expect(sheet.querySelector('.report-library-sheet-danger')).toBeNull();
});

it('gives phone row actions 44 px targets', () => {
  expect(drillCSS).toMatch(/\.report-library-actions-narrow > \.btn \{[^}]*min-height: 2\.75rem/);
  expect(drillCSS).toMatch(
    /\.report-row-sheet button,\n\.report-row-sheet select,\n\.report-row-sheet a \{\n {2}min-height: 2\.75rem/,
  );
});
