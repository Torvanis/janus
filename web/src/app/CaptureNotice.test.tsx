import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import { CaptureNotice } from './CaptureNotice';
import { SessionContext } from './session';
import type { Me } from '../lib/types';

afterEach(cleanup);
function view(content_capture: Me['content_capture']) {
  return (
    <SessionContext.Provider
      value={{ me: { content_capture } as Me, config: null, loading: false, error: null, refresh: () => {} }}
    >
      <CaptureNotice />
    </SessionContext.Provider>
  );
}

describe('notice while prompts are recorded', () => {
  it('says so, with the end when there is one, and is silent otherwise', () => {
    const v = render(view({ until: '2027-01-02T10:00:00Z' }));
    expect(screen.getByRole('status').textContent).toMatch(/recording prompts or answers.*until .*2027/);
    v.rerender(view({ until: null }));
    expect(screen.getByRole('status').textContent).toMatch(/until an administrator turns it off/);
    v.rerender(view(null));
    expect(screen.queryByRole('status')).toBeNull();
    v.rerender(view(undefined));
    expect(screen.queryByRole('status')).toBeNull();
  });
});
