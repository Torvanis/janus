import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { readFileSync } from 'node:fs';
import { afterEach, expect, it, vi } from 'vitest';
import type { PagedResult } from '../../lib/reportResults';
import { requestLogLink } from '../../lib/reportDrill';
import { ReportResultView } from '../../routes/ReportResultView';
import { DrillCrumbs, type RowActions } from './DrillActions';

vi.mock('../../app/session', () => ({ useLocalOnly: () => false, useFIPSEdition: () => false }));
const drillCSS = readFileSync('src/components/reports/drill.css', 'utf8');
const tokensCSS = readFileSync('src/styles/tokens.css', 'utf8');
const shellCSS = readFileSync('src/app/shell.css', 'utf8');
const token = (name: string) => Number(new RegExp(`--janus-z-${name}: (-?\\d+);`).exec(tokensCSS)?.[1]);

afterEach(cleanup);

const label = (id: string) => ({ team: 'Team', model: 'Model', user: 'User', day: 'Day', project: 'Project' })[id] ?? id;

function result(): PagedResult {
  return {
    version: 2,
    definition: {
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
      filters: { project: ['apollo'] },
      sections: [],
      scenario_discount_percent: 0,
    },
    generated_at: '2026-12-01T01:00:00Z',
    data_cutoff: '2026-12-01T00:00:00Z',
    start: '2026-11-01T00:00:00Z',
    end: '2026-12-01T00:00:00Z',
    columns: [
      { key: 'team', label: 'Team', unit: '' },
      { key: 'team_label', label: 'Team name (current)', unit: '' },
      { key: 'requests', label: 'Requests', unit: 'count' },
    ],
    rows: [
      { dimensions: { team: 't-eng', team_label: 'Engineering' }, values: { requests: 30 } },
      { dimensions: { team: '(other)', team_label: 'Other' }, values: { requests: 2 }, other: true },
    ],
    totals: { requests: 32 },
    warnings: [],
    sections: [],
    source_rows: 32,
  };
}

function actions(patch: Partial<RowActions> = {}): RowActions {
  return {
    dimensions: ['team', 'model', 'user', 'day', 'project'],
    dimensionLabel: label,
    depth: 0,
    canDrill: true,
    choices: () => ({
      suggested: [
        { id: 'user', label: 'User' },
        { id: 'model', label: 'Model' },
        { id: 'day', label: 'Day' },
      ],
      more: [{ id: 'project', label: 'Project' }],
    }),
    onDrill: vi.fn(),
    onOpenBuilder: vi.fn(),
    ...patch,
  };
}

function show(rowActions: RowActions) {
  const view = render(<ReportResultView result={result()} runID="run-1" rowActions={rowActions} />, {
    wrapper: ({ children }) => <MemoryRouter initialEntries={['/reports?run=run-1']}>{children}</MemoryRouter>,
  });
  view.container.querySelectorAll('details').forEach((detail) => {
    detail.open = true;
  });
  return view;
}

it('a row value opens its actions; a grouping starts the drill-down', () => {
  const rowActions = actions();
  show(rowActions);
  // Row actions replace the Explore column; the Other row has none.
  expect(screen.queryByRole('columnheader', { name: 'Explore' })).toBeNull();
  expect(screen.queryByRole('button', { name: 'Actions for Other' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Actions for Engineering' }));
  const sheet = screen.getByRole('dialog', { name: 'Engineering' });
  expect(within(sheet).getByRole('heading', { name: 'Drill into Engineering' })).toBeTruthy();
  fireEvent.click(within(sheet).getByRole('button', { name: 'By model' }));
  expect(rowActions.onDrill).toHaveBeenCalledWith(
    { table: 'main', dimension: 'team', value: 't-eng', label: 'Engineering' },
    'model',
  );
  fireEvent.change(within(sheet).getByRole('combobox', { name: 'Group by another field' }), { target: { value: 'project' } });
  expect(rowActions.onDrill).toHaveBeenLastCalledWith(expect.objectContaining({ value: 't-eng' }), 'project');
  fireEvent.click(within(sheet).getByRole('button', { name: 'Edit a report filtered to this value' }));
  expect(rowActions.onOpenBuilder).toHaveBeenCalledWith('team', 't-eng');
  expect(screen.queryByRole('dialog')).toBeNull();
});

it('the Report data table in view carries the row actions, without opening Complete data', () => {
  const rowActions = actions();
  const { container } = render(<ReportResultView result={result()} runID="run-1" rowActions={rowActions} />, {
    wrapper: ({ children }) => <MemoryRouter initialEntries={['/reports?run=run-1']}>{children}</MemoryRouter>,
  });
  const data = container.querySelector<HTMLElement>('.report-result-data')!;
  expect(data.closest('details')).toBeNull();
  // One Report data table on the page, so one action per value.
  expect(screen.getAllByRole('table', { name: 'Report data' })).toHaveLength(1);
  const [value, ...others] = screen.getAllByRole('button', { name: 'Actions for Engineering' });
  expect(others).toHaveLength(0);
  expect(data.contains(value!)).toBe(true);
  expect(value!.parentElement!.tagName).toBe('TD');
  expect(value!.getAttribute('aria-haspopup')).toBe('dialog');
  expect(within(data).queryByRole('button', { name: 'Actions for Other' })).toBeNull();
  fireEvent.click(value!);
  fireEvent.click(within(screen.getByRole('dialog', { name: 'Engineering' })).getByRole('button', { name: 'By user' }));
  expect(rowActions.onDrill).toHaveBeenCalledWith(
    { table: 'main', dimension: 'team', value: 't-eng', label: 'Engineering' },
    'user',
  );
  // A 44 px tap target on touch screens.
  expect(drillCSS).toMatch(
    /@media \(max-width: 600px\), \(pointer: coarse\) \{\s*\.report-result \.report-row-value \{[^}]*min-height: 2\.75rem;/,
  );
});

it('closes with Escape and the backdrop', () => {
  const { container } = show(actions());
  fireEvent.click(screen.getByRole('button', { name: 'Actions for Engineering' }));
  fireEvent.keyDown(document, { key: 'Escape' });
  expect(screen.queryByRole('dialog')).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Actions for Engineering' }));
  fireEvent.click(container.ownerDocument.querySelector('.report-row-sheet-backdrop')!);
  expect(screen.queryByRole('dialog')).toBeNull();
});

it('never shows request links to people who are not administrators', () => {
  show(actions());
  fireEvent.click(screen.getByRole('button', { name: 'Actions for Engineering' }));
  expect(screen.queryByRole('link', { name: 'See requests' })).toBeNull();
  expect(screen.queryByText(/request log/)).toBeNull();
});

it('administrators get the request log with the same filters, and what it cannot filter by', () => {
  const r = result();
  show(
    actions({
      requestLink: (target) => requestLogLink({ owner_user_id: 'u', definition: r.definition, result: r }, target, label),
    }),
  );
  fireEvent.click(screen.getByRole('button', { name: 'Actions for Engineering' }));
  const sheet = screen.getByRole('dialog');
  const link = within(sheet).getByRole('link', { name: 'See requests' });
  const href = new URL(link.getAttribute('href')!, 'http://x');
  expect(href.pathname).toBe('/admin/requests');
  expect(href.searchParams.get('team')).toBe('t-eng');
  expect(href.searchParams.get('range')).toBe('custom');
  expect(href.searchParams.get('unfiltered')).toBe('project');
  expect(
    within(sheet).getByText("The request log can't filter by project, so it shows requests without that filter."),
  ).toBeTruthy();
});

it('stops at the deepest level and explains why', () => {
  show(actions({ depth: 5 }));
  fireEvent.click(screen.getByRole('button', { name: 'Actions for Engineering' }));
  const sheet = screen.getByRole('dialog');
  expect(within(sheet).queryByRole('button', { name: /^By / })).toBeNull();
  expect(within(sheet).getByText('This is the deepest level (5). Go back a level to drill another way.')).toBeTruthy();
});

it('does not offer to drill into someone else’s personal report', () => {
  show(actions({ canDrill: false }));
  fireEvent.click(screen.getByRole('button', { name: 'Actions for Engineering' }));
  expect(within(screen.getByRole('dialog')).queryByRole('button', { name: /^By / })).toBeNull();
  expect(screen.getByText('Drill-down is available on your own personal reports.')).toBeTruthy();
});

it('shows a drill error from the server', () => {
  show(actions({ error: 'That value is not in this report’s results.' }));
  fireEvent.click(screen.getByRole('button', { name: 'Actions for Engineering' }));
  expect(screen.getByRole('alert').textContent).toBe('That value is not in this report’s results.');
});

it('breadcrumbs open each earlier level and mark the current one', () => {
  const onOpen = vi.fn();
  render(
    <DrillCrumbs
      drill={{
        parent_run_id: 'r1',
        root_run_id: 'r0',
        root_name: 'Executive overview',
        path: [
          { run_id: 'r1', dimension: 'team', value: 't-eng', label: 'Engineering', next_dimension: 'model' },
          { run_id: 'r2', dimension: 'model', value: 'gpt-x', label: 'gpt-x', next_dimension: 'user' },
        ],
      }}
      dimensionLabel={label}
      onOpen={onOpen}
    />,
  );
  const nav = screen.getByRole('navigation', { name: 'Drill-down path' });
  const items = within(nav)
    .getAllByRole('listitem')
    .map((item) => item.textContent);
  expect(items).toEqual(['Executive overview', 'Team: Engineering', 'Model: gpt-x']);
  expect(within(nav).getByText('Model: gpt-x').getAttribute('aria-current')).toBe('page');
  fireEvent.click(within(nav).getByRole('button', { name: 'Executive overview' }));
  fireEvent.click(within(nav).getByRole('button', { name: 'Team: Engineering' }));
  expect(onOpen.mock.calls).toEqual([['r0'], ['r1']]);
  expect(within(nav).getByText('Grouped by user')).toBeTruthy();
});

it('renders no breadcrumbs for a report that is not a drill-down', () => {
  const { container } = render(<DrillCrumbs drill={undefined} dimensionLabel={label} onOpen={vi.fn()} />);
  expect(container.innerHTML).toBe('');
});

it('phones get a bottom action sheet and wrapping breadcrumbs', () => {
  const phone = drillCSS.slice(drillCSS.indexOf('@media (max-width: 600px)'));
  expect(phone).toMatch(/\.report-row-sheet \{[^}]*bottom: 0;[^}]*width: 100%;/);
  expect(drillCSS).toMatch(/\.report-drill-crumbs ol \{[^}]*flex-wrap: wrap;/);
  // Tap targets of at least 44 px.
  expect(drillCSS).toMatch(
    /\.report-row-sheet button,\n\.report-row-sheet select,\n\.report-row-sheet a \{\n {2}min-height: 2\.75rem;/,
  );
});

it('the action sheet renders on <body>, above the app top bar and phone tab bar', () => {
  const r = result();
  const { container } = show(
    actions({
      requestLink: (target) => requestLogLink({ owner_user_id: 'u', definition: r.definition, result: r }, target, label),
    }),
  );
  fireEvent.click(screen.getByRole('button', { name: 'Actions for Engineering' }));
  const dialog = screen.getByRole('dialog');
  // Portaled out of the page, so no page stacking context can trap it under the tab bar.
  expect(container.contains(dialog)).toBe(false);
  expect(dialog.parentElement).toBe(document.body);
  expect(document.body.querySelector(':scope > .report-row-sheet-backdrop')).not.toBeNull();
  expect(dialog.querySelector('.report-row-sheet-grip')?.getAttribute('aria-hidden')).toBe('true');
  // Portaled, it keeps the router: the administrator's request-log link still works.
  expect(within(dialog).getByRole('link', { name: 'See requests' }).getAttribute('href')).toMatch(/^\/admin\/requests\?/);
  // Escape still closes it and nothing is left behind on <body>.
  fireEvent.keyDown(document, { key: 'Escape' });
  expect(document.body.querySelector('.report-row-sheet, .report-row-sheet-backdrop')).toBeNull();
  // The tab bar and top bar are sticky at --janus-z-sticky; the sheet and its backdrop sit above them.
  expect(shellCSS).toMatch(/\.bottom-nav \{[^}]*z-index: var\(--janus-z-sticky\);/);
  expect(drillCSS).toMatch(/\.report-row-sheet-backdrop \{[^}]*z-index: var\(--janus-z-scrim, 600\);/);
  expect(drillCSS).toMatch(/\.report-row-sheet \{[^}]*z-index: var\(--janus-z-modal, 810\);/);
  expect(token('scrim')).toBeGreaterThan(token('sticky'));
  expect(token('modal')).toBeGreaterThan(token('scrim'));
});

it('the phone sheet scrolls inside 85dvh and clears the home indicator', () => {
  const phone = drillCSS.slice(drillCSS.indexOf('@media (max-width: 600px)'));
  expect(phone).toMatch(/\.report-row-sheet \{[^}]*max-height: 85dvh;/);
  expect(phone).toMatch(/\.report-row-sheet \{[^}]*padding: [^;]*env\(safe-area-inset-bottom\)/);
  expect(drillCSS).toMatch(/\.report-row-sheet \{[^}]*overflow-y: auto;/);
  // The grip only shows on the phone sheet.
  expect(drillCSS).toMatch(/\.report-row-sheet-grip \{\s*display: none;/);
  expect(phone).toMatch(/\.report-row-sheet-grip \{[^}]*display: block;/);
});
