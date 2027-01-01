/**
 * Speech outside a call: a sample of a voice before choosing it, and a reply
 * that is read aloud. Janus streams it here and it is played as it comes.
 * There is one player, so only one of them is heard at a time.
 */
import { ApiError, postLines } from '../../../lib/api';

export interface SampleSnapshot {
  /** Which sample (sampleKey) or reply (replyKey) this is about, '' for none. */
  key: string;
  state: 'idle' | 'loading' | 'playing' | 'error';
  error: string;
}

type Line = { pcm: string } | { parts: number } | { done: true; silent?: true } | { error: { message: string } };
type Piece = Float32Array<ArrayBuffer>;

const IDLE: SampleSnapshot = { key: '', state: 'idle', error: '' };
const RATE = 24000;
/** Speech comes at speaking pace: this much waits for a late piece. */
const AHEAD_S = 0.2;
/** A reply is made while it is read: the next part is asked for when less than
 *  this much is left to play. */
const READ_AHEAD_S = 12;
const LOOK_EVERY_MS = 200;

export function sampleKey(model: string, voice: string): string {
  return JSON.stringify([model, voice]);
}

export function replyKey(message: string): string {
  return `reply ${message}`;
}

/** Safari on a phone: sound of this page is meant to be heard, also with the
 *  switch at the side on silent. Other browsers do not have it. */
function meantToBeHeard(on: boolean): void {
  const session = (navigator as { audioSession?: { type: string } }).audioSession;
  if (session) session.type = on ? 'playback' : 'auto';
}

function toSamples(base64: string): Piece {
  const bytes = Uint8Array.from(atob(base64), (c) => c.charCodeAt(0));
  const view = new DataView(bytes.buffer);
  return Float32Array.from({ length: bytes.length >> 1 }, (_, i) => view.getInt16(i * 2, true) / 32768);
}

class SamplePlayer {
  private snapshot = IDLE;
  private listeners = new Set<() => void>();
  /** Ends what is loading or playing. */
  private end: (() => void) | null = null;
  /** Samples heard in full, while a panel that plays them is open. */
  private clips = new Map<string, Piece[]>();
  private panels = 0;

  subscribe = (f: () => void): (() => void) => {
    this.listeners.add(f);
    return () => this.listeners.delete(f);
  };
  getSnapshot = (): SampleSnapshot => this.snapshot;

  private set(next: SampleSnapshot): void {
    this.snapshot = next;
    for (const f of this.listeners) f();
  }

  /** A panel with a play button opened; call the result when it closes. */
  open = (): (() => void) => {
    this.panels++;
    return () => {
      this.stopSample();
      if (--this.panels === 0) this.clips.clear();
    };
  };

  /** Silence, and no error shown. */
  stop = (): void => {
    this.end?.();
    this.end = null;
    if (this.snapshot !== IDLE) this.set(IDLE);
  };

  /** Stops a sample; a reply that is read aloud goes on. */
  stopSample = (): void => {
    if (!this.snapshot.key.startsWith(replyKey(''))) this.stop();
  };

  /** Stops the reading of this reply, if it is the one that is read. */
  stopReply = (message: string): void => {
    if (this.snapshot.key === replyKey(message)) this.stop();
  };

  /** Must run in the press itself: browsers want a gesture for sound. */
  play = (model: string, voice: string): Promise<void> => {
    const key = sampleKey(model, voice);
    return this.sound(key, 'The sample could not be played. Try again.', async (signal, add, mine) => {
      const kept = this.clips.get(key);
      if (kept) {
        kept.forEach(add);
        return;
      }
      const pieces = await this.fetch(model, voice, signal, add);
      if (mine() && this.panels > 0) this.clips.set(key, pieces);
    });
  };

  /**
   * Reads a reply aloud, part by part. `ahead` is how many parts may be asked
   * for at once. Must run in the press itself, as play.
   */
  read = (conversation: string, message: string, ahead: number): Promise<void> => {
    const path = `/api/v1/chat/conversations/${conversation}/messages/${message}/speech`;
    return this.sound(replyKey(message), 'This reply could not be read aloud. Try again.', async (signal, add, mine, left) => {
      let parts = 1;
      let asked = 0;
      let under = 0;
      let heard = 0; // the part whose speech is played as it comes
      const early = new Map<number, Piece[]>(); // speech of the parts after it
      const over = new Set<number>();
      const silent = new Set<number>(); // parts the voice has no sound for
      let failed: unknown = null;
      let look: () => void = () => undefined;
      const ask = async (part: number): Promise<void> => {
        under++;
        let done = false;
        try {
          await postLines<Line>(path, { part }, signal, (line) => {
            if ('error' in line) throw new ApiError(0, { code: '', type: '', ...line.error });
            if ('done' in line) {
              done = true;
              if (line.silent) silent.add(part);
            } else if ('parts' in line) parts = line.parts;
            else if (part === heard) add(toSamples(line.pcm));
            else early.set(part, [...(early.get(part) ?? []), toSamples(line.pcm)]);
            look();
          });
          if (!done) throw new Error('cut off');
          over.add(part);
          // One is skipped: a few words of another language. Two in a row, or
          // all there is, mean that nothing more would be heard.
          if (silent.has(part) && (parts === 1 || silent.has(part - 1) || silent.has(part + 1)))
            throw new ApiError(0, { code: '', type: '', message: 'The speech model made no sound for this reply.' });
          while (over.has(heard)) {
            heard++;
            early.get(heard)?.forEach(add);
            early.delete(heard);
          }
        } catch (err) {
          failed ??= err;
        }
        under--;
        look();
      };
      await new Promise<void>((finished) => {
        const timer = setInterval(() => look(), LOOK_EVERY_MS);
        look = () => {
          if (!mine() || (under === 0 && (failed || asked >= parts))) {
            clearInterval(timer);
            finished();
            return;
          }
          // The number of parts comes with the first one.
          while (!failed && asked < parts && under < ahead && left() < READ_AHEAD_S) void ask(asked++);
        };
        look();
      });
      if (failed) throw failed;
    });
  };

  /** Plays what `source` adds, until it is over and heard. */
  private async sound(
    key: string,
    trouble: string,
    source: (signal: AbortSignal, add: (piece: Piece) => void, mine: () => boolean, left: () => number) => Promise<void>,
  ): Promise<void> {
    this.stop();
    const reply = key.startsWith(replyKey(''));
    if (reply) meantToBeHeard(true);
    const leaving = new AbortController();
    let context: AudioContext | null = null;
    const wake = () => {
      // A phone call, or the screen that went dark, can have paused it.
      if (context && context.state !== 'closed' && context.state !== 'running') void context.resume().catch(() => undefined);
    };
    const end = () => {
      leaving.abort();
      document.removeEventListener('visibilitychange', wake);
      if (context && context.state !== 'closed') void context.close().catch(() => undefined);
      if (reply) meantToBeHeard(false);
    };
    this.end = end;
    const mine = () => this.end === end;
    const tell = (err: unknown) => this.set({ key, state: 'error', error: err instanceof ApiError ? err.message : trouble });
    this.set({ key, state: 'loading', error: '' });
    try {
      context = new AudioContext({ sampleRate: RATE });
      void context.resume();
      document.addEventListener('visibilitychange', wake);
      const sound = context;
      let at = 0;
      let last: AudioBufferSourceNode | null = null;
      const add = (piece: Piece) => {
        if (!mine() || piece.length === 0) return;
        const buffer = sound.createBuffer(1, piece.length, RATE);
        buffer.copyToChannel(piece, 0);
        const node = sound.createBufferSource();
        node.buffer = buffer;
        node.connect(sound.destination);
        at = Math.max(at, sound.currentTime + (last ? 0 : AHEAD_S));
        node.start(at);
        at += piece.length / RATE;
        last = node;
        if (this.snapshot.state === 'loading') this.set({ key, state: 'playing', error: '' });
      };
      let failed: unknown = null;
      try {
        await source(leaving.signal, add, mine, () => Math.max(0, at - sound.currentTime));
      } catch (err) {
        if (!reply) throw err;
        failed = err; // what was made is heard first
      }
      if (!mine()) return;
      const finish = () => {
        this.stop();
        if (failed) tell(failed);
      };
      const over = () => {
        if (!mine()) return;
        // What was played is heard a little later, most of all over Bluetooth:
        // closing at once would cut off the last word.
        const late = sound.outputLatency || sound.baseLatency;
        if (!late) finish();
        else setTimeout(() => mine() && finish(), late * 1000 + 150);
      };
      if (last) (last as AudioBufferSourceNode).onended = over;
      // The last piece can have ended before anyone listened for it.
      if (!last) finish();
      else if (sound.currentTime >= at) over();
    } catch (err) {
      if (!mine()) return;
      this.stop();
      tell(err);
    }
  }

  private async fetch(model: string, voice: string, signal: AbortSignal, add: (piece: Piece) => void): Promise<Piece[]> {
    const pieces: Piece[] = [];
    let done = false;
    // A speech model an administrator is putting a voice together with.
    const what = model.startsWith('speak:') ? { speak: model.slice(6), voice } : { voice_model: model, voice };
    await postLines<Line>('/api/v1/chat/voice/sample', what, signal, (line) => {
      if ('error' in line) throw new ApiError(0, { code: '', type: '', ...line.error });
      if ('done' in line) done = true;
      else if ('pcm' in line) {
        const piece = toSamples(line.pcm);
        pieces.push(piece);
        add(piece);
      }
    });
    if (!done) throw new Error('cut off');
    return pieces;
  }
}

export const samples = new SamplePlayer();
