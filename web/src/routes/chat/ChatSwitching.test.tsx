/**
 * Text, files, models and replies stay with the chat they belong to while the
 * person moves between chats, and a refused or failed action says so.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { Link, MemoryRouter, Route, Routes, useLocation } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api, ApiError } from '../../lib/api';
import { SessionContext } from '../../app/session';
import type { Me } from '../../lib/types';
import ChatPage from './ChatPage';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
vi.mock('./upload', () => ({
  uploadChatAttachment: vi.fn(async (f: File) => ({ id: `att-${f.name}`, filename: f.name, kind: 'text', est_tokens: 3 })),
}));
const mocked = vi.mocked(api);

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
const conversation = (id: string, model: string) => ({
  id,
  title: `Chat ${id}`,
  model,
  current_leaf_id: `${id}-a`,
  created_at: '',
  updated_at: '',
});
const doc = (id: string, model: string) => ({
  conversation: conversation(id, model),
  messages: [
    { ...base, id: `${id}-u`, parent_id: '', role: 'user', content: `question in ${id}`, status: 'complete' },
    { ...base, id: `${id}-a`, parent_id: `${id}-u`, role: 'assistant', model, content: `answer in ${id}`, status: 'complete' },
  ],
});
const sent = (id: string, content: string) => ({
  run_id: `run-${id}`,
  user_message: { ...base, id: `${id}-u2`, parent_id: `${id}-a`, role: 'user', content, status: 'complete' },
  assistant_message: {
    ...base,
    id: `${id}-a2`,
    parent_id: `${id}-u2`,
    role: 'assistant',
    model: 'alpha',
    content: '',
    status: 'streaming',
  },
  conversation: { ...conversation(id, 'alpha'), current_leaf_id: `${id}-a2` },
});

/** What GET answers per path; a test overrides the paths it is about. */
let replies: Record<string, () => unknown>;

beforeEach(() => {
  sessionStorage.clear();
  replies = {
    '/api/v1/models': () => ({
      models: ['alpha', 'beta'].map((name) => ({
        id: name,
        name,
        display_name: '',
        status: 'enabled',
        modalities: ['chat'],
        context_window: 8192,
      })),
      managed_models: [],
    }),
    '/api/v1/chat/settings': () => ({ instructions: '', default_model: 'alpha' }),
    '/api/v1/chat/conversations': () => ({ conversations: [conversation('A', 'beta'), conversation('B', 'alpha')] }),
    '/api/v1/chat/conversations/A': () => doc('A', 'beta'),
    '/api/v1/chat/conversations/B': () => doc('B', 'alpha'),
  };
  mocked.get.mockImplementation(async (path: string) => (replies[path]?.() ?? {}) as never);
  mocked.post.mockResolvedValue({} as never);
  mocked.put.mockResolvedValue({ instructions: '', default_model: 'alpha' } as never);
  // A reply stream that never says anything.
  vi.stubGlobal(
    'fetch',
    vi.fn(async () => new Response(new ReadableStream(), { status: 200 })),
  );
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
});

function Address() {
  return <output aria-label="Address">{useLocation().pathname}</output>;
}

function open(path: string) {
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
        <MemoryRouter initialEntries={[path]}>
          <Address />
          <Link to="/chat/A">go A</Link>
          <Link to="/chat/B">go B</Link>
          <Link to="/chat">go new</Link>
          <Link to="/models">go models</Link>
          <Routes>
            <Route path="/chat" element={<ChatPage />} />
            <Route path="/chat/:id" element={<ChatPage />} />
            <Route path="/models" element={<p>Models page</p>} />
          </Routes>
        </MemoryRouter>
      </SessionContext.Provider>
    </QueryClientProvider>,
  );
}
const go = (where: string) => fireEvent.click(screen.getByRole('link', { name: `go ${where}` }));
const box = () => screen.getByLabelText('Message') as HTMLTextAreaElement;
const type = (value: string) => fireEvent.change(box(), { target: { value } });
const picker = () => screen.getByLabelText('Model', { selector: 'select' }) as HTMLSelectElement;
const send = () => screen.getByRole('button', { name: 'Send' }) as HTMLButtonElement;
const messagePosts = () => mocked.post.mock.calls.filter(([path]) => String(path).endsWith('/messages'));
const later = () => {
  let answer: (v: unknown) => void = () => {};
  let refuse: (e: unknown) => void = () => {};
  const promise = new Promise((res, rej) => {
    answer = res;
    refuse = rej;
  });
  return { promise, answer, refuse };
};

describe('moving between chats', () => {
  it('takes no message while the chat of the address is still loading', async () => {
    const slow = later();
    replies['/api/v1/chat/conversations/B'] = () => slow.promise;
    open('/chat/A');
    await screen.findByText('answer in A');
    go('B');
    expect(await screen.findByText('Loading this chat…')).toBeTruthy();
    expect(screen.queryByText('answer in A')).toBeNull();
    type('meant for B');
    expect(send().disabled).toBe(true);
    fireEvent.submit(box().closest('form')!);
    expect(messagePosts()).toEqual([]);

    await act(async () => slow.answer(doc('B', 'alpha')));
    await screen.findByText('answer in B');
    expect(box().value).toBe('meant for B');
    mocked.post.mockResolvedValue(sent('B', 'meant for B') as never);
    fireEvent.click(send());
    await waitFor(() => expect(messagePosts()[0]?.[0]).toBe('/api/v1/chat/conversations/B/messages'));
  });

  it('still shows the chat when a message goes behind some this window has not seen', async () => {
    open('/chat/A');
    await screen.findByText('answer in A');
    // Meanwhile a voice call in another window went on in this chat.
    const old = doc('A', 'beta') as { conversation: object; messages: Record<string, unknown>[] };
    const spoken = { ...old.messages[0], id: 'A-s', parent_id: 'A-a', content: 'said in the call' };
    const res = sent('A', 'typed here') as { user_message: object; assistant_message: object; conversation: object };
    const mine = { ...res.user_message, parent_id: 'A-s' };
    mocked.post.mockResolvedValue({ ...res, user_message: mine } as never);
    replies['/api/v1/chat/conversations/A'] = () => ({
      conversation: res.conversation,
      messages: [...old.messages, spoken, mine, res.assistant_message],
    });
    type('typed here');
    fireEvent.click(send());
    expect(await screen.findByText('said in the call')).toBeTruthy();
    expect(screen.getByText('answer in A')).toBeTruthy();
    expect(screen.getByText('typed here')).toBeTruthy();
  });

  it('starts no voice call while the chat of the address is still loading', async () => {
    const slow = later();
    replies['/api/v1/chat/conversations/B'] = () => slow.promise;
    replies['/api/v1/chat/catalog'] = () => ({ voice: { available: true, models: [] } });
    open('/chat/A');
    await screen.findByText('answer in A');
    const talk = () => screen.getByRole('button', { name: 'Talk' }) as HTMLButtonElement;
    await waitFor(() => expect(talk().disabled).toBe(false));
    go('B');
    await screen.findByText('Loading this chat…');
    // It would begin in a new, empty chat: the one asked for is not there yet.
    expect(talk().disabled).toBe(true);
    await act(async () => slow.answer(doc('B', 'alpha')));
    await waitFor(() => expect(talk().disabled).toBe(false));
  });

  it('shows a chat that failed to load as failed, never the one before it', async () => {
    replies['/api/v1/chat/conversations/B'] = () =>
      Promise.reject(new ApiError(500, { message: 'Broken.', code: 'server_error' } as never));
    open('/chat/A');
    await screen.findByText('answer in A');
    go('B');
    expect((await screen.findByRole('alert')).textContent).toContain('Broken.');
    expect(screen.getByText(/This chat could not be loaded/)).toBeTruthy();
    expect(screen.queryByText('answer in A')).toBeNull();
    type('for B');
    expect(send().disabled).toBe(true);
  });

  it('leaves the open chat and its draft alone when a slow send in another one returns', async () => {
    const slow = later();
    mocked.post.mockImplementation((async (path: string) => (path.endsWith('/A/messages') ? slow.promise : {})) as never);
    open('/chat/A');
    await screen.findByText('answer in A');
    type('to A');
    fireEvent.click(send());
    await waitFor(() => expect(messagePosts()).toHaveLength(1));
    go('B');
    await screen.findByText('answer in B');
    type('draft for B');
    // The wait in A does not hold B up.
    expect(send().disabled).toBe(false);
    await act(async () => slow.answer(sent('A', 'to A')));
    expect(screen.getByLabelText('Address').textContent).toBe('/chat/B');
    expect(screen.getByText('answer in B')).toBeTruthy();
    expect(screen.queryByText('to A')).toBeNull();
    expect(box().value).toBe('draft for B');
    // The message that was sent is not offered again in A.
    go('A');
    await screen.findByText('answer in A');
    expect(box().value).toBe('');
  });

  it('keeps what was typed and attached for the next new chat when the slow first message of one is accepted', async () => {
    const slow = later();
    mocked.post.mockImplementation((async (path: string) =>
      path.endsWith('/messages') ? slow.promise : conversation('N', 'alpha')) as never);
    const { container } = open('/chat');
    const attach = (name: string) =>
      fireEvent.change(container.querySelector('input[type=file]')!, { target: { files: [new File(['x'], name)] } });
    await waitFor(() => expect(picker().value).toBe('alpha'));
    attach('first.txt');
    type('first question');
    await waitFor(() => expect(send().disabled).toBe(false));
    fireEvent.click(send());
    await waitFor(() => expect(messagePosts()).toHaveLength(1));
    go('A');
    await screen.findByText('answer in A');
    go('new');
    type('a long second question');
    attach('second.txt');
    await screen.findByText('second.txt');
    await act(async () => slow.answer(sent('N', 'first question')));
    expect(box().value).toBe('a long second question');
    expect(sessionStorage.getItem('janus.chat.draft.new')).toBe('a long second question');
    expect(screen.getByText('second.txt')).toBeTruthy();
    expect(screen.queryByText('first.txt')).toBeNull();
  });

  it('keeps what was typed while the message was being sent, in the chat it made', async () => {
    const slow = later();
    mocked.post.mockImplementation((async (path: string) =>
      path.endsWith('/messages') ? slow.promise : conversation('N', 'alpha')) as never);
    replies['/api/v1/chat/conversations/N'] = () => doc('N', 'alpha');
    open('/chat');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    type('hello');
    fireEvent.click(send());
    await waitFor(() => expect(messagePosts()).toHaveLength(1));
    type('and another thing');
    await act(async () => slow.answer(sent('N', 'hello')));
    await waitFor(() => expect(screen.getByLabelText('Address').textContent).toBe('/chat/N'));
    expect(box().value).toBe('and another thing');
    go('new');
    await waitFor(() => expect(box().value).toBe(''));
  });

  it('does not pull the person back after they left Chat during a send', async () => {
    const slow = later();
    mocked.post.mockImplementation((async (path: string) =>
      path.endsWith('/messages') ? slow.promise : conversation('N', 'alpha')) as never);
    open('/chat');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    type('hello');
    fireEvent.click(send());
    await waitFor(() => expect(messagePosts()).toHaveLength(1));
    go('models');
    await act(async () => slow.answer(sent('N', 'hello')));
    expect(screen.getByLabelText('Address').textContent).toBe('/models');
  });

  it('keeps attached files with the chat they were added in', async () => {
    const { container } = open('/chat/A');
    await screen.findByText('answer in A');
    fireEvent.change(container.querySelector('input[type=file]')!, { target: { files: [new File(['x'], 'secret-a.txt')] } });
    expect(await screen.findByText('secret-a.txt')).toBeTruthy();
    go('B');
    await screen.findByText('answer in B');
    expect(screen.queryByText('secret-a.txt')).toBeNull();
    go('A');
    await screen.findByText('answer in A');
    expect(screen.getByText('secret-a.txt')).toBeTruthy();
  });
});

describe('the model of a new chat', () => {
  beforeEach(() => {
    mocked.post.mockImplementation((async (path: string) =>
      path.endsWith('/messages') ? sent('N', 'hi') : conversation('N', 'alpha')) as never);
    replies['/api/v1/chat/conversations/N'] = () => doc('N', 'alpha');
  });

  it('is the default, not the model of the chat that was open', async () => {
    open('/chat/A');
    await waitFor(() => expect(picker().value).toBe('beta'));
    go('new');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    type('hi');
    fireEvent.click(send());
    await waitFor(() => expect(messagePosts()[0]?.[1]).toMatchObject({ model: 'alpha' }));
    expect(mocked.put).not.toHaveBeenCalled();
  });

  it('follows the saved default even when the settings arrive after the models', async () => {
    const slow = later();
    replies['/api/v1/chat/settings'] = () => slow.promise;
    open('/chat');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    await act(async () => slow.answer({ instructions: '', default_model: 'beta' }));
    await waitFor(() => expect(picker().value).toBe('beta'));
  });

  it('becomes the default once it was picked', async () => {
    open('/chat');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    fireEvent.change(picker(), { target: { value: 'beta' } });
    type('hi');
    fireEvent.click(send());
    await waitFor(() => expect(mocked.put).toHaveBeenCalledWith('/api/v1/chat/settings', { default_model: 'beta' }));
  });
});

describe('refused and failed actions', () => {
  it('regenerating an answer keeps the draft in the message box', async () => {
    open('/chat/A');
    await screen.findByText('answer in A');
    type('a long draft');
    mocked.post.mockResolvedValue(sent('A', 'question in A') as never);
    fireEvent.click(screen.getByRole('button', { name: /Regenerate/ }));
    await waitFor(() => expect(messagePosts()).toHaveLength(1));
    await act(async () => {});
    expect(box().value).toBe('a long draft');
  });

  it.each([
    ['removes the empty chat of a refused first message', 429, true],
    ['keeps the chat when the message may have arrived', 504, false],
  ])('%s', async (_name, status, removed) => {
    mocked.post.mockImplementation((async (path: string) => {
      if (path.endsWith('/messages')) throw new ApiError(status, { message: 'No.', code: 'x' } as never);
      return conversation('N', 'alpha');
    }) as never);
    mocked.del.mockResolvedValue({} as never);
    open('/chat');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    type('hello');
    fireEvent.click(send());
    expect((await screen.findByRole('alert')).textContent).toContain('No.');
    expect(mocked.del.mock.calls).toEqual(removed ? [['/api/v1/chat/conversations/N']] : []);
    expect(box().value).toBe('hello');
  });

  it('says when a chat could not be deleted', async () => {
    vi.stubGlobal('confirm', () => true);
    mocked.del.mockRejectedValue(new ApiError(500, { message: 'The chat is still here.', code: 'x' } as never));
    open('/chat/A');
    await screen.findByText('answer in A');
    fireEvent.click(
      screen.getAllByRole('button', { name: /(actions|options|menu).*Chat A|Chat A.*(actions|options|menu)/i })[0]!,
    );
    fireEvent.click(await screen.findByRole('menuitem', { name: /Delete/ }));
    expect((await screen.findByRole('alert')).textContent).toContain('The chat is still here.');
    expect(screen.getByLabelText('Address').textContent).toBe('/chat/A');
  });
});
