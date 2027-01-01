import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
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
  vi.unstubAllGlobals();
});

const base = {
  team_id: '',
  tokens_in: 0,
  tokens_out: 0,
  tokens_cached: 0,
  cost_usd: 0,
  tokens_out_per_second: 0,
  latency_ms: 0,
  ttfb_ms: 0,
  created_at: '',
};

/** One SSE stream per run id; the test pushes frames into it. */
function runs() {
  const push: Record<string, (s: string) => void> = {};
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string) => {
      const rid = /runs\/([^/]+)\/events/.exec(String(url))?.[1] ?? '';
      const body = new ReadableStream<Uint8Array>({
        start(c) {
          const enc = new TextEncoder();
          push[rid] = (s) => c.enqueue(enc.encode(s));
        },
      });
      return new Response(body, { status: 200, headers: { 'Content-Type': 'text/event-stream' } });
    }),
  );
  return {
    ready: (rid: string) => !!push[rid],
    delta: (rid: string, content: string) => push[rid]!(`event: delta\ndata: ${JSON.stringify({ content })}\n\n`),
    done: (rid: string, msg: Record<string, unknown>) => push[rid]!(`event: done\ndata: ${JSON.stringify(msg)}\n\n`),
  };
}

function renderChat(messages: unknown[], runIds: Record<string, string> = {}, leaf = '') {
  mocked.get.mockImplementation(async (path: string) => {
    if (path === '/api/v1/models') {
      return {
        models: [{ id: 'm1', name: 'm1', display_name: '', status: 'enabled', modalities: ['chat'], context_window: 8192 }],
        managed_models: [],
      } as never;
    }
    if (path === '/api/v1/chat/settings') return { instructions: '', default_model: 'm1' } as never;
    if (path === '/api/v1/chat/conversations/c1') {
      return {
        conversation: { id: 'c1', title: 'Hi', model: 'm1', current_leaf_id: leaf, created_at: '', updated_at: '' },
        messages,
        runs: runIds,
      } as never;
    }
    if (path === '/api/v1/chat/conversations')
      return {
        conversations: [{ id: 'c1', title: 'Hi', model: 'm1', current_leaf_id: leaf, created_at: '', updated_at: '' }],
      } as never;
    if (path === '/api/v1/chat/memory') return { enabled: true, available: true, limit: 50, memories: [] } as never;
    return { conversations: [], results: [] } as never;
  });
  const me = {
    id: 'u1',
    active_team_id: '',
    teams: [],
    feature_flags: {},
    chat_enabled: true,
    chat_available: true,
  } as unknown as Me;
  return render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <SessionContext.Provider value={{ me, config: null, loading: false, error: null, refresh: () => {} }}>
        <MemoryRouter initialEntries={['/chat/c1']}>
          <Routes>
            <Route path="/chat/:id" element={<ChatPage />} />
          </Routes>
        </MemoryRouter>
      </SessionContext.Provider>
    </QueryClientProvider>,
  );
}

it('shows Stop right after Send and stops the reply as soon as its id arrives', async () => {
  const r = runs();
  renderChat([]);
  let answer: (v: unknown) => void = () => {};
  mocked.post.mockImplementation(async (path: string) => {
    if (path === '/api/v1/chat/conversations/c1/messages') {
      return new Promise((res) => {
        answer = res;
      }) as never;
    }
    return {} as never;
  });
  const box = await screen.findByLabelText('Message');
  await waitFor(() => expect(screen.getByRole('option', { name: 'm1' })).toBeTruthy());
  fireEvent.change(box, { target: { value: 'Write a long poem' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send' }));
  // Before the server answers: Stop is already there and can be pressed.
  const stopBtn = await screen.findByRole('button', { name: 'Stop' });
  fireEvent.click(stopBtn);
  expect(screen.getByRole('button', { name: 'Stopping' })).toBeTruthy();
  expect(mocked.post).not.toHaveBeenCalledWith(expect.stringContaining('/stop'), expect.anything());
  await act(async () => {
    answer({
      run_id: 'r9',
      user_message: { ...base, id: 'u9', parent_id: '', role: 'user', content: 'Write a long poem', status: 'complete' },
      assistant_message: { ...base, id: 'a9', parent_id: 'u9', role: 'assistant', model: 'm1', content: '', status: 'streaming' },
      conversation: { id: 'c1', title: 'Hi', model: 'm1', current_leaf_id: 'a9', created_at: '', updated_at: '' },
      warnings: [],
    });
  });
  await waitFor(() => expect(mocked.post).toHaveBeenCalledWith('/api/v1/chat/runs/r9/stop', {}));
  // At once: the reply says Stopped and the composer is free again.
  expect(screen.getByText('Stopped')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Send' })).toBeTruthy();
  // The server's final copy replaces it.
  await waitFor(() => expect(r.ready('r9')).toBe(true));
  await act(async () => {
    r.done('r9', { ...base, id: 'a9', parent_id: 'u9', role: 'assistant', model: 'm1', content: 'Roses', status: 'stopped' });
  });
  await waitFor(() => expect(screen.getByText('Roses')).toBeTruthy());
  expect(screen.getByText('Stopped')).toBeTruthy();
});

it('flips a streaming reply to Stopped at once, then reconciles; Escape stops too', async () => {
  const r = runs();
  mocked.post.mockResolvedValue({} as never);
  renderChat(
    [
      { ...base, id: 'u1', parent_id: '', role: 'user', content: 'Tell me a story', status: 'complete' },
      { ...base, id: 'a1', parent_id: 'u1', role: 'assistant', model: 'm1', content: '', status: 'streaming' },
    ],
    { a1: 'r1' },
    'a1',
  );
  await waitFor(() => expect(r.ready('r1')).toBe(true));
  await act(async () => r.delta('r1', 'Once upon a time'));
  await screen.findByText('Once upon a time');
  expect(screen.queryByText('Stopped')).toBeNull();
  fireEvent.keyDown(window, { key: 'Escape' });
  await waitFor(() => expect(mocked.post).toHaveBeenCalledWith('/api/v1/chat/runs/r1/stop', {}));
  expect(screen.getByText('Stopped')).toBeTruthy();
  expect(screen.getByText('Once upon a time')).toBeTruthy();
  expect(screen.queryByRole('alert')).toBeNull();
  await act(async () => {
    r.done('r1', {
      ...base,
      id: 'a1',
      parent_id: 'u1',
      role: 'assistant',
      model: 'm1',
      content: 'Once upon a time there',
      status: 'stopped',
      tokens_out: 5,
    });
  });
  await waitFor(() => expect(screen.getByText('Once upon a time there')).toBeTruthy());
  expect(screen.getByText('Stopped')).toBeTruthy();
});

describe('Escape while a reply is written', () => {
  const streaming = [
    { ...base, id: 'u1', parent_id: '', role: 'user', content: 'Tell me a story', status: 'complete' },
    { ...base, id: 'a1', parent_id: 'u1', role: 'assistant', model: 'm1', content: 'Once', status: 'streaming' },
  ];
  const stops = () => mocked.post.mock.calls.filter(([path]) => String(path).endsWith('/stop'));
  /** Presses Escape where the keyboard is, as a browser does, and lets everything that follows happen. */
  const escape = () =>
    act(async () => {
      fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' });
      await new Promise((done) => setTimeout(done, 5));
    });

  async function writing() {
    const r = runs();
    mocked.post.mockResolvedValue({} as never);
    renderChat(streaming, { a1: 'r1' }, 'a1');
    await waitFor(() => expect(r.ready('r1')).toBe(true));
    await screen.findByText('Once');
  }

  const row = () => screen.getByRole('button', { name: 'Options for Hi' });
  const panels: [name: string, open: () => void, there: () => Element | null][] = [
    ['the Tools panel', () => screen.getByRole('button', { name: /^Tools/ }).click(), () => screen.queryByRole('dialog')],
    [
      'the model picker',
      () => screen.getByRole('button', { name: /^Model:/ }).click(),
      () => screen.queryByRole('listbox', { name: 'Models' }),
    ],
    ['the menu of a chat', () => row().click(), () => screen.queryByRole('menu')],
    [
      'the title of a chat being changed',
      () => {
        row().click();
        setTimeout(() => screen.getByRole('menuitem', { name: 'Rename' }).click());
      },
      () => screen.queryByLabelText('Chat title'),
    ],
  ];
  it.each(panels)('closes %s and does not stop the reply; the next one does', async (_name, open, there) => {
    await writing();
    await act(async () => open());
    await waitFor(() => expect(there()).toBeTruthy());
    await escape();
    expect(there()).toBeNull();
    expect(stops()).toEqual([]);
    await escape();
    expect(stops()).toHaveLength(1);
  });
});

it('reads the saved chat when a reply cannot be followed any longer, and again once there is a way back', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  try {
    const events = vi.fn(async () => Promise.reject(new TypeError('no connection')));
    vi.stubGlobal('fetch', events);
    const question = { ...base, id: 'u1', parent_id: '', role: 'user', content: 'Tell me a story', status: 'complete' };
    const reply = { ...base, id: 'a1', parent_id: 'u1', role: 'assistant', model: 'm1', content: '', status: 'streaming' };
    renderChat([question, reply], { a1: 'r1' }, 'a1');
    await waitFor(() => expect(events).toHaveBeenCalled());
    expect(await screen.findByRole('button', { name: 'Stop' })).toBeTruthy();
    // Janus cannot be reached at all, for longer than the page keeps trying.
    const read = mocked.get.getMockImplementation()!;
    let reachable = false;
    mocked.get.mockImplementation(async (path: string) => {
      if (path !== '/api/v1/chat/conversations/c1') return read(path) as never;
      if (!reachable) throw new TypeError('no connection');
      const res = (await read(path)) as unknown as { messages: object[] };
      return { ...res, runs: {}, messages: [question, { ...reply, content: 'The end.', status: 'complete' }] } as never;
    });
    await act(async () => vi.advanceTimersByTimeAsync(150_000));
    expect(screen.getByRole('alert').textContent).toContain('Could not load this chat');
    // It no longer claims that the reply is being written.
    expect(screen.queryByRole('button', { name: 'Stop' })).toBeNull();
    reachable = true;
    await act(async () => void window.dispatchEvent(new Event('online')));
    expect(await screen.findByText('The end.')).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  } finally {
    vi.useRealTimers();
  }
});
