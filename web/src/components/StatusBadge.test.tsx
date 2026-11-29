import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import { StatusBadge } from './StatusBadge';
import { STOPPED_STATUS, isErrorStatus, statusTone } from '../lib/format';

afterEach(cleanup);

describe('StatusBadge', () => {
  it('shows a stopped request as a calm "Stopped" badge with an explanation', () => {
    render(<StatusBadge status={STOPPED_STATUS} />);
    const badge = screen.getByText('Stopped');
    expect(badge.className).toContain('badge-neutral');
    expect(badge.className).not.toContain('badge-danger');
    expect(badge.className).not.toContain('badge-warning');
    expect(badge.getAttribute('title')).toBe('Stopped by the person or app before it finished.');
    expect(screen.queryByText('499')).toBeNull();
  });

  it('keeps the stream marker on a stopped stream', () => {
    render(<StatusBadge status={STOPPED_STATUS} streaming />);
    expect(screen.getByText('Stopped · stream')).toBeTruthy();
  });

  it('still shows real failures by their number and tone', () => {
    render(<StatusBadge status={503} />);
    const badge = screen.getByText('503');
    expect(badge.className).toContain('badge-danger');
    expect(badge.getAttribute('title')).toBeNull();
  });
});

describe('stopped requests are not errors', () => {
  it('counts 4xx and 5xx as errors, but never a stop', () => {
    expect(isErrorStatus(STOPPED_STATUS)).toBe(false);
    expect(isErrorStatus(400)).toBe(true);
    expect(isErrorStatus(429)).toBe(true);
    expect(isErrorStatus(500)).toBe(true);
    expect(isErrorStatus(200)).toBe(false);
    expect(statusTone(STOPPED_STATUS)).toBe('neutral');
  });
});
