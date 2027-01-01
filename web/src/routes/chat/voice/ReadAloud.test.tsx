import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ChatMessage } from '../ChatPage';
import { VoiceCall } from './call';
import { canBeRead, ReadAloudButton } from './ReadAloud';
import { SampleButton } from './SampleButton';
import { samples } from './sample';

class FakeSource {
  static all: FakeSource[] = [];
  buffer: { length: number } | null = null;
  onended: (() => void) | null = null;
  at = 0;
  constructor() {
    FakeSource.all.push(this);
  }
  connect() {}
  start(at: number) {
    this.at = at;
  }
}
class FakeContext {
  static all: FakeContext[] = [];
  state = 'running';
  currentTime = 0;
  destination = {};
  constructor() {
    FakeContext.all.push(this);
  }
  resume = vi.fn(async () => undefined);
  close = vi.fn(async () => {
    this.state = 'closed';
  });
  createBuffer(_c: number, length: number) {
    return { length, copyToChannel() {} };
  }
  createBufferSource() {
    return new FakeSource();
  }
}

interface Asked {
  path: string;
  part: number;
  body: Record<string, unknown>;
  signal: AbortSignal;
  lines: (...l: unknown[]) => Promise<void>;
  close: () => Promise<void>;
  refuse: (status: number, message: string) => Promise<void>;
}
let asked: Asked[];
const seconds = (n: number) => ({ pcm: btoa('\0\x10'.repeat(24000 * n)) });
const context = () => FakeContext.all.at(-1)!;

beforeEach(() => {
  asked = [];
  FakeContext.all = [];
  FakeSource.all = [];
  vi.stubGlobal('AudioContext', FakeContext);
  vi.spyOn(globalThis, 'fetch').mockImplementation(
    (path, init) =>
      new Promise((resolve, reject) => {
        let out!: ReadableStreamDefaultController<Uint8Array>;
        const stream = new ReadableStream<Uint8Array>({ start: (c) => void (out = c) });
        const signal = init!.signal!;
        signal.addEventListener('abort', () => reject(new DOMException('gone', 'AbortError')));
        const body = JSON.parse(String(init!.body)) as Record<string, unknown>;
        const answer = new Response(stream, { status: 200 });
        const step = (f: () => void) => act(async () => (f(), void (await new Promise((r) => setTimeout(r, 5)))));
        asked.push({
          path: String(path),
          part: body.part as number,
          body,
          signal,
          lines: (...l) =>
            step(() => {
              resolve(answer);
              for (const x of l) out.enqueue(new TextEncoder().encode(JSON.stringify(x) + '\n'));
            }),
          close: () => step(() => out.close()),
          refuse: (status, message) =>
            step(() => resolve(new Response(JSON.stringify({ error: { message, code: 'x', type: 'x' } }), { status }))),
        });
      }),
  );
});
afterEach(() => {
  cleanup();
  samples.stop();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

const button = () => screen.getByRole('button') as HTMLButtonElement;
const isIdle = () => expect(button().getAttribute('aria-label')).toBe('Read aloud');
const soon = () => act(async () => void (await new Promise((r) => setTimeout(r, 450))));

describe('Read aloud', () => {
  it('gets ready, plays with the first sound, and asks for the next part only when it is needed', async () => {
    render(<ReadAloudButton conversation="c1" message="m1" />);
    isIdle();
    fireEvent.click(button());
    // Safari only lets a press start sound: the context is there before any answer.
    expect(FakeContext.all).toHaveLength(1);
    expect(context().resume).toHaveBeenCalled();
    expect(button().getAttribute('aria-label')).toBe('Stop reading aloud');
    expect(button().getAttribute('aria-busy')).toBe('true');
    expect(screen.getByRole('status').textContent).toBe('Getting ready to read aloud');
    expect(asked.map((a) => [a.path, a.body])).toEqual([['/api/v1/chat/conversations/c1/messages/m1/speech', { part: 0 }]]);

    await asked[0]!.lines({ parts: 3 }, seconds(3));
    expect(button().dataset.state).toBe('playing');
    expect(asked).toHaveLength(1); // one request at a time
    await asked[0]!.lines({ done: true });
    await asked[0]!.close();
    await waitFor(() => expect(asked.map((a) => a.part)).toEqual([0, 1]));
    await asked[1]!.lines({ parts: 3 }, seconds(20), { done: true });
    await asked[1]!.close();
    expect(FakeSource.all[1]!.at - FakeSource.all[0]!.at).toBeCloseTo(3); // without a gap

    await soon();
    expect(asked).toHaveLength(2); // 23 s are ready, that is enough for now
    context().currentTime = 13;
    await waitFor(() => expect(asked.map((a) => a.part)).toEqual([0, 1, 2]));
    await asked[2]!.lines({ parts: 3 }, seconds(1), { done: true });
    await asked[2]!.close();
    await waitFor(() => expect(FakeSource.all.at(-1)!.onended).not.toBeNull());
    expect(button().dataset.state).toBe('playing');
    act(() => FakeSource.all.at(-1)!.onended!());
    isIdle();
    expect(context().state).toBe('closed');
    await soon();
    expect(asked).toHaveLength(3);
  });

  it('lets the last word reach the ear before it closes the sound', async () => {
    render(<ReadAloudButton conversation="c1" message="m1" />);
    fireEvent.click(button());
    Object.assign(context(), { outputLatency: 0.2 }); // headphones
    await asked[0]!.lines({ parts: 1 }, seconds(1), { done: true });
    await asked[0]!.close();
    await waitFor(() => expect(FakeSource.all.at(-1)!.onended).not.toBeNull());
    act(() => FakeSource.all.at(-1)!.onended!());
    await act(async () => void (await new Promise((r) => setTimeout(r, 200))));
    expect(context().state).toBe('running');
    await waitFor(isIdle);
    expect(context().state).toBe('closed');
  });

  it('asks for two parts at once where the speech comes in one piece, and plays them in order', async () => {
    render(<ReadAloudButton conversation="c1" message="m1" ahead={2} />);
    fireEvent.click(button());
    expect(asked).toHaveLength(1);
    await asked[0]!.lines({ parts: 3 });
    expect(asked.map((a) => a.part)).toEqual([0, 1]);
    await asked[1]!.lines({ parts: 3 }, seconds(2), { done: true });
    await asked[1]!.close();
    expect(FakeSource.all).toHaveLength(0); // it waits for the first part
    await asked[0]!.lines(seconds(1), { done: true });
    await asked[0]!.close();
    expect(FakeSource.all.map((s) => s.buffer!.length / 24000)).toEqual([1, 2]);
    expect(FakeSource.all[0]!.at).toBeLessThan(FakeSource.all[1]!.at);
  });

  it('stops when pressed again, and asks for nothing more', async () => {
    render(<ReadAloudButton conversation="c1" message="m1" />);
    fireEvent.click(button());
    fireEvent.click(button());
    isIdle();
    expect(asked[0]!.signal.aborted).toBe(true);
    fireEvent.click(button());
    await asked[1]!.lines({ parts: 9 }, seconds(1));
    expect(button().dataset.state).toBe('playing');
    fireEvent.click(button());
    isIdle();
    expect(asked[1]!.signal.aborted).toBe(true);
    expect(FakeContext.all.map((c) => c.state)).toEqual(['closed', 'closed']);
    await soon();
    expect(asked).toHaveLength(2);
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('reads one reply at a time, and falls silent for a sample, a call and when it is gone', async () => {
    const { unmount } = render(
      <>
        <ReadAloudButton conversation="c1" message="m1" />
        <ReadAloudButton conversation="c1" message="m2" />
        <SampleButton model="gpt-live" voice="halo" label="Halo">
          <select aria-label="Voice" />
        </SampleButton>
      </>,
    );
    const [first, second, sample] = screen.getAllByRole('button') as HTMLButtonElement[];
    fireEvent.click(first!);
    await asked[0]!.lines({ parts: 9 }, seconds(1));
    fireEvent.click(second!);
    expect([first!.dataset.state, second!.dataset.state]).toEqual(['idle', 'loading']);
    expect(asked.map((a) => a.signal.aborted)).toEqual([true, false]);
    fireEvent.click(sample!);
    expect([first!.dataset.state, second!.dataset.state]).toEqual(['idle', 'idle']);
    expect(asked[1]!.signal.aborted).toBe(true);

    fireEvent.click(first!);
    await asked[3]!.lines({ parts: 9 }, seconds(1));
    void new VoiceCall({} as never).start().catch(() => undefined);
    await waitFor(() => expect(first!.dataset.state).toBe('idle'));
    expect(asked[3]!.signal.aborted).toBe(true);

    fireEvent.click(second!);
    unmount();
    expect(asked[4]!.signal.aborted).toBe(true);
    expect(FakeContext.all.every((c) => c.state === 'closed')).toBe(true);
  });

  it('goes on when the settings with the sample button open and close', async () => {
    const reader = <ReadAloudButton conversation="c1" message="m1" />;
    const { rerender } = render(reader);
    fireEvent.click(button());
    await asked[0]!.lines({ parts: 9 }, seconds(1));
    rerender(
      <>
        {reader}
        <SampleButton model="gpt-live" voice="halo" label="Halo">
          <select aria-label="Voice" />
        </SampleButton>
      </>,
    );
    rerender(reader);
    expect(asked[0]!.signal.aborted).toBe(false);
  });

  it('says why it could not read, and after what was heard', async () => {
    render(<ReadAloudButton conversation="c1" message="m1" />);
    fireEvent.click(button());
    await asked[0]!.refuse(400, 'There is nothing to read aloud in this reply.');
    expect((await screen.findByRole('alert')).textContent).toBe('There is nothing to read aloud in this reply.');
    expect(button().getAttribute('aria-describedby')).toBe(screen.getByRole('alert').id);
    isIdle();

    fireEvent.click(button());
    expect(screen.queryByRole('alert')).toBeNull();
    await asked[1]!.lines({ parts: 2 }, { pcm: btoa('\0\x10'.repeat(9600)) }, { done: true }); // 0.4 s
    await asked[1]!.close();
    await waitFor(() => expect(asked).toHaveLength(3));
    await asked[2]!.refuse(429, 'Your limit is used up.');
    expect(button().dataset.state).toBe('playing');
    act(() => FakeSource.all.at(-1)!.onended!()); // heard to its end, not only for as long as it should take
    expect((await screen.findByRole('alert')).textContent).toBe('Your limit is used up.');
    expect(context().state).toBe('closed');

    fireEvent.click(button());
    await asked[3]!.lines({ parts: 1 }, { pcm: btoa('\0\x10') });
    await asked[3]!.close(); // cut off without an end
    await waitFor(() => expect(FakeSource.all.at(-1)!.onended).not.toBeNull());
    act(() => FakeSource.all.at(-1)!.onended!());
    expect((await screen.findByRole('alert')).textContent).toBe('This reply could not be read aloud. Try again.');
  });

  /** Answers the parts in turn; undefined is one the voice has no sound for. */
  async function answers(parts: (number | undefined)[]): Promise<void> {
    for (const [i, length] of parts.entries()) {
      await waitFor(() => expect(asked).toHaveLength(i + 1));
      await asked[i]!.lines({ parts: 4 }, ...(length ? [seconds(length), { done: true }] : [{ done: true, silent: true }]));
      await asked[i]!.close();
    }
  }

  it('skips a part the voice has no sound for, and reads the rest', async () => {
    render(<ReadAloudButton conversation="c1" message="m1" />);
    fireEvent.click(button());
    await answers([1, undefined, 1, 1]);
    expect(asked.map((a) => a.part)).toEqual([0, 1, 2, 3]);
    expect(FakeSource.all).toHaveLength(3);
    await waitFor(() => expect(FakeSource.all.at(-1)!.onended).not.toBeNull());
    act(() => FakeSource.all.at(-1)!.onended!());
    isIdle();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('ends after two parts in a row without sound, and says so', async () => {
    render(<ReadAloudButton conversation="c1" message="m1" />);
    fireEvent.click(button());
    await answers([undefined, undefined]);
    expect((await screen.findByRole('alert')).textContent).toBe('The speech model made no sound for this reply.');
    await soon();
    expect(asked).toHaveLength(2);
  });

  it('says so when all there is has no sound', async () => {
    render(<ReadAloudButton conversation="c1" message="m1" />);
    fireEvent.click(button());
    await asked[0]!.lines({ parts: 1 }, { done: true, silent: true });
    await asked[0]!.close();
    expect((await screen.findByRole('alert')).textContent).toBe('The speech model made no sound for this reply.');
  });

  it('lets the last word reach the ear before an error too, also after a phone call', async () => {
    render(<ReadAloudButton conversation="c1" message="m1" />);
    fireEvent.click(button());
    Object.assign(context(), { outputLatency: 0.2 }); // headphones
    await asked[0]!.lines({ parts: 2 }, { pcm: btoa('\0\x10'.repeat(2400)) }, { done: true }); // 0.1 s
    await asked[0]!.close();
    await waitFor(() => expect(asked).toHaveLength(2));
    context().state = 'interrupted'; // its clock stands still
    await asked[1]!.refuse(429, 'Your limit is used up.');
    await soon();
    expect(context().state).toBe('interrupted');
    expect(screen.queryByRole('alert')).toBeNull();
    context().state = 'running';
    act(() => FakeSource.all.at(-1)!.onended!());
    await act(async () => void (await new Promise((r) => setTimeout(r, 200))));
    expect(context().state).toBe('running');
    expect((await screen.findByRole('alert')).textContent).toBe('Your limit is used up.');
    expect(context().state).toBe('closed');
  });

  it('is heard on an iPhone that is switched to silent, and gives that back', () => {
    const session = { type: 'auto' };
    vi.stubGlobal('navigator', Object.assign(Object.create(navigator) as object, { audioSession: session }));
    render(<ReadAloudButton conversation="c1" message="m1" />);
    fireEvent.click(button());
    expect(session.type).toBe('playback');
    fireEvent.click(button());
    expect(session.type).toBe('auto');
  });
});

describe('which replies can be read', () => {
  const m = (over: Partial<ChatMessage>): ChatMessage =>
    ({ id: 'm', role: 'assistant', status: 'complete', content: 'Rome is in Italy.', ...over }) as ChatMessage;
  it.each<[string, boolean, Partial<ChatMessage>]>([
    ['a finished reply', true, {}],
    ['a stopped reply', true, { status: 'stopped' }],
    [
      'a reply with a picture the model made',
      true,
      { attachments: [{ kind: 'image' }] as never, activity: [{ type: 'create_image' }] as never },
    ],
    ['a reply typed during a call that only carries its total', true, { spoken: { call: { seconds: 3 } } as never }],
    ['a question', false, { role: 'user' }],
    ['a reply that is still written', false, { status: 'streaming' }],
    ['a blocked reply', false, { status: 'blocked' }],
    ['a failed reply', false, { status: 'error' }],
    ['an empty reply', false, { content: ' \n' }],
    ['a picture of an image model, with the prompt as text', false, { attachments: [{ kind: 'image' }] as never }],
    ['a remark of the voice', false, { spoken: { voice: true } as never }],
    ['a reply heard in a call', false, { spoken: { heard: 'Rome' } as never }],
  ])('%s: %s', (_what, can, over) => {
    expect(canBeRead(m(over))).toBe(can);
  });
});
