import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { VoiceCall } from './call';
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

/** One request for a sample, answered by hand. */
interface Asked {
  body: unknown;
  headers: Record<string, string>;
  signal: AbortSignal;
  answer: (status?: number) => void;
  line: (l: unknown) => void;
  close: () => void;
  refuse: (status: number, message: string) => void;
}
let asked: Asked[];
const SPEECH = { pcm: btoa('\0\x10'.repeat(2400)) }; // 100 ms

beforeEach(() => {
  asked = [];
  FakeContext.all = [];
  FakeSource.all = [];
  vi.stubGlobal('AudioContext', FakeContext);
  vi.spyOn(globalThis, 'fetch').mockImplementation(
    (path, init) =>
      new Promise((resolve, reject) => {
        expect(path).toBe('/api/v1/chat/voice/sample');
        let out!: ReadableStreamDefaultController<Uint8Array>;
        const body = new ReadableStream<Uint8Array>({ start: (c) => void (out = c) });
        const signal = init!.signal!;
        signal.addEventListener('abort', () => reject(new DOMException('gone', 'AbortError')));
        asked.push({
          body: JSON.parse(String(init!.body)),
          headers: init!.headers as Record<string, string>,
          signal,
          answer: (status = 200) => resolve(new Response(body, { status })),
          line: (l) => out.enqueue(new TextEncoder().encode(JSON.stringify(l) + '\n')),
          close: () => out.close(),
          refuse: (status, message) =>
            resolve(new Response(JSON.stringify({ error: { message, code: 'x', type: 'x' } }), { status })),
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

const field = (voice = 'halo', model = 'gpt-live') => (
  <SampleButton model={model} voice={voice} label={voice}>
    <select aria-label="Voice" />
  </SampleButton>
);
const button = () => screen.getByRole('button') as HTMLButtonElement;
const press = () => fireEvent.click(button());
const isIdle = () => expect(button().getAttribute('aria-label')).toMatch(/^Play a sample of /);
async function speak(a: Asked) {
  await act(async () => {
    a.answer();
    a.line(SPEECH);
  });
  await waitFor(() => expect(button().dataset.state).toBe('playing'));
}
async function finish(a: Asked) {
  await act(async () => {
    a.line({ done: true });
    a.close();
  });
  await waitFor(() => expect(FakeSource.all.at(-1)!.onended).not.toBeNull());
  act(() => FakeSource.all.at(-1)!.onended!());
}

describe('a voice sample', () => {
  it('loads, plays as the speech comes, ends by itself, and is asked for once', async () => {
    render(field());
    expect(button().getAttribute('aria-label')).toBe('Play a sample of halo');
    press();
    expect(button().getAttribute('aria-label')).toBe('Stop the sample of halo');
    expect(button().getAttribute('aria-busy')).toBe('true');
    expect(screen.getByRole('status').textContent).toBe('Getting the sample');
    expect(asked[0]!.body).toEqual({ voice_model: 'gpt-live', voice: 'halo' });
    await speak(asked[0]!);
    expect(button().getAttribute('aria-busy')).toBe('false');
    await act(async () => asked[0]!.line(SPEECH));
    await waitFor(() => expect(FakeSource.all).toHaveLength(2));
    expect(FakeSource.all[1]!.at - FakeSource.all[0]!.at).toBeCloseTo(0.1); // without a gap
    await finish(asked[0]!);
    isIdle();
    expect(FakeContext.all[0]!.state).toBe('closed');

    press(); // from memory
    await waitFor(() => expect(button().dataset.state).toBe('playing'));
    expect(asked).toHaveLength(1);
    expect(FakeSource.all).toHaveLength(4);
  });

  it('forgets the sound when the panel closes', async () => {
    const { unmount } = render(field());
    press();
    await speak(asked[0]!);
    await finish(asked[0]!);
    unmount();
    render(field());
    press();
    expect(asked).toHaveLength(2);
  });

  it('stops when pressed again, while it loads and while it plays', async () => {
    render(field());
    press();
    press();
    isIdle();
    expect(asked[0]!.signal.aborted).toBe(true);
    press();
    await speak(asked[1]!);
    press();
    isIdle();
    expect(asked[1]!.signal.aborted).toBe(true);
    expect(FakeContext.all.map((c) => c.state)).toEqual(['closed', 'closed']);
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('stops when another voice is chosen, the panel closes or a call starts', async () => {
    const { rerender, unmount } = render(field());
    press();
    await speak(asked[0]!);
    rerender(field('marin'));
    isIdle();
    expect(asked[0]!.signal.aborted).toBe(true);

    press();
    await speak(asked[1]!);
    void new VoiceCall({} as never).start().catch(() => undefined);
    await waitFor(isIdle);
    expect(asked[1]!.signal.aborted).toBe(true);

    press();
    await speak(asked[2]!);
    unmount();
    expect(asked[2]!.signal.aborted).toBe(true);
    expect(FakeContext.all.every((c) => c.state === 'closed')).toBe(true);
  });

  it('plays one at a time', async () => {
    render(
      <>
        {field('halo')}
        {field('marin')}
      </>,
    );
    const [first, second] = screen.getAllByRole('button');
    fireEvent.click(first!);
    fireEvent.click(second!);
    expect(asked.map((a) => a.signal.aborted)).toEqual([true, false]);
    expect(first!.dataset.state).toBe('idle');
    expect(second!.dataset.state).toBe('loading');
  });

  it('says why it could not play, and tries again', async () => {
    render(field());
    press();
    await act(async () => asked[0]!.refuse(429, 'You already have 2 voice calls in progress.'));
    expect((await screen.findByRole('alert')).textContent).toBe('You already have 2 voice calls in progress.');
    expect(button().getAttribute('aria-describedby')).toBe(screen.getByRole('alert').id);
    press();
    expect(screen.queryByRole('alert')).toBeNull();
    await speak(asked[1]!);
    await act(async () => asked[1]!.line({ error: { message: 'A security check stopped it.' } }));
    expect((await screen.findByRole('alert')).textContent).toBe('A security check stopped it.');

    press(); // what broke off is not kept
    expect(asked).toHaveLength(3);
    await speak(asked[2]!);
    await act(async () => asked[2]!.close());
    expect((await screen.findByRole('alert')).textContent).toBe('The sample could not be played. Try again.');
  });

  it('cannot be pressed without a voice', () => {
    render(field(''));
    expect(button().disabled).toBe(true);
  });
});
