import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, render, screen, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import { SessionContext } from '../../app/session';
import type { Me } from '../../lib/types';
import ChatPage from './ChatPage';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const reply = (id: string, over: Record<string, unknown> = {}) => ({
  id,
  parent_id: 'u1',
  role: 'assistant',
  model: `model ${id}`,
  content: `Answer ${id}`,
  status: 'complete',
  team_id: '',
  tokens_in: 1,
  tokens_out: 1,
  tokens_cached: 0,
  cost_usd: 0,
  tokens_out_per_second: 0,
  latency_ms: 0,
  ttfb_ms: 0,
  created_at: '',
  ...over,
});

function page(readAloud: unknown, replies: ReturnType<typeof reply>[]) {
  mocked.get.mockImplementation(async (path: string) => {
    if (path === '/api/v1/models') return { models: [], managed_models: [] } as never;
    if (path === '/api/v1/chat/catalog') return { models: [], hidden: [], read_aloud: readAloud } as never;
    if (path === '/api/v1/chat/conversations/c1') {
      return {
        conversation: { id: 'c1', title: 'Rome', model: 'm1', current_leaf_id: replies[0]!.id, created_at: '', updated_at: '' },
        messages: [reply('u1', { parent_id: '', role: 'user', content: 'Where is Rome?' }), ...replies],
        runs: {},
      } as never;
    }
    return { conversations: [], results: [] } as never;
  });
  const me = { id: 'u1', active_team_id: '', teams: [], feature_flags: {}, chat_enabled: true, chat_available: true };
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <SessionContext.Provider value={{ me: me as unknown as Me, config: null, loading: false, error: null, refresh: () => {} }}>
        <MemoryRouter initialEntries={['/chat/c1']}>
          <Routes>
            <Route path="/chat/:id" element={<ChatPage />} />
          </Routes>
        </MemoryRouter>
      </SessionContext.Provider>
    </QueryClientProvider>,
  );
}

it('has a speaker button next to Copy under a finished reply, and none under the question', async () => {
  page({ available: true, name: 'Kokoro' }, [reply('a1')]);
  const speaker = await screen.findByRole('button', { name: 'Read aloud' });
  expect(screen.getAllByRole('button', { name: 'Read aloud' })).toHaveLength(1);
  const row = speaker.closest<HTMLElement>('.chat-msg-footer')!;
  expect(within(row).getByRole('button', { name: 'Copy message' })).toBeTruthy();
});

it('has one under each compared reply that has an end', async () => {
  page({ available: true, name: 'Kokoro' }, [
    reply('a1', { compare_group: 'g' }),
    reply('a2', { compare_group: 'g' }),
    reply('a3', { compare_group: 'g', status: 'error', content: '' }),
  ]);
  const row = await screen.findByRole('region', { name: '3 models compared' });
  expect(await within(row).findAllByRole('button', { name: 'Read aloud' })).toHaveLength(2);
});

it.each([
  ['voice is off or no speech model is usable', { available: false, reason: 'off' }, {}],
  ['the server does not know it', undefined, {}],
  ['the reply was spoken in a call', { available: true, name: 'Kokoro' }, { spoken: { heard: 'Answer' } }],
])('has none when %s', async (_why, readAloud, over) => {
  page(readAloud, [reply('a1', over)]);
  await screen.findByText('Answer a1');
  await vi.waitFor(() => expect(mocked.get).toHaveBeenCalledWith('/api/v1/chat/catalog'));
  await new Promise((r) => setTimeout(r, 50));
  expect(screen.queryByRole('button', { name: 'Read aloud' })).toBeNull();
});
