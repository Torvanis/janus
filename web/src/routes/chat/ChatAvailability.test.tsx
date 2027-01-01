/**
 * Chat offers a model or a feature only while something can serve it, and the
 * open page follows on its normal refresh without losing what was typed.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { Link, MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api, ApiError } from '../../lib/api';
import { SessionContext } from '../../app/session';
import type { Me } from '../../lib/types';
import ChatPage from './ChatPage';
import { CATALOG_EVERY } from './ModelPicker';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const upload = vi.hoisted(() =>
  vi.fn(async (f: File) => ({ id: `att-${f.name}`, filename: f.name, kind: 'text', est_tokens: 3 })),
);
vi.mock('./upload', () => ({ uploadChatAttachment: upload }));
const mocked = vi.mocked(api);

const base = { team_id: '', tokens_in: 0, tokens_out: 0, cost_usd: 0, tokens_out_per_second: 0, latency_ms: 0, created_at: '' };
const chat = {
  conversation: { id: 'A', title: 'Chat A', model: 'alpha', current_leaf_id: 'A-a', created_at: '', updated_at: '' },
  messages: [
    { ...base, id: 'A-u', parent_id: '', role: 'user', content: 'question', status: 'complete' },
    { ...base, id: 'A-a', parent_id: 'A-u', role: 'assistant', model: 'alpha', content: 'answer', status: 'complete' },
  ],
};

let down: string[];
let unavailable: Record<string, string>;
let cannotSearch: string[];
let voice: boolean;
let imageModels: string[];

const catalog = () => ({
  models: ['alpha', 'beta', 'gamma', 'paint'].map((name) => ({
    name,
    tools: imageModels.length > 0 ? ['create_image'] : [],
    not_responding: down.includes(name) || undefined,
    research: !cannotSearch.includes(name) || undefined,
  })),
  hidden: [],
  default_model: down.includes('beta') ? '' : 'beta',
  starter_prompts: [],
  categories: [],
  tools: [{ id: 'create_image', label: 'Create images', description: 'Pictures' }],
  image_models: imageModels,
  features: { shares: true, export: true, personal_plans: true, research: true, compare: true, attachments: true },
  unavailable,
  voice: {
    available: voice,
    reason: voice ? undefined : 'not_responding',
    models: [],
    default_model: '',
    default_voice: '',
    voices: {},
  },
});

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  sessionStorage.clear();
  down = [];
  unavailable = {};
  cannotSearch = [];
  voice = true;
  imageModels = ['paint'];
  mocked.get.mockImplementation(async (path: string) => {
    if (path === '/api/v1/models')
      return {
        models: ['alpha', 'beta', 'gamma', 'paint'].map((name) => ({
          id: name,
          name,
          display_name: '',
          status: 'enabled',
          modalities: [name === 'paint' ? 'image' : 'chat'],
          context_window: 8192,
        })),
        managed_models: [],
      } as never;
    if (path === '/api/v1/chat/catalog') return catalog() as never;
    if (path === '/api/v1/chat/settings') return { instructions: '', default_model: '' } as never;
    if (path === '/api/v1/chat/conversations') return { conversations: [chat.conversation] } as never;
    if (path === '/api/v1/chat/conversations/A') return chat as never;
    return {} as never;
  });
  mocked.post.mockResolvedValue({} as never);
  mocked.del.mockResolvedValue({} as never);
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.clearAllMocks();
});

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
          <Link to="/chat">go new</Link>
          <Routes>
            <Route path="/chat" element={<ChatPage />} />
            <Route path="/chat/:id" element={<ChatPage />} />
          </Routes>
        </MemoryRouter>
      </SessionContext.Provider>
    </QueryClientProvider>,
  );
}
const box = () => screen.getByLabelText('Message') as HTMLTextAreaElement;
const type = (value: string) => fireEvent.change(box(), { target: { value } });
const picker = () => screen.getByLabelText('Model', { selector: 'select' }) as HTMLSelectElement;
const send = () => document.querySelector('.chat-send') as HTMLButtonElement;
/** The page's own refresh, not a reload. */
const refresh = () => act(async () => void (await vi.advanceTimersByTimeAsync(CATALOG_EVERY + 50)));
const tray = () => fireEvent.click(screen.getByRole('button', { name: /^Tools/ }));

describe('models that do not respond', () => {
  it('stay in the list, marked, and cannot be picked', async () => {
    down = ['gamma'];
    open('/chat');
    await waitFor(() => expect(picker().value).toBe('beta'));
    fireEvent.click(screen.getByRole('button', { name: 'Model: beta' }));
    const gamma = screen.getByRole('option', { name: /^gamma.*Not responding/ });
    expect(gamma.getAttribute('aria-disabled')).toBe('true');
    fireEvent.click(gamma);
    expect(picker().value).toBe('beta');
    expect(screen.getByRole('listbox', { name: 'Models' })).toBeTruthy();
    expect([...picker().options].find((o) => o.value === 'gamma')?.disabled).toBe(true);
  });

  it('a new chat passes over a default that is down, and returns to it', async () => {
    down = ['beta'];
    open('/chat');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    down = [];
    await refresh();
    await waitFor(() => expect(picker().value).toBe('beta'));
  });

  it('an open chat keeps its model and the typed text, says why it cannot send, and goes on once the model is back', async () => {
    open('/chat/A');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    type('half a thought');
    expect(send().disabled).toBe(false);
    down = ['alpha'];
    await refresh();
    await screen.findByText(/^alpha is not responding right now/, { selector: '.chat-notice' });
    expect(picker().value).toBe('alpha');
    expect(box().value).toBe('half a thought');
    expect(send().disabled).toBe(true);
    expect(screen.getByText('answer')).toBeTruthy();
    // An edit of an earlier message is not thrown away either.
    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    const edit = screen.getByDisplayValue('question');
    fireEvent.change(edit, { target: { value: 'question, but better' } });
    fireEvent.click(screen.getAllByRole('button', { name: 'Send' }).find((b) => b !== send())!);
    await screen.findByText(/^alpha is not responding right now/, { selector: '.chat-error' });
    expect(screen.getByDisplayValue('question, but better')).toBeTruthy();
    expect(mocked.post).not.toHaveBeenCalled();
    down = [];
    await refresh();
    await waitFor(() =>
      expect(screen.queryByText(/^alpha is not responding right now/, { selector: '.chat-notice' })).toBeNull(),
    );
    expect(box().value).toBe('half a thought');
    expect(send().disabled).toBe(false);
  });

  it('says so when no chat model responds', async () => {
    down = ['alpha', 'beta', 'gamma'];
    unavailable = { chat: 'not_responding' };
    open('/chat');
    await screen.findByText(/^No chat model is responding at the moment/);
    type('hello');
    expect(send().disabled).toBe(true);
  });

  it('a first message that is refused leaves no empty chat behind, and the text stays', async () => {
    mocked.post.mockImplementation(async (path: string) => {
      if (path === '/api/v1/chat/conversations') return { ...chat.conversation, id: 'N' } as never;
      throw new ApiError(503, {
        message: 'beta is not responding at the moment.',
        code: 'upstream.unavailable',
        type: 'server_error',
      } as never);
    });
    open('/chat');
    await waitFor(() => expect(picker().value).toBe('beta'));
    type('hello');
    fireEvent.click(send());
    await screen.findByText('beta is not responding at the moment.');
    await waitFor(() => expect(mocked.del).toHaveBeenCalledWith('/api/v1/chat/conversations/N'));
    expect(box().value).toBe('hello');
  });
});

describe('features nothing can serve', () => {
  it('go from the open page and come back, and the text stays', async () => {
    open('/chat/A');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    type('half a thought');
    tray();
    await screen.findByLabelText('Your images model');
    expect(screen.getByRole('switch', { name: 'Create images' })).toBeTruthy();
    expect(screen.getByRole('switch', { name: 'Deep research' })).toBeTruthy();
    expect(screen.getByRole('group', { name: 'Compare with' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Talk' })).toBeTruthy();

    imageModels = [];
    voice = false;
    cannotSearch = ['alpha', 'beta', 'gamma'];
    unavailable = { image: 'not_responding', research: 'not_responding', compare: 'not_responding' };
    await refresh();
    await waitFor(() => expect(screen.queryByLabelText('Your images model')).toBeNull());
    expect(screen.queryByRole('switch', { name: 'Create images' })).toBeNull();
    expect(screen.queryByRole('switch', { name: 'Deep research' })).toBeNull();
    expect(screen.queryByRole('group', { name: 'Compare with' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Talk' })).toBeNull();
    expect(box().value).toBe('half a thought');

    imageModels = ['paint'];
    voice = true;
    cannotSearch = [];
    unavailable = {};
    await refresh();
    await screen.findByLabelText('Your images model');
    expect(screen.getByRole('switch', { name: 'Deep research' })).toBeTruthy();
    expect(box().value).toBe('half a thought');
  });

  it('a failed refresh changes nothing', async () => {
    open('/chat/A');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    const answer = mocked.get.getMockImplementation()!;
    mocked.get.mockImplementation(async (path: string) => {
      if (path === '/api/v1/chat/catalog') throw new ApiError(502, { message: 'x', code: 'x', type: 'x' } as never);
      return answer(path);
    });
    await refresh();
    expect(picker().value).toBe('alpha');
    expect(screen.getByRole('button', { name: 'Talk' })).toBeTruthy();
  });

  it('deep research that was picked is turned off with a word about it', async () => {
    open('/chat/A');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    tray();
    fireEvent.click(await screen.findByRole('switch', { name: 'Deep research' }));
    expect(screen.getByRole('button', { name: 'Turn off deep research' })).toBeTruthy();
    cannotSearch = ['alpha'];
    await refresh();
    await screen.findByText(/^Deep research was turned off: alpha cannot search/);
    expect(screen.queryByRole('button', { name: 'Turn off deep research' })).toBeNull();
    // Another model can: the switch stays, off, and says what to do.
    expect((screen.getByRole('switch', { name: 'Deep research' }) as HTMLInputElement).disabled).toBe(true);
    expect(screen.getByText(/^This model cannot search the web/)).toBeTruthy();
  });

  it('a compared model that stops responding leaves the comparison', async () => {
    open('/chat/A');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    tray();
    fireEvent.click(await screen.findByLabelText('Compare with beta'));
    fireEvent.click(screen.getByLabelText('Compare with gamma'));
    expect(screen.getByText('Compare 3 models')).toBeTruthy();
    down = ['gamma'];
    await refresh();
    await screen.findByText('Compare 2 models');
    expect(screen.queryByLabelText('Compare with gamma')).toBeNull();
    expect(screen.getByText(/^gamma is not responding/)).toBeTruthy();
    down = ['beta', 'gamma'];
    await refresh();
    await screen.findByText(/Compare was turned off/);
  });

  it('sound files are refused with the reason, other files are not', async () => {
    unavailable = { sound: 'not_responding' };
    open('/chat/A');
    await waitFor(() => expect(picker().value).toBe('alpha'));
    const input = screen.getByLabelText('Choose files') as HTMLInputElement;
    await waitFor(() => expect(input.accept).not.toContain('.mp3'));
    fireEvent.change(input, {
      target: {
        files: [new File(['a'], 'song.mp3', { type: 'audio/mpeg' }), new File(['b'], 'notes.txt', { type: 'text/plain' })],
      },
    });
    await screen.findByText(/^Sound files cannot be used right now/);
    expect(upload.mock.calls.map(([f]) => f.name)).toEqual(['notes.txt']);
    unavailable = {};
    await refresh();
    await waitFor(() => expect(input.accept).toContain('.mp3'));
  });
});
