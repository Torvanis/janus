import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import { ToastProvider } from '../../components/ui';
import { BillingDetailRows } from '../shared';
import type { UsageEvent } from '../../lib/types';
import { VoiceCard, type AdminVoiceDocument } from './VoiceCard';

vi.mock('../../lib/api', async (original) => ({
  ...(await original<typeof import('../../lib/api')>()),
  api: { get: vi.fn(), put: vi.fn() },
}));
const mocked = vi.mocked(api);

const setting = {
  max_minutes: 60,
  idle_minutes: 5,
  per_caller: 2,
  per_replica: 50,
  web_search: false,
  mcp: false,
  chatgpt_plan: false,
};
const doc: AdminVoiceDocument = { setting, defaults: setting, running: 1, models: 0 };

const wrap = () =>
  render(
    <MemoryRouter>
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <ToastProvider>
          <VoiceCard />
        </ToastProvider>
      </QueryClientProvider>
    </MemoryRouter>,
  );

beforeEach(() => vi.clearAllMocks());

describe('VoiceCard', () => {
  it('shows the limits, says voice is off without a model, and saves a change', async () => {
    mocked.get.mockResolvedValue(doc);
    mocked.put.mockResolvedValue({ ...doc, models: 1, setting: { ...setting, max_minutes: 30, mcp: true } });
    wrap();
    const longest = (await screen.findByLabelText('Longest call (minutes)', { selector: 'input' })) as HTMLInputElement;
    await waitFor(() => expect(longest.value).toBe('60'));
    expect(screen.getByText(/Voice is off/)).toBeTruthy();
    expect(screen.getByText('1 call in progress')).toBeTruthy();
    await userEvent.clear(longest);
    await userEvent.type(longest, '30');
    await userEvent.click(screen.getByLabelText('Let the provider call MCP servers directly'));
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() =>
      expect(mocked.put).toHaveBeenCalledWith('/api/v1/admin/voice', { ...setting, max_minutes: 30, mcp: true }),
    );
    await waitFor(() => expect(screen.queryByText(/Voice is off/)).toBeNull());
    // This installation cannot make such calls.
    expect(screen.queryByLabelText('Let people talk on their own ChatGPT plan')).toBeNull();
  });

  it('offers calls on ChatGPT plans as an experiment that is off, with its risk', async () => {
    mocked.get.mockResolvedValue({ ...doc, chatgpt_plan_supported: true });
    mocked.put.mockResolvedValue({ ...doc, chatgpt_plan_supported: true, setting: { ...setting, chatgpt_plan: true } });
    wrap();
    const box = (await screen.findByLabelText('Let people talk on their own ChatGPT plan')) as HTMLInputElement;
    await waitFor(() =>
      expect(screen.getByLabelText('Longest call (minutes)', { selector: 'input' })).toHaveProperty('value', '60'),
    );
    expect(box.checked).toBe(false);
    expect(screen.getByText('Experimental')).toBeTruthy();
    expect(document.getElementById(box.getAttribute('aria-describedby') ?? '')?.textContent).toMatch(
      /can stop working at any time/,
    );
    await userEvent.click(box);
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalledWith('/api/v1/admin/voice', { ...setting, chatgpt_plan: true }));
  });
});

describe('a voice call in the request log', () => {
  it('shows the length, who measured it and the transcription', () => {
    const event = {
      finish_reason: 'quota_exceeded',
      billing_detail: {
        voice: {
          call_seconds: 75.4,
          billed_seconds: 74,
          seconds_from: 'janus',
          unreported: 1,
          transcription: [{ model: 'gpt-transcribe', tokens_in: 40, cost_nanousd: 120000 }],
        },
      },
    } as unknown as UsageEvent;
    render(<BillingDetailRows event={event} />);
    expect(screen.getByText('Quota used up')).toBeTruthy();
    expect(screen.getByText(/74 s/).textContent).toContain('measured by Janus');
    expect(screen.getByText(/1 answer/)).toBeTruthy();
    expect(screen.getByText(/gpt-transcribe/)).toBeTruthy();
    expect(screen.queryByText('Text messages')).toBeNull();
  });

  it('shows the text messages xAI bills, and searches it does not report', () => {
    const show = (voice: object) =>
      render(
        <BillingDetailRows
          event={
            { finish_reason: 'completed', billing_detail: { voice: { call_seconds: 9, ...voice } } } as unknown as UsageEvent
          }
        />,
      );
    const { unmount } = show({ messages: 2, messages_cost_nanousd: 8000000, unreported_tools: true });
    expect(screen.getByText(/2, \$0\.008/)).toBeTruthy();
    expect(screen.getByText(/does not say how many/)).toBeTruthy();
    unmount();
    show({ messages: 2, messages_unpriced: true });
    expect(screen.getByText('2, no price set')).toBeTruthy();
  });
});
