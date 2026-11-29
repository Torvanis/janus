import { useState } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import type { ReportDefinition, ReportOptions } from '../../lib/reports';
import { OpsSettings, adminOnly, opsProblem, reportFamilies } from './OpsSettings';

vi.mock('../../lib/api', async (original) => ({
  ...(await original<typeof import('../../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), del: vi.fn() },
}));

const base: ReportDefinition = {
  version: 1,
  name: 'Report',
  template: 'usage',
  scope: 'self',
  period: 'last_30_days',
  timezone: 'America/New_York',
  compare: false,
  group_mode: 'historical',
  dimensions: [],
  metrics: ['requests'],
  filters: {},
  sections: [],
  scenario_discount_percent: 0,
};
const options: ReportOptions = {
  dimensions: {
    model: [
      { id: 'model-a', label: 'GPT A' },
      { id: 'model-b', label: 'GPT B' },
    ],
  },
};

afterEach(cleanup);

describe('operations report rules', () => {
  it('uses the template as the family when no sections are listed', () => {
    expect(reportFamilies({ ...base, template: 'security', sections: [] })).toEqual(['security']);
    expect(reportFamilies({ ...base, template: 'security', sections: ['usage'] })).toEqual(['usage']);
  });
  it('keeps security and credential reports to the whole organization', () => {
    const d = { ...base, sections: ['usage', 'credentials'] };
    expect(adminOnly(d)).toBe(true);
    expect(opsProblem(d)).toMatch(/Organization scope/);
    expect(opsProblem({ ...d, scope: 'organization' })).toBe('');
    expect(adminOnly({ ...base, sections: ['provider_sla'] })).toBe(false);
  });
  it('asks for both models and the change date, and two different models', () => {
    const d = { ...base, sections: ['migration'] };
    expect(opsProblem(d)).toMatch(/Choose the model you moved from/);
    expect(opsProblem({ ...d, migration: { from_model: 'a', to_model: 'a', change_at: '2026-03-01T05:00:00Z' } })).toMatch(
      /two different models/,
    );
    expect(opsProblem({ ...d, migration: { from_model: 'a', to_model: 'b', change_at: '2026-03-01T05:00:00Z' } })).toBe('');
  });
  it('checks SLA targets and unused days', () => {
    expect(opsProblem({ ...base, sections: ['provider_sla'], sla: { availability_percent: 120 } })).toMatch(/availability/);
    expect(opsProblem({ ...base, sections: ['provider_sla'], sla: { latency_p95_ms: 0 } })).toMatch(/latency/);
    expect(opsProblem({ ...base, sections: ['provider_sla'], sla: { availability_percent: 99.9 } })).toBe('');
    const cred = { ...base, scope: 'organization' as const, sections: ['credentials'] };
    expect(opsProblem({ ...cred, credentials: { stale_days: 0 } })).toMatch(/whole number/);
    expect(opsProblem({ ...cred, credentials: { stale_days: 1.5 } })).toMatch(/whole number/);
    expect(opsProblem({ ...cred, credentials: { stale_days: 90 } })).toBe('');
  });
});

describe('OpsSettings', () => {
  function Harness({ initial }: { initial: ReportDefinition }) {
    const [d, setD] = useState(initial);
    return (
      <>
        <OpsSettings value={d} options={options} scope="organization" teamId="" onChange={(p) => setD({ ...d, ...p })} />
        <output data-testid="state">{JSON.stringify({ sla: d.sla, migration: d.migration, credentials: d.credentials })}</output>
      </>
    );
  }
  const state = () => JSON.parse(screen.getByTestId('state').textContent ?? '{}') as Partial<ReportDefinition>;

  it('shows nothing for reports without operations sections', () => {
    const { container } = render(<Harness initial={base} />);
    expect(container.querySelector('.report-ops-settings')).toBeNull();
  });
  it('edits SLA targets, with the defaults as placeholders', () => {
    render(<Harness initial={{ ...base, sections: ['provider_sla'] }} />);
    const availability = screen.getByRole('spinbutton', { name: 'Availability target (%)' });
    expect(availability.getAttribute('placeholder')).toBe('99.5');
    fireEvent.change(availability, { target: { value: '99.9' } });
    fireEvent.change(screen.getByRole('spinbutton', { name: '95th-percentile latency target (ms)' }), {
      target: { value: '4000' },
    });
    expect(state().sla).toEqual({ availability_percent: 99.9, latency_p95_ms: 4000 });
  });
  it('stores the change date as local midnight in the report timezone', () => {
    render(<Harness initial={{ ...base, sections: ['migration'] }} />);
    expect(screen.getAllByLabelText('Model moved from').length).toBeGreaterThan(0);
    expect(screen.getAllByLabelText('Model moved to').length).toBeGreaterThan(0);
    fireEvent.change(screen.getByLabelText('Change date'), { target: { value: '2026-03-04' } });
    expect(state().migration?.change_at).toBe('2026-03-04T05:00:00Z');
    expect((screen.getByLabelText('Change date') as HTMLInputElement).value).toBe('2026-03-04');
  });
  it('edits the unused-days threshold', () => {
    render(<Harness initial={{ ...base, scope: 'organization', template: 'credentials', sections: [] }} />);
    fireEvent.change(screen.getByRole('spinbutton', { name: 'Not used in (days)' }), { target: { value: '90' } });
    expect(state().credentials).toEqual({ stale_days: 90 });
  });
});
