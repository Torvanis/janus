import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { Money } from './Money';

describe('Money', () => {
  it('shows a sub-cent total as <$0.01 with the exact amount on hover', () => {
    render(<Money nano={4_200} summary />);
    expect(screen.getByText('<$0.01').getAttribute('title')).toBe('$0.0000042');
  });
  it('keeps the sign of a sub-cent credit', () => {
    render(<Money nano={-4_200} summary />);
    expect(screen.getByText('-<$0.01').getAttribute('title')).toBe('-$0.0000042');
  });
  it('rounds a summary to cents and keeps the exact amount on hover', () => {
    render(<Money nano={17_612_345_000} summary />);
    expect(screen.getByText('$17.61').getAttribute('title')).toBe('$17.612345');
  });
  it('adds no title when nothing is hidden', () => {
    const { container } = render(<Money nano={0} summary />);
    expect(container.textContent).toBe('$0.00');
    expect(container.querySelector('[title]')).toBeNull();
  });
  it('shows a per-request amount exactly, as formatUSD does', () => {
    const { container } = render(<Money nano={4_200} />);
    expect(container.textContent).toBe('$0.000004');
  });
});
