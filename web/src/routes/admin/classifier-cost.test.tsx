import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { ToastProvider } from '../../components/ui';
import { ClassifierCostCard } from './ClassifierCostCard';
import { api } from '../../lib/api';

vi.mock('../../lib/api', async (original) => {
  const actual = await original<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), put: vi.fn() } };
});

const get = vi.mocked(api.get);
const put = vi.mocked(api.put);

function show() {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <ToastProvider>
        <ClassifierCostCard />
      </ToastProvider>
    </QueryClientProvider>,
  );
}

describe('ClassifierCostCard', () => {
  beforeEach(() => {
    get.mockResolvedValue({ mode: 'separate' });
  });
  afterEach(() => {
    cleanup();
    vi.clearAllMocks();
  });

  it('shows the stored choice and saves the other one', async () => {
    put.mockResolvedValue({ mode: 'request' });
    show();
    const separate = await screen.findByRole<HTMLInputElement>('radio', { name: 'Separate pool' });
    expect(separate.checked).toBe(true);
    const save = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' });
    expect(save.disabled).toBe(true);

    await userEvent.click(screen.getByRole('radio', { name: 'Add to the request' }));
    expect(put).not.toHaveBeenCalled();
    await userEvent.click(save);
    await waitFor(() => expect(put).toHaveBeenCalledWith('/api/v1/admin/system/classifier-cost', { mode: 'request' }));
    await waitFor(() => expect(save.disabled).toBe(true));
    expect(screen.getByRole<HTMLInputElement>('radio', { name: 'Add to the request' }).checked).toBe(true);
  });

  it('keeps the choice on screen when saving fails', async () => {
    put.mockRejectedValue(new Error('The gateway could not be reached.'));
    show();
    await userEvent.click(await screen.findByRole('radio', { name: 'Add to the request' }));
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText('The gateway could not be reached.')).toBeTruthy();
    expect(screen.getByRole<HTMLInputElement>('radio', { name: 'Add to the request' }).checked).toBe(true);
  });
});
