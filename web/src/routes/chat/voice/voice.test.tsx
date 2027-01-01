import type { ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { BrowserRouter, Link, MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { lastActivityAt } from '../../../lib/activity';
import { api, ApiError } from '../../../lib/api';
import { SessionContext } from '../../../app/session';
import type { Me } from '../../../lib/types';
import ChatPage, { chatTotalCost, type ChatMessage } from '../ChatPage';
import { clock } from './VoicePanel';

vi.mock('../../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

// --- a browser with sound ---------------------------------------------------------

class FakePort {
  onmessage: ((e: { data: unknown }) => void) | null = null;
  sent: unknown[] = [];
  postMessage(m: unknown) {
    this.sent.push(m);
  }
}
class FakeNode {
  static all: Record<string, FakeNode> = {};
  port = new FakePort();
  constructor(_c: unknown, name: string) {
    FakeNode.all[name] = this;
  }
  connect() {}
}
class FakeContext {
  static last: FakeContext;
  state = 'running';
  onstatechange: (() => void) | null = null;
  destination = {};
  audioWorklet = { addModule: vi.fn(async () => undefined) };
  constructor() {
    FakeContext.last = this;
  }
  resume = vi.fn(async () => undefined);
  close = vi.fn(async () => {
    this.state = 'closed';
  });
  sources: unknown[] = [];
  createMediaStreamSource(stream: unknown) {
    this.sources.push(stream);
    return { connect() {}, disconnect() {} };
  }
}
class FakeSocket {
  static OPEN = 1;
  static last: FakeSocket;
  readyState = 1;
  bufferedAmount = 0;
  binaryType = '';
  sent: (string | ArrayBuffer)[] = [];
  onmessage: ((e: { data: unknown }) => void) | null = null;
  onclose: (() => void) | null = null;
  constructor(
    public url: string,
    public protocols: string[],
  ) {
    FakeSocket.last = this;
  }
  send(d: string | ArrayBuffer) {
    this.sent.push(d);
  }
  close() {
    if (this.readyState === 3) return;
    this.readyState = 3;
    this.onclose?.();
  }
  /** What Janus says. */
  says(m: Record<string, unknown>) {
    act(() => this.onmessage?.({ data: JSON.stringify(m) }));
  }
  json(): Record<string, unknown>[] {
    return this.sent.filter((x): x is string => typeof x === 'string').map((x) => JSON.parse(x) as Record<string, unknown>);
  }
}

const track = {
  enabled: true,
  muted: false,
  readyState: 'live',
  stop: vi.fn(),
  onmute: null as (() => void) | null,
  onended: null as (() => void) | null,
};
/** The browser says that there are other microphones now. */
let devices: (() => void)[] = [];
const getUserMedia = vi.fn();

const speaker = () => FakeNode.all['janus-speaker']!.port;
/** 40 ms of microphone at a loudness. */
const mic = (level: number, n = 1) =>
  act(() => {
    for (let i = 0; i < n; i++) FakeNode.all['janus-mic']!.port.onmessage?.({ data: { pcm: new ArrayBuffer(1920), level } });
  });
const heard = (from: number, to: number, level = 0.1) =>
  act(() => speaker().onmessage?.({ data: { spans: [[from, to]], level } }));
/** Speech from Janus: its place in the stream, then samples. */
function frame(at: number, loud: number): ArrayBuffer {
  const b = new ArrayBuffer(8 + 1920);
  new DataView(b).setUint32(4, at, true);
  new Int16Array(b, 8).fill(loud);
  return b;
}

// --- the page -------------------------------------------------------------------------

const message = (over: Partial<ChatMessage>): ChatMessage =>
  ({
    id: 'q1',
    parent_id: '',
    role: 'user',
    content: 'How tall is it?',
    team_id: '',
    status: 'complete',
    tokens_in: 0,
    tokens_out: 0,
    tokens_cached: 0,
    cost_usd: 0,
    tokens_out_per_second: 0,
    latency_ms: 0,
    ttfb_ms: 0,
    created_at: '',
    ...over,
  }) as ChatMessage;

const conversation = {
  id: 'c1',
  team_id: '',
  title: 'How tall is it?',
  model: 'm',
  current_leaf_id: '',
  created_at: '',
  updated_at: '',
};
let voice: Record<string, unknown> | undefined;
let saved: ChatMessage[];
let personal: Record<string, unknown>[];
let settings: Record<string, unknown>;

function mockApi() {
  mocked.get.mockImplementation(async (path: string) => {
    if (path === '/api/v1/models')
      return {
        models: [{ id: 'm1', name: 'm', display_name: '', status: 'enabled', modalities: ['chat'], context_window: 8192 }],
        managed_models: [],
        personal_models: personal,
      } as never;
    if (path === '/api/v1/chat/catalog')
      return { models: [{ name: 'm' }], hidden: [], default_model: '', starter_prompts: [], categories: [], voice } as never;
    if (path === '/api/v1/chat/settings') return settings as never;
    if (path === '/api/v1/chat/conversations') return { conversations: [] } as never;
    if (path === '/api/v1/chat/conversations/c2') {
      const q2 = message({ id: 'q2', content: 'Another question' });
      return { conversation: { ...conversation, id: 'c2', current_leaf_id: 'q2' }, messages: [q2] } as never;
    }
    if (path.startsWith('/api/v1/chat/conversations/'))
      return { conversation: { ...conversation, current_leaf_id: saved[saved.length - 1]?.id ?? '' }, messages: saved } as never;
    if (path === '/api/v1/chat/prompts') return { prompts: [] } as never;
    return {} as never;
  });
  mocked.post.mockImplementation(async (path: string) => {
    if (path === '/api/v1/chat/conversations') return conversation as never;
    if (path === '/api/v1/chat/voice/tickets') return { ticket: 'secret', protocol: 'janus-chat-voice' } as never;
    return {} as never;
  });
  mocked.del.mockResolvedValue(undefined as never);
}

function renderChat(router = (page: ReactNode) => <MemoryRouter initialEntries={['/chat']}>{page}</MemoryRouter>) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const me = {
    id: 'u1',
    active_team_id: '',
    teams: [],
    feature_flags: {},
    chat_enabled: true,
    chat_available: true,
  } as unknown as Me;
  return render(
    <QueryClientProvider client={qc}>
      <SessionContext.Provider value={{ me, config: null, loading: false, error: null, refresh: () => {} }}>
        {router(
          <>
            <Link to="/models">Leave the chat</Link>
            <Link to="/chat/c2">Open another chat</Link>
            <Link to="/chat">Begin a new chat</Link>
            <Routes>
              <Route path="/models" element={<p>Another page</p>} />
              {['/chat', '/chat/:id'].map((path) => (
                <Route key={path} path={path} element={<ChatPage />} />
              ))}
            </Routes>
          </>,
        )}
      </SessionContext.Provider>
    </QueryClientProvider>,
  );
}

async function talk(): Promise<void> {
  const button = await screen.findByRole('button', { name: 'Talk' });
  await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(button);
}

/** A call in which the voice listens. */
async function inCall(): Promise<FakeSocket> {
  renderChat();
  await talk();
  await waitFor(() => expect(FakeSocket.last).toBeTruthy());
  await waitFor(() => expect(FakeNode.all['janus-speaker']).toBeTruthy());
  FakeSocket.last.says({ type: 'ready' });
  await screen.findByText('Listening');
  return FakeSocket.last;
}

beforeEach(() => {
  voice = {
    available: true,
    models: [{ name: 'gpt-live', label: 'gpt-live', kind: 'openai_live' }],
    default_model: 'gpt-live',
    default_voice: '',
    voices: { openai_live: [{ id: 'marin', label: 'Marin' }] },
  };
  saved = [];
  personal = [];
  settings = { instructions: '', default_model: 'm' };
  conversation.model = 'm';
  devices = [];
  track.readyState = 'live';
  FakeNode.all = {};
  (FakeSocket as { last?: FakeSocket }).last = undefined;
  track.enabled = true;
  track.stop.mockClear();
  getUserMedia.mockReset();
  getUserMedia.mockResolvedValue({ getAudioTracks: () => [track], getTracks: () => [track] });
  vi.stubGlobal('AudioContext', FakeContext);
  vi.stubGlobal('AudioWorkletNode', FakeNode);
  vi.stubGlobal('WebSocket', FakeSocket);
  const addEventListener = (_type: string, f: () => void) => devices.push(f);
  const removeEventListener = (_type: string, f: () => void) => (devices = devices.filter((x) => x !== f));
  Object.defineProperty(navigator, 'mediaDevices', {
    value: { getUserMedia, addEventListener, removeEventListener },
    configurable: true,
  });
  Object.defineProperty(window, 'isSecureContext', { value: true, configurable: true });
  mockApi();
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
  vi.useRealTimers();
});

describe('the voice button', () => {
  it('is there only when the server says this person can talk', async () => {
    voice = { ...voice, available: false, reason: 'child' };
    const { unmount } = renderChat();
    await screen.findByRole('button', { name: 'Send' });
    await waitFor(() => expect(mocked.get).toHaveBeenCalledWith('/api/v1/chat/catalog'));
    expect(screen.queryByRole('button', { name: 'Talk' })).toBeNull();
    unmount();
    voice = { ...voice, available: true };
    renderChat();
    expect(await screen.findByRole('button', { name: 'Talk' })).toBeTruthy();
  });
});

describe('a voice call', () => {
  it('asks for a cleaned-up microphone, and opens the call with a ticket that is not in the address', async () => {
    const socket = await inCall();
    expect(getUserMedia).toHaveBeenCalledWith({
      audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true, autoGainControl: true },
    });
    expect(mocked.post).toHaveBeenCalledWith('/api/v1/chat/voice/tickets', { conversation_id: 'c1', model: 'm' });
    expect(socket.url).toBe('ws://localhost:3000/api/v1/chat/voice/call');
    expect(socket.protocols).toEqual(['janus-chat-voice', 'ticket.secret']);
    // The keyboard follows into the call, and the page does not read the
    // chat out over it.
    expect(document.activeElement?.getAttribute('aria-label')).toBe('Turn microphone off');
    expect(document.querySelector('.chat-thread')?.getAttribute('aria-live')).toBe('off');
  });

  it('says when it runs on the person’s own plan', async () => {
    const socket = await inCall();
    expect(screen.queryByText(/Experimental/)).toBeNull();
    socket.says({ type: 'ready', chatgpt_plan: true });
    expect(await screen.findByText('Your ChatGPT plan · Experimental')).toBeTruthy();
  });

  it('shows what is said, who is thinking and who is speaking', async () => {
    const socket = await inCall();
    socket.says({ type: 'caption', turn: 1, who: 'you', text: ' How are' });
    socket.says({ type: 'caption', turn: 1, who: 'you', text: ' you?' });
    expect(screen.getByText('How are you?')).toBeTruthy();
    socket.says({ type: 'thinking', on: true });
    expect(screen.getByText('Thinking')).toBeTruthy();
    socket.says({ type: 'caption', turn: 2, who: 'voice', text: 'Let me check.' });
    heard(0, 100);
    expect(screen.getByText('Speaking')).toBeTruthy();
    expect(screen.getByText('Let me check.')).toBeTruthy();
    // Silence in the stream is not speech: the times still go back.
    expect(socket.json()).toEqual([{ type: 'played', spans: [[0, 100]] }]);
  });

  it('counts what the person says as activity, not noise, silence or the voice', async () => {
    const socket = await inCall();
    const before = lastActivityAt();
    const clock = vi.spyOn(Date, 'now').mockReturnValue(before + 600_000);
    try {
      mic(0.001, 5);
      socket.says({ type: 'caption', turn: 1, who: 'you', text: ' … ' });
      socket.says({ type: 'caption', turn: 2, who: 'voice', text: 'Are you there?' });
      expect(lastActivityAt()).toBe(before);
      socket.says({ type: 'caption', turn: 3, who: 'you', text: 'はい' });
      expect(lastActivityAt()).toBe(before + 600_000);
    } finally {
      clock.mockRestore();
    }
  });

  it('puts what was saved into the chat as it happens', async () => {
    const socket = await inCall();
    socket.says({ type: 'message', message: message({ spoken: {} }), leaf: 'q1' });
    const a = message({ id: 'a1', parent_id: 'q1', role: 'assistant', model: 'm', content: '330 metres, in writing.' });
    socket.says({ type: 'message', message: a, leaf: 'a1' });
    socket.says({ type: 'spoken', message_id: 'a1', spoken: { heard: 'It is 330', interrupted: true } });
    expect(await screen.findByText('330 metres, in writing.')).toBeTruthy();
    expect(screen.getByText('It is 330')).toBeTruthy();
    expect(screen.getByText('You interrupted here')).toBeTruthy();
  });

  it('shows what was typed in another window during the call', async () => {
    const socket = await inCall();
    socket.says({ type: 'message', message: message({ spoken: {} }), leaf: 'q1' });
    const typed = message({ id: 't1', parent_id: 'q1', content: 'Typed in another window' });
    socket.says({ type: 'message', message: typed, leaf: 't1', typed: true });
    const reply = message({ id: 't2', parent_id: 't1', role: 'assistant', model: 'm', content: 'Answered in writing.' });
    socket.says({ type: 'message', message: reply, leaf: 't2', typed: true });
    socket.says({
      type: 'message',
      message: message({ id: 'q2', parent_id: 't2', content: 'And how old?', spoken: {} }),
      leaf: 'q2',
    });
    expect(await screen.findByText('And how old?')).toBeTruthy();
    for (const text of ['How tall is it?', 'Typed in another window', 'Answered in writing.'])
      expect(screen.getAllByText(text).length).toBeGreaterThan(0);
  });

  it('says why a second call in the same chat does not start', async () => {
    const why =
      'A voice call is already open in this chat, in another window or on another device. End that call first, or start a new chat.';
    const socket = await inCall();
    socket.says({ type: 'ending', reason: 'refused', code: 'policy.voice_limit', message: why });
    act(() => socket.close());
    expect(await screen.findByText(new RegExp('already open in this chat'))).toBeTruthy();
  });

  it('takes an answer back that nobody heard, when the person goes on with the question', async () => {
    const socket = await inCall();
    socket.says({ type: 'message', message: message({ content: 'I would like to know.', spoken: {} }), leaf: 'q1' });
    const a = (id: string, content: string) => message({ id, parent_id: 'q1', role: 'assistant', model: 'm', content });
    socket.says({ type: 'message', message: a('a1', 'What would you like to know?'), leaf: 'a1' });
    expect(await screen.findByText('What would you like to know?')).toBeTruthy();
    socket.says({ type: 'withdrawn', message_id: 'a1', leaf: 'q1' });
    socket.says({
      type: 'message',
      message: message({ content: 'I would like to know. How tall is it?', spoken: {} }),
      leaf: 'q1',
    });
    socket.says({ type: 'message', message: a('a2', 'It is 330 meters tall.'), leaf: 'a2' });
    expect(await screen.findByText('It is 330 meters tall.')).toBeTruthy();
    expect(screen.queryByText('What would you like to know?')).toBeNull();
    // It is gone, not another version of the answer.
    expect(screen.queryByLabelText('Previous version')).toBeNull();
    expect(screen.getAllByText(/I would like to know/)).toHaveLength(1);
  });

  it('falls silent at once when the person talks over it, and says where', async () => {
    const socket = await inCall();
    heard(0, 1500);
    mic(0.2, 2);
    expect(speaker().sent).toEqual([]); // a click of the tongue is not speech
    mic(0.2, 1);
    expect(speaker().sent).toEqual([{ flush: true }]);
    expect(socket.json().filter((m) => m.type === 'interrupted')).toEqual([{ type: 'interrupted', at: 1500 }]);
    // What the voice still says is dropped, until it stops ...
    act(() => socket.onmessage?.({ data: frame(1540, 3000) }));
    expect(speaker().sent).toHaveLength(1);
    // ... which a pause between two of its words is not.
    const comes = (from: number, chunks: number, loud: number) =>
      act(() => {
        for (let i = 0; i < chunks; i++) socket.onmessage?.({ data: frame(from + 40 * i, loud) });
      });
    comes(1580, 6, 0);
    comes(1820, 2, 3000);
    expect(speaker().sent).toHaveLength(1);
    comes(1900, 10, 0);
    comes(2300, 1, 3000);
    expect(speaker().sent).toHaveLength(3);
  });

  it('leaves it to Janus to notice the person where Janus listens itself', async () => {
    const s = await inCall();
    s.says({ type: 'ready', hears: true });
    act(() => s.onmessage?.({ data: frame(0, 3000) }));
    heard(0, 40);
    // It holds its breath meanwhile, so that the person hears silence at once.
    mic(0.2, 3);
    expect(speaker().sent.at(-1)).toEqual({ hold: true });
    mic(0.2, 3);
    expect(s.json().some((m) => m.type === 'interrupted')).toBe(false);
    s.says({ type: 'discard' });
    expect(speaker().sent.at(-1)).toEqual({ flush: true });
    const before = speaker().sent.length;
    await new Promise((r) => setTimeout(r, 900));
    expect(speaker().sent).toHaveLength(before);
  });

  it('goes on where it was when what it heard was only a noise', async () => {
    const s = await inCall();
    s.says({ type: 'ready', hears: true });
    heard(0, 40);
    mic(0.2, 3);
    expect(speaker().sent.at(-1)).toEqual({ hold: true });
    await waitFor(() => expect(speaker().sent.at(-1)).toEqual({ hold: false }), { timeout: 2000 });
  });

  it('shows a turn that is rewritten while it is said, and a question that went wrong', async () => {
    const s = await inCall();
    s.says({ type: 'caption', turn: 1, who: 'you', text: 'How war', whole: true });
    s.says({ type: 'caption', turn: 1, who: 'you', text: 'How warm is it?', whole: true });
    expect(screen.getByText('How warm is it?')).toBeTruthy();
    s.says({ type: 'notice', text: 'Janus did not catch that. Please say it again.' });
    expect(screen.getByText(/did not catch that/)).toBeTruthy();
    s.says({ type: 'caption', turn: 2, who: 'you', text: 'And now?', whole: true });
    expect(screen.queryByText(/did not catch that/)).toBeNull();
  });

  it('lets the voice go on after a remark, but not in a pause between words', async () => {
    const socket = await inCall();
    heard(0, 1500);
    mic(0.2, 4);
    mic(0.001, 12);
    act(() => socket.onmessage?.({ data: frame(1540, 3000) }));
    expect(speaker().sent).toEqual([{ flush: true }]);
    mic(0.001, 8);
    act(() => socket.onmessage?.({ data: frame(1580, 3000) }));
    expect(speaker().sent).toHaveLength(2);
  });

  it('does not take the room for the person', async () => {
    const socket = await inCall();
    mic(0.018, 400); // a fan
    heard(0, 1500);
    mic(0.03, 10);
    expect(socket.json().some((m) => m.type === 'interrupted')).toBe(false);
  });

  it('empties the buffer when Janus says so', async () => {
    const socket = await inCall();
    socket.says({ type: 'discard' });
    expect(speaker().sent).toEqual([{ flush: true }]);
  });

  it('sends silence while the microphone is off', async () => {
    const socket = await inCall();
    const loud = new Uint8Array(1920).fill(7).buffer;
    const say = () => act(() => FakeNode.all['janus-mic']!.port.onmessage?.({ data: { pcm: loud.slice(0), level: 0.2 } }));
    say();
    fireEvent.click(screen.getByRole('button', { name: 'Turn microphone off' }));
    expect(track.enabled).toBe(false);
    expect(screen.getByText('Microphone off')).toBeTruthy();
    say();
    const [on, off] = socket.sent as ArrayBuffer[];
    expect(new Uint8Array(on!)[0]).toBe(7);
    expect(off!.byteLength).toBe(1920);
    expect(new Uint8Array(off!).every((x) => x === 0)).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'Turn microphone on' }));
    expect(track.enabled).toBe(true);
  });

  it('ends: lets go of the microphone, and shows the saved chat and the composer again', async () => {
    const socket = await inCall();
    fireEvent.click(screen.getByRole('button', { name: 'End call' }));
    expect(socket.json()).toContainEqual({ type: 'end' });
    expect(track.stop).toHaveBeenCalled();
    expect(FakeContext.last.close).toHaveBeenCalled();
    saved = [
      message({ spoken: {} }),
      message({
        id: 'a1',
        parent_id: 'q1',
        role: 'assistant',
        model: 'gpt-live',
        content: 'Hello.',
        spoken: { voice: true, call: { seconds: 75, cost_usd: 0.0625, reason: 'completed' } },
      }),
    ];
    socket.says({ type: 'ended', reason: 'completed' });
    act(() => socket.close());
    expect(await screen.findByLabelText('Message')).toBeTruthy();
    expect(await screen.findByText(/Voice call · 1:15 · \$0\.0625/)).toBeTruthy();
    expect(screen.queryByRole('region', { name: 'Voice call' })).toBeNull();
    expect(chatTotalCost(saved)).toBeCloseTo(0.0625);
  });

  it('says why Janus ended it', async () => {
    const socket = await inCall();
    socket.says({
      type: 'ending',
      reason: 'max_length',
      code: 'policy.voice_limit',
      message: 'This call reached the longest length.',
    });
    socket.says({ type: 'ended', reason: 'max_length' });
    act(() => socket.close());
    expect(screen.getByRole('alert').textContent).toContain('This call reached the longest length.');
    expect(document.activeElement?.textContent).toBe('Back to typing');
    fireEvent.click(screen.getByRole('button', { name: 'Back to typing' }));
    expect(await screen.findByLabelText('Message')).toBeTruthy();
  });

  it('says that the connection was lost when nobody said why', async () => {
    const socket = await inCall();
    act(() => socket.close());
    expect(screen.getByRole('alert').textContent).toContain('Connection lost');
  });

  it.each<[string, () => Promise<never>]>([
    ['is still there, and empty', async () => ({ conversation, messages: [] }) as never],
    [
      'was removed by then',
      async () => {
        throw new ApiError(404, { code: 'request.not_found', message: 'conversation was not found', type: '' });
      },
    ],
    [
      'cannot be asked for',
      async () => {
        throw new TypeError('Failed to fetch');
      },
    ],
  ])('starts a new chat after a lost call in which nobody spoke, when its chat %s', async (_how, chat) => {
    const temporary = { ...conversation, temporary: true };
    const make = mocked.post.getMockImplementation()!;
    mocked.post.mockImplementation(async (path: string, body?: unknown) =>
      path === '/api/v1/chat/conversations' ? (temporary as never) : (make(path, body) as never),
    );
    const get = mocked.get.getMockImplementation()!;
    let lost = false;
    mocked.get.mockImplementation(async (path: string) => {
      if (path !== '/api/v1/chat/conversations/c1') return get(path) as never;
      return lost ? chat() : ({ conversation: temporary, messages: [] } as never);
    });
    const socket = await inCall();
    lost = true;
    await act(async () => socket.close());
    expect(screen.getByRole('alert').textContent).toContain('Connection lost');
    mocked.post.mockClear();
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    // As it was: the same model, and still a temporary chat.
    await waitFor(() =>
      expect(mocked.post).toHaveBeenCalledWith('/api/v1/chat/conversations', { model: 'm', temporary: true, instructions: '' }),
    );
  });

  it('stays in the chat after a lost call in which something was said', async () => {
    const socket = await inCall();
    saved = [message({ spoken: {} })];
    await act(async () => socket.close());
    expect((await screen.findAllByText('How tall is it?')).length).toBeGreaterThan(0);
    mocked.post.mockClear();
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    await waitFor(() =>
      expect(mocked.post).toHaveBeenCalledWith('/api/v1/chat/voice/tickets', { conversation_id: 'c1', model: 'm' }),
    );
    expect(mocked.post).not.toHaveBeenCalledWith('/api/v1/chat/conversations', expect.anything());
  });

  it('shows a call the phone has paused, and takes the sound back when asked', async () => {
    await inCall();
    FakeContext.last.state = 'interrupted';
    act(() => FakeContext.last.onstatechange?.());
    expect(screen.getByText('Paused')).toBeTruthy();
    FakeContext.last.resume.mockClear();
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    expect(FakeContext.last.resume).toHaveBeenCalled();
    FakeContext.last.state = 'running';
    act(() => FakeContext.last.onstatechange?.());
    expect(screen.queryByText('Paused')).toBeNull();
  });
});

describe('a microphone that is unplugged during the call', () => {
  const unplug = () =>
    act(() => {
      track.readyState = 'ended';
      track.onended?.();
    });
  const next = () => ({ ...track, readyState: 'live', enabled: true, stop: vi.fn() });
  const other = (t: ReturnType<typeof next>) => ({ getAudioTracks: () => [t], getTracks: () => [t] });

  it('Continue asks for another one and goes on with it', async () => {
    await inCall();
    fireEvent.click(screen.getByRole('button', { name: 'Turn microphone off' }));
    unplug();
    expect(screen.getByText('Paused')).toBeTruthy();
    const t = next();
    getUserMedia.mockResolvedValue(other(t));
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    await waitFor(() => expect(screen.queryByText('Paused')).toBeNull());
    expect(getUserMedia).toHaveBeenCalledTimes(2);
    expect(FakeContext.last.sources).toHaveLength(2);
    expect(t.enabled).toBe(false); // it was off, and stays off
    fireEvent.click(screen.getByRole('button', { name: 'End call' }));
    expect(t.stop).toHaveBeenCalled();
  });

  it('says so when there is none, and takes the next one that is plugged in', async () => {
    await inCall();
    unplug();
    getUserMedia.mockRejectedValue(Object.assign(new Error('no'), { name: 'NotFoundError' }));
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByText(/No microphone found/)).toBeTruthy();
    expect(screen.getByText('Paused')).toBeTruthy();
    getUserMedia.mockResolvedValue(other(next()));
    act(() => devices.forEach((f) => f()));
    await waitFor(() => expect(screen.queryByText('Paused')).toBeNull());
    expect(screen.queryByText(/No microphone found/)).toBeNull();
    expect(getUserMedia).toHaveBeenCalledTimes(3);
  });

  it('a microphone that works is left alone when another one is plugged in', async () => {
    await inCall();
    act(() => devices.forEach((f) => f()));
    expect(getUserMedia).toHaveBeenCalledTimes(1);
  });
});

describe('a connection that is gone', () => {
  // React Query listens as well, and reads nothing while it is offline.
  afterEach(() => void window.dispatchEvent(new Event('online')));
  const LOST = 'Connection lost, trying again';
  const label = () => document.querySelector('.chat-voice-state')?.textContent;

  it('is said at once, and ends the call when it does not come back', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.reject(new TypeError('offline'))),
    );
    const socket = await inCall();
    vi.useFakeTimers();
    act(() => void window.dispatchEvent(new Event('offline')));
    expect(label()).toBe(LOST);
    act(() => void vi.advanceTimersByTime(9_900));
    expect(label()).toBe(LOST);
    act(() => void vi.advanceTimersByTime(200));
    expect(screen.getByRole('alert').textContent).toContain('Connection lost');
    expect(socket.readyState).toBe(3);
    expect(track.stop).toHaveBeenCalled();
  });

  it('goes on when it comes back', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.reject(new TypeError('offline'))),
    );
    await inCall();
    vi.useFakeTimers();
    act(() => void window.dispatchEvent(new Event('offline')));
    expect(label()).toBe(LOST);
    act(() => void window.dispatchEvent(new Event('online')));
    expect(label()).toBe('Listening');
    act(() => void vi.advanceTimersByTime(60_000));
    expect(label()).toBe('Listening');
  });

  it('is not taken for gone while Janus answers, as it does on the same computer', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response('ok')),
    );
    await inCall();
    await act(async () => void window.dispatchEvent(new Event('offline')));
    expect(label()).toBe('Listening');
  });

  it('is noticed by sound that does not leave the page', async () => {
    const socket = await inCall();
    socket.bufferedAmount = 100_000;
    mic(0.001);
    expect(label()).toBe('Listening');
    socket.bufferedAmount = 150_000;
    mic(0.001);
    expect(label()).toBe(LOST);
    socket.bufferedAmount = 0;
    mic(0.001);
    expect(label()).toBe('Listening');
  });
});

it('after End, nothing brings the call back on the screen', async () => {
  const socket = await inCall();
  fireEvent.click(screen.getByRole('button', { name: 'End call' }));
  const label = () => document.querySelector('.chat-voice-state')?.textContent;
  expect(label()).toBe('Ending…');
  socket.says({ type: 'thinking', on: false });
  socket.says({ type: 'caption', turn: 9, who: 'voice', text: 'Too late.' });
  socket.says({ type: 'notice', text: 'Too late as well.' });
  heard(0, 100);
  act(() => FakeContext.last.onstatechange?.());
  expect(label()).toBe('Ending…');
  expect(screen.queryByRole('timer')).toBeNull();
  expect(screen.queryByText(/Too late/)).toBeNull();
  expect(screen.queryByRole('button', { name: 'Continue' })).toBeNull();
  // What is saved still arrives.
  socket.says({ type: 'message', message: message({ content: 'Said just before', spoken: {} }), leaf: 'q1' });
  expect(await screen.findByText('Said just before')).toBeTruthy();
});

describe('who pays during a call', () => {
  const billed = () => screen.getByLabelText('Billed to').textContent;
  const plan = (id: string, owned_by: string, chat: boolean) => ({
    id,
    owned_by,
    janus: { native_name: id.split('/')[2], modalities: [chat ? 'chat' : 'realtime'] },
  });

  it('the team for a voice of the organization', async () => {
    await inCall();
    expect(billed()).toBe('Billed to Personal');
  });

  it('the person’s own plan for its voice, and the team for the answers', async () => {
    personal = [plan('my/xai/grok-voice', 'xAI Grok (SuperGrok / X Premium+)', false)];
    const mine = { name: 'my/xai/grok-voice', label: 'grok-voice (your plan)', kind: 'xai_realtime', plan: true };
    voice = { ...voice, models: [...(voice!.models as object[]), mine] };
    settings = { ...settings, voice_model: 'my/xai/grok-voice' };
    await inCall();
    expect(billed()).toBe('Voice billed to your xAI Grok plan, answers to Personal');
  });

  it('one plan for both', async () => {
    personal = [plan('my/xai/grok-voice', 'xAI Grok (SuperGrok)', false), plan('my/xai/grok-4', 'xAI Grok (SuperGrok)', true)];
    const mine = { name: 'my/xai/grok-voice', label: 'grok-voice (your plan)', kind: 'xai_realtime', plan: true };
    voice = { ...voice, models: [mine], default_model: 'my/xai/grok-voice' };
    settings = { ...settings, default_model: 'my/xai/grok-4' };
    conversation.model = 'my/xai/grok-4';
    await inCall();
    expect(billed()).toBe('Billed to your xAI Grok plan');
  });
});

describe('a call that fails in a new Temporary chat', () => {
  const made = () =>
    mocked.post.mock.calls.filter(([path]) => path === '/api/v1/chat/conversations').map(([, body]) => body as object);
  /** Refuses every ticket, or takes the call away right after it began. */
  function refuseTickets() {
    const make = mocked.post.getMockImplementation()!;
    let n = 0;
    mocked.post.mockImplementation(async (path: string, body?: unknown) => {
      if (path === '/api/v1/chat/conversations') return { ...conversation, ...(body as object), id: `c${++n}0` } as never;
      if (path === '/api/v1/chat/voice/tickets')
        throw new ApiError(503, { code: 'upstream.unavailable', message: 'The voice is not responding.', type: '' });
      if (path.endsWith('/messages')) return new Promise(() => {}) as never; // only what the chat is asked for matters
      return make(path, body) as never;
    });
    const read = mocked.get.getMockImplementation()!;
    mocked.get.mockImplementation(async (path: string) => {
      const id = /conversations\/(c\d+0)$/.exec(path)?.[1];
      if (!id) return read(path) as never;
      return { conversation: { ...conversation, id, ...made().at(-1) }, messages: [] } as never;
    });
  }
  const temporary = () => screen.getByRole('button', { name: 'Temporary' });
  async function chooses() {
    renderChat();
    await waitFor(() => expect(screen.getAllByRole('option', { name: 'm' }).length).toBeGreaterThan(0));
    fireEvent.click(temporary());
    fireEvent.click(screen.getByRole('button', { name: 'Chat settings' }));
    const field = await screen.findByLabelText('Instructions for this chat');
    fireEvent.change(field, { target: { value: 'Speak slowly.' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  }
  const asChosen = { model: 'm', temporary: true, instructions: 'Speak slowly.' };

  it('stays temporary, with its instructions, however often it is tried again', async () => {
    refuseTickets();
    await chooses();
    await talk();
    for (let n = 1; n <= 3; n++) {
      expect(await screen.findByText(/not responding/)).toBeTruthy();
      await waitFor(() => expect(mocked.del).toHaveBeenCalledWith(`/api/v1/chat/conversations/c${n}0`));
      await waitFor(() => expect(temporary().getAttribute('aria-pressed')).toBe('true'));
      expect(made()).toEqual(Array(n).fill(asChosen));
      if (n < 3) fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
      await waitFor(() => expect(made()).toHaveLength(Math.min(n + 1, 3)));
    }
    // Typing instead begins the same chat, too.
    fireEvent.click(screen.getByRole('button', { name: 'Back to typing' }));
    fireEvent.change(await screen.findByLabelText('Message'), { target: { value: 'Then in writing' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send' }));
    await waitFor(() => expect(made()).toHaveLength(4));
    expect(made()[3]).toEqual(asChosen);
  });

  it('stays temporary when it is tried again before the empty chat is gone', async () => {
    refuseTickets();
    let gone = () => {};
    mocked.del.mockImplementationOnce(() => new Promise((done) => (gone = () => done(undefined as never))) as never);
    await chooses();
    await talk();
    fireEvent.click(await screen.findByRole('button', { name: 'Try again' }));
    await waitFor(() => expect(made()).toHaveLength(2));
    await act(async () => gone());
    await waitFor(() => expect(mocked.del).toHaveBeenCalledWith('/api/v1/chat/conversations/c20'));
    expect(made()).toEqual([asChosen, asChosen]);
    // Nothing was asked for in the chat that was being deleted.
    const tickets = mocked.post.mock.calls.filter(([path]) => path === '/api/v1/chat/voice/tickets');
    expect(tickets.map(([, body]) => (body as { conversation_id: string }).conversation_id)).toEqual(['c10', 'c20']);
  });

  it('stays temporary when the empty chat could not be deleted', async () => {
    refuseTickets();
    mocked.del.mockRejectedValue(new Error('offline'));
    await chooses();
    await talk();
    await screen.findByText(/not responding/);
    await waitFor(() => expect(mocked.del).toHaveBeenCalled());
    expect(await screen.findByText('Temporary')).toBeTruthy(); // the badge of the open chat
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    await waitFor(() => expect(mocked.post.mock.calls.filter(([p]) => p === '/api/v1/chat/voice/tickets')).toHaveLength(2));
    expect(made()).toEqual([asChosen]); // the same temporary chat
  });

  it('stays temporary when Janus took the chat back after the call was lost', async () => {
    renderChat();
    await waitFor(() => expect(screen.getAllByRole('option', { name: 'm' }).length).toBeGreaterThan(0));
    fireEvent.click(temporary());
    await talk();
    await waitFor(() => expect(FakeSocket.last).toBeTruthy());
    const socket = FakeSocket.last;
    socket.says({ type: 'ready' });
    socket.says({ type: 'ending', reason: 'provider_lost', code: 'x', message: 'The voice service was lost.' });
    socket.says({ type: 'ended', reason: 'provider_lost', chat_removed: true });
    act(() => socket.close());
    fireEvent.click(await screen.findByRole('button', { name: 'Try again' }));
    await waitFor(() => expect(made()).toHaveLength(2));
    expect(made().map((b) => (b as { temporary: boolean }).temporary)).toEqual([true, true]);
  });

  it('a new chat after that starts afresh', async () => {
    refuseTickets();
    await chooses();
    await talk();
    await screen.findByText(/not responding/);
    await waitFor(() => expect(temporary().getAttribute('aria-pressed')).toBe('true'));
    fireEvent.click(screen.getByText('Open another chat'));
    await screen.findByText('Another question');
    fireEvent.click(screen.getByText('Begin a new chat'));
    await waitFor(() => expect(temporary().getAttribute('aria-pressed')).toBe('false'));
  });
});

describe('a call that cannot start', () => {
  const fails = async (text: RegExp) => {
    renderChat();
    await talk();
    expect((await screen.findByRole('alert')).textContent).toMatch(text);
    expect(FakeSocket.last).toBeUndefined();
  };
  it.each([
    ['NotAllowedError', /microphone is blocked/],
    ['NotFoundError', /No microphone found/],
    ['NotReadableError', /microphone is in use/],
  ])('%s', async (name, text) => {
    getUserMedia.mockRejectedValue(Object.assign(new Error('no'), { name }));
    await fails(text);
    // Nothing was made or asked for before the microphone was there.
    expect(mocked.post).not.toHaveBeenCalled();
  });
  it('on a page that is not on HTTPS', async () => {
    Object.defineProperty(window, 'isSecureContext', { value: false, configurable: true });
    await fails(/secure connection/);
    expect(getUserMedia).not.toHaveBeenCalled();
  });
  it('because Janus refuses: says why, and leaves no empty chat', async () => {
    const make = mocked.post.getMockImplementation()!;
    mocked.post.mockImplementation(async (path: string, body?: unknown) => {
      if (path === '/api/v1/chat/voice/tickets')
        throw new ApiError(403, {
          code: 'policy.permission_denied',
          message: 'Voice is turned off by your administrator.',
          type: '',
        });
      return make(path, body) as never;
    });
    await fails(/turned off by your administrator/);
    expect(track.stop).toHaveBeenCalled();
    await waitFor(() => expect(mocked.del).toHaveBeenCalledWith('/api/v1/chat/conversations/c1'));
  });
});

describe('a call given up while it starts', () => {
  const page = () => screen.queryByText('Another page');
  const chat = () => screen.queryByText('Another question');
  type Way = [how: string, giveUp: () => void, stays: () => HTMLElement | null];
  const leaves: Way[] = [
    ['by leaving the page', () => fireEvent.click(screen.getByText('Leave the chat')), page],
    ['by opening another chat', () => fireEvent.click(screen.getByText('Open another chat')), chat],
  ];
  /** Holds what a request gets until the function it returns is called. */
  function hold(held: string): () => void {
    const make = mocked.post.getMockImplementation()!;
    let arrive = () => {};
    const wait = new Promise<void>((done) => (arrive = done));
    mocked.post.mockImplementation(async (path: string, body?: unknown) => {
      if (path === held) await wait;
      return make(path, body) as never;
    });
    return arrive;
  }
  const deleted = () => waitFor(() => expect(mocked.del).toHaveBeenCalledWith('/api/v1/chat/conversations/c1'));

  it.each<Way>([
    ...leaves,
    [
      'by hanging up',
      () => fireEvent.click(screen.getByRole('button', { name: 'End call' })),
      () => screen.queryByRole('button', { name: 'Talk' }),
    ],
  ])('%s: moves nobody and leaves no empty chat', async (_how, giveUp, stays) => {
    const arrive = hold('/api/v1/chat/conversations');
    renderChat();
    await talk();
    await waitFor(() => expect(mocked.post).toHaveBeenCalledTimes(1));
    giveUp();
    await waitFor(() => expect(stays()).toBeTruthy());
    await act(async () => arrive());
    await deleted();
    expect(stays()).toBeTruthy();
    expect(mocked.post).toHaveBeenCalledTimes(1); // no ticket was asked for
    expect(mocked.get).not.toHaveBeenCalledWith('/api/v1/chat/conversations/c1');
    expect(track.stop).toHaveBeenCalled();
  });

  it('by leaving the page, and the chat is there before the next page is drawn', async () => {
    window.history.replaceState(null, '', '/chat');
    try {
      const arrive = hold('/api/v1/chat/conversations');
      renderChat((all) => <BrowserRouter>{all}</BrowserRouter>);
      await talk();
      await waitFor(() => expect(mocked.post).toHaveBeenCalledTimes(1));
      await act(async () => {
        screen.getByText('Leave the chat').click();
        arrive();
        await new Promise((done) => setTimeout(done)); // React draws when this is over
      });
      await deleted();
      expect(page()).toBeTruthy();
      expect(mocked.post).toHaveBeenCalledTimes(1);
      expect(mocked.get).not.toHaveBeenCalledWith('/api/v1/chat/conversations/c1');
    } finally {
      window.history.replaceState(null, '', '/');
    }
  });

  it.each(leaves)('%s once its chat is there: moves nobody and leaves no empty chat', async (_how, giveUp, stays) => {
    hold('/api/v1/chat/voice/tickets');
    renderChat();
    await talk();
    await waitFor(() => expect(mocked.post).toHaveBeenCalledTimes(2));
    giveUp();
    await waitFor(() => expect(stays()).toBeTruthy());
    await deleted();
    await act(async () => undefined);
    expect(stays()).toBeTruthy();
  });

  it.each(leaves)('%s in the call: what Janus still says about it moves nobody', async (_how, giveUp, stays) => {
    for (const removed of [true, false]) {
      const socket = await inCall();
      giveUp();
      await waitFor(() => expect(stays()).toBeTruthy());
      mocked.get.mockClear();
      socket.says({ type: 'ended', reason: 'completed', chat_removed: removed });
      await act(async () => socket.close());
      expect(stays()).toBeTruthy();
      expect(mocked.get).not.toHaveBeenCalledWith('/api/v1/chat/conversations/c1');
      cleanup();
    }
  });
});

// --- the audio thread ----------------------------------------------------------------

interface Processor {
  port: FakePort;
  process: (i: Float32Array[][], o: Float32Array[][]) => boolean;
}

describe('the audio worklet', () => {
  async function load(rate: number): Promise<Record<string, new () => Processor>> {
    const made: Record<string, new () => Processor> = {};
    vi.stubGlobal('sampleRate', rate);
    vi.stubGlobal(
      'AudioWorkletProcessor',
      class {
        port = new FakePort();
      },
    );
    vi.stubGlobal('registerProcessor', (name: string, c: new () => Processor) => (made[name] = c));
    vi.resetModules();
    await import('./worklet.js' as string);
    return made;
  }
  const tone = (hz: number, rate: number, n: number, from = 0) =>
    Float32Array.from({ length: n }, (_, i) => 0.5 * Math.sin((2 * Math.PI * hz * (i + from)) / rate));

  /** The microphone's output for a tone, in samples of 24 kHz. */
  async function record(rate: number, hz: number, seconds: number): Promise<{ samples: number; level: number }> {
    const mic = new (await load(rate))['janus-mic']!();
    for (let i = 0; i < rate * seconds; i += 128) mic.process([[tone(hz, rate, 128, i)]], []);
    const sent = mic.port.sent as { pcm: ArrayBuffer; level: number }[];
    return { samples: sent.reduce((n, m) => n + m.pcm.byteLength / 2, 0), level: sent[sent.length - 1]!.level };
  }

  it.each([48000, 44100, 24000, 16000])('turns %i Hz into 24 kHz', async (rate) => {
    const { samples, level } = await record(rate, 440, 1);
    expect(Math.abs(samples - 24000)).toBeLessThan(1000);
    expect(level).toBeCloseTo(0.3535, 1);
  });

  it('does not fold what speech cannot hold back into it', async () => {
    expect((await record(48000, 17000, 0.5)).level).toBeLessThan(0.01);
  });

  async function player() {
    const s = new (await load(24000))['janus-speaker']!();
    const add = (at: number, ms: number) => s.port.onmessage?.({ data: { at, pcm: new Int16Array(24 * ms).fill(8000).buffer } });
    const play = (ms: number) => {
      const out: number[] = [];
      for (let n = 0; n < 24 * ms; n += 120) {
        const o = new Float32Array(120);
        s.process([], [[o]]);
        out.push(...o);
      }
      return out;
    };
    const spans = () => (s.port.sent as { spans: number[][] }[]).flatMap((m) => m.spans);
    return { s, add, play, spans };
  }

  it('waits for a small buffer, then plays without a gap and reports what it played', async () => {
    const { add, play, spans } = await player();
    add(0, 40);
    expect(play(40).every((x) => x === 0)).toBe(true);
    add(40, 40);
    add(80, 40);
    const out = play(120);
    expect(out.every((x) => x > 0.2)).toBe(true);
    play(200);
    expect(spans()).toEqual([
      [0, 60],
      [60, 120],
    ]);
  });

  it('is silent while it is held, and goes on without losing anything', async () => {
    const { s, add, play, spans } = await player();
    add(0, 400);
    play(200);
    s.port.onmessage?.({ data: { hold: true } });
    expect(play(200).every((x) => x === 0)).toBe(true);
    s.port.onmessage?.({ data: { hold: false } });
    expect(play(150).every((x) => x > 0.2)).toBe(true);
    play(200);
    expect(spans().at(0)![0]).toBe(0);
    expect(spans().at(-1)![1]).toBe(400);
    // Dropping what waits ends it, too.
    s.port.onmessage?.({ data: { hold: true } });
    s.port.onmessage?.({ data: { flush: true } });
    add(1000, 100);
    expect(play(60).some((x) => x > 0.2)).toBe(true);
  });

  it('is empty at once when told to, and does not report what was dropped', async () => {
    const { s, add, play, spans } = await player();
    for (let at = 0; at < 1000; at += 40) add(at, 40);
    play(200);
    s.port.onmessage?.({ data: { flush: true } });
    expect(play(200).every((x) => x === 0)).toBe(true);
    expect(Math.max(...spans().map((x) => x[1]!))).toBe(200);
    // What comes later starts at its own place.
    add(3000, 100);
    play(200);
    expect(spans().some(([a]) => a === 3000)).toBe(true);
  });
});

describe('clock', () => {
  it('reads like one', () => {
    expect([0, 9.9, 75, 3675].map(clock)).toEqual(['0:00', '0:09', '1:15', '1:01:15']);
  });
});
