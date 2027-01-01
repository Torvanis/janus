/**
 * One voice call, as the browser has it: microphone in, speech out, and the
 * WebSocket to Janus between them. It knows nothing of React; the page
 * subscribes to `snapshot`.
 *
 * All audio goes through Janus. The provider and its credentials never reach
 * this code, and nothing here is recorded.
 */
import { markActivity } from '../../../lib/activity';
import { api, ApiError } from '../../../lib/api';
import { samples } from './sample';
import workletUrl from './worklet.js?url&no-inline';

export type VoiceState = 'starting' | 'listening' | 'thinking' | 'speaking' | 'ended';

export interface VoiceSummary {
  seconds: number;
  cost_usd?: number;
  reason: string;
}

/** What a chat message of a voice call carries (server: chatSpoken). */
export interface SpokenMark {
  /** The voice model said this by itself. */
  voice?: boolean;
  /** What was heard of an answer that the chat holds in full. */
  heard?: string;
  interrupted?: boolean;
  /** On the last message of a call. */
  call?: VoiceSummary;
}

export interface CaptionLine {
  turn: number;
  who: 'you' | 'voice';
  text: string;
}

/** Why there is no call, or no longer one. */
export interface VoiceProblem {
  title: string;
  detail: string;
  /** Starting again can help. */
  retry: boolean;
}

export interface VoiceSnapshot {
  state: VoiceState;
  muted: boolean;
  /** When the voice began to listen (Date.now()), 0 before. */
  since: number;
  captions: CaptionLine[];
  /** 0 to 1: the louder of the two sides, for the picture. */
  level: number;
  /** The phone took the microphone or the sound away, or the microphone was unplugged. */
  paused: boolean;
  /** Nothing gets through to Janus at the moment. */
  cut: boolean;
  /** Something went wrong with one question; the call goes on. */
  notice: string;
  problem: VoiceProblem | null;
  /** The voice runs on the person's own ChatGPT plan (experimental). */
  chatgptPlan: boolean;
}

export type VoiceEvent =
  | { type: 'message'; message: unknown; run_id?: string; leaf: string; title?: string; typed?: boolean }
  | { type: 'spoken'; message_id: string; spoken: SpokenMark }
  | { type: 'withdrawn'; message_id: string; leaf: string }
  | { type: 'ended'; removed: boolean; conversationId: string };

export interface VoiceCallOptions {
  /** The chat to talk in, made now if there is none yet. The call may be over
   *  by the time it is there; then nothing may be left of it. */
  conversation: () => Promise<string>;
  model: string;
  onEvent: (e: VoiceEvent) => void;
}

/** What each message of Janus carries. */
type FromJanus =
  | { type: 'ready'; hears?: boolean; chatgpt_plan?: boolean }
  | { type: 'caption'; turn: number; who: 'you' | 'voice'; text: string; whole?: boolean }
  | { type: 'notice'; text: string }
  | { type: 'thinking'; on: boolean }
  | { type: 'discard' }
  | { type: 'message'; message: unknown; run_id?: string; leaf: string; title?: string; typed?: boolean }
  | { type: 'spoken'; message_id: string; spoken: SpokenMark }
  | { type: 'withdrawn'; message_id: string; leaf: string }
  | { type: 'ending'; reason: string; code: string; message: string }
  | { type: 'ended'; reason: string; chat_removed?: boolean };

const PROBLEMS = {
  insecure: {
    title: 'Voice needs a secure connection',
    detail: 'Browsers only allow the microphone on pages that start with https://. Open Janus at its https address.',
    retry: false,
  },
  unsupported: {
    title: 'This browser cannot do voice calls',
    detail: 'Try a current version of Chrome, Edge, Firefox or Safari.',
    retry: false,
  },
  blocked: {
    title: 'The microphone is blocked',
    detail: 'Allow the microphone for this site in your browser’s settings (next to the address), then try again.',
    retry: true,
  },
  none: { title: 'No microphone found', detail: 'Connect a microphone or headset, then try again.', retry: true },
  busy: {
    title: 'The microphone is in use',
    detail: 'Another app may be using it. Close that app, then try again.',
    retry: true,
  },
  lost: {
    title: 'Connection lost',
    detail: 'The call was cut off. What was said until then is in the chat.',
    retry: true,
  },
  unreachable: {
    title: 'The call could not start',
    detail: 'Janus could not be reached. Check your connection and try again.',
    retry: true,
  },
} satisfies Record<string, VoiceProblem>;

/** What went wrong with the microphone, in the person's words. */
export function microphoneProblem(err: unknown): VoiceProblem {
  switch ((err as { name?: string } | null)?.name) {
    case 'NotAllowedError':
    case 'SecurityError':
      return PROBLEMS.blocked;
    case 'NotFoundError':
    case 'OverconstrainedError':
      return PROBLEMS.none;
    default:
      return PROBLEMS.busy;
  }
}

/** Titles for the reasons Janus ends a call for; the text comes with them. */
const END_TITLES: Record<string, string> = {
  max_length: 'The call reached its longest length',
  idle: 'The call ended because nobody spoke',
  quota_exceeded: 'A usage limit was reached',
  security_blocked: 'The call was ended',
  supported: 'The call was ended',
  policy_changed: 'The call was ended',
  refused: 'The call could not start',
  provider_limit: 'The call reached its longest length',
  provider_closed: 'The voice service ended the call',
  provider_lost: 'Connection lost',
  shutdown: 'Janus is restarting',
  user_disabled: 'The call was ended',
  access_removed: 'Voice is no longer available',
  model_disabled: 'Voice is no longer available',
};
const NO_RETRY = new Set(['quota_exceeded', 'policy_changed', 'user_disabled', 'access_removed', 'model_disabled']);

function endProblem(reason: string, message: string): VoiceProblem {
  return { title: END_TITLES[reason] ?? 'The call ended', detail: message, retry: !NO_RETRY.has(reason) };
}

/** Quieter than this is silence: GPT-Live streams it between sentences. */
const VOICE_LEVEL = 0.005;
/** How loud a person must be, over the noise of the room, to be speaking. */
const TALK_LEVEL = 0.02;
const TALK_CHUNKS = 3; // of 40 ms
/** The voice pauses between words too: silent this long, it has stopped. */
const VOICE_STOPPED_MS = 400;
/** How long the voice holds its breath for Janus to say that it was speech. */
const HOLD_MS = 800;
/** Pauses between words are up to half a second; a remark ends here. */
const QUIET_CHUNKS = 20;

/** Three seconds of sound that did not leave the page: the connection is gone. */
const STUCK_BYTES = 3 * 48000;
/** How long the call waits for the connection to come back. */
const CUT_MS = 10_000;

const MICROPHONE = {
  audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true, autoGainControl: true },
};

function levelOf(pcm: Int16Array): number {
  let sum = 0;
  for (const s of pcm) sum += s * s;
  return pcm.length ? Math.sqrt(sum / pcm.length) / 32768 : 0;
}

export class VoiceCall {
  snapshot: VoiceSnapshot = {
    state: 'starting',
    muted: false,
    since: 0,
    captions: [],
    level: 0,
    paused: false,
    cut: false,
    notice: '',
    problem: null,
    chatgptPlan: false,
  };
  private listeners = new Set<() => void>();
  private context: AudioContext | null = null;
  private stream: MediaStream | null = null;
  private listener: AudioWorkletNode | null = null;
  private source: MediaStreamAudioSourceNode | null = null;
  private asking = false;
  private devicesChanged = 0;
  private cutTimer = 0;
  private speaker: AudioWorkletNode | null = null;
  private socket: WebSocket | null = null;
  private wake: { release: () => Promise<void> } | null = null;
  private conversationId = '';
  private over = false;
  private thinking = false;
  private removed = false;
  private ending: VoiceProblem | null = null;
  private farewell = false;

  // The voice.
  private playedTo = 0;
  private lastLoud = 0;
  /** Speech is dropped as it comes: the person is talking over it. */
  private yielding = false;
  private hushMs = 0;
  /** Janus itself hears when the person talks, and stops the voice. */
  private hears = false;
  private holding = 0;
  // The person.
  private floor = 0.004;
  private loudChunks = 0;
  private quietChunks = 0;
  private talking = false;

  constructor(private options: VoiceCallOptions) {}

  subscribe = (f: () => void): (() => void) => {
    this.listeners.add(f);
    return () => this.listeners.delete(f);
  };
  getSnapshot = (): VoiceSnapshot => this.snapshot;

  private set(change: Partial<VoiceSnapshot>): void {
    this.snapshot = { ...this.snapshot, ...change };
    for (const f of this.listeners) f();
  }

  /** Must run in the click that asks for the call: browsers want a gesture. */
  async start(): Promise<void> {
    samples.stop();
    if (window.isSecureContext === false) return this.finish(PROBLEMS.insecure);
    if (!navigator.mediaDevices?.getUserMedia || typeof AudioWorkletNode === 'undefined' || typeof WebSocket === 'undefined')
      return this.finish(PROBLEMS.unsupported);
    try {
      this.context = new AudioContext({ latencyHint: 'interactive' });
      void this.context.resume();
      this.stream = await navigator.mediaDevices.getUserMedia(MICROPHONE);
    } catch (err) {
      return this.finish(microphoneProblem(err));
    }
    if (this.over) return this.release();
    try {
      await this.context.audioWorklet.addModule(workletUrl);
      if (this.over) return this.release();
      this.conversationId = await this.options.conversation();
      if (this.over) return this.release();
      const ticket = await api.post<{ ticket: string; protocol: string }>('/api/v1/chat/voice/tickets', {
        conversation_id: this.conversationId,
        model: this.options.model,
      });
      if (this.over) return this.release();
      this.connect(ticket.protocol, ticket.ticket);
    } catch (err) {
      this.finish(
        err instanceof ApiError ? { title: 'The call could not start', detail: err.message, retry: true } : PROBLEMS.unreachable,
      );
      return;
    }
    this.wire(this.context, this.stream);
  }

  private connect(protocol: string, ticket: string): void {
    const url = new URL('/api/v1/chat/voice/call', window.location.href);
    url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:';
    const socket = new WebSocket(url.toString(), [protocol, `ticket.${ticket}`]);
    socket.binaryType = 'arraybuffer';
    socket.onmessage = (e: MessageEvent<string | ArrayBuffer>) => {
      this.reached();
      if (typeof e.data === 'string') this.hear(JSON.parse(e.data) as FromJanus);
      else this.speech(e.data);
    };
    socket.onclose = () => {
      if (this.farewell || this.ending) this.finish(this.ending);
      else this.finish(this.snapshot.since ? PROBLEMS.lost : PROBLEMS.unreachable);
    };
    this.socket = socket;
  }

  private wire(context: AudioContext, stream: MediaStream): void {
    this.listener = new AudioWorkletNode(context, 'janus-mic', { numberOfInputs: 1, numberOfOutputs: 0 });
    this.listener.port.onmessage = (e: MessageEvent<{ pcm: ArrayBuffer; level: number }>) =>
      this.microphone(e.data.pcm, e.data.level);
    this.speaker = new AudioWorkletNode(context, 'janus-speaker', { numberOfInputs: 0, outputChannelCount: [1] });
    this.speaker.port.onmessage = (e: MessageEvent<{ spans: [number, number][]; level: number }>) => this.played(e.data);
    this.speaker.connect(context.destination);
    context.onstatechange = this.look;
    this.listenTo(context, stream);
    document.addEventListener('visibilitychange', this.visible);
    window.addEventListener('pagehide', this.hangUp);
    window.addEventListener('offline', this.offline);
    window.addEventListener('online', this.reached);
    navigator.mediaDevices.addEventListener?.('devicechange', this.devices);
    void this.stayAwake();
  }

  /** Connects a microphone, the first one or the next. */
  private listenTo(context: AudioContext, stream: MediaStream): void {
    this.source?.disconnect();
    this.stream = stream;
    this.source = context.createMediaStreamSource(stream);
    this.source.connect(this.listener!);
    const track = stream.getAudioTracks()[0];
    if (!track) return;
    track.enabled = !this.snapshot.muted;
    track.onmute = track.onunmute = this.look;
    track.onended = () => {
      this.look();
      if (performance.now() - this.devicesChanged < 2000) void this.regain();
    };
  }

  private ended(): boolean {
    return this.snapshot.state === 'ended';
  }

  private microphoneGone(): boolean {
    return this.stream?.getAudioTracks()[0]?.readyState === 'ended';
  }

  /** A phone call, another app or a locked screen can take either away. */
  private look = (): void => {
    if (this.snapshot.state === 'ended') return;
    const muted = this.stream?.getAudioTracks()[0]?.muted === true;
    this.set({ paused: this.context?.state !== 'running' || muted || this.microphoneGone() });
  };

  /** A headset was plugged in or pulled out. */
  private devices = (): void => {
    this.devicesChanged = performance.now();
    void this.regain();
  };

  /** An unplugged microphone never comes back by itself: a new one is asked for. */
  private async regain(): Promise<void> {
    if (!this.microphoneGone() || this.asking || this.ended()) return;
    this.asking = true;
    try {
      const stream = await navigator.mediaDevices.getUserMedia(MICROPHONE);
      if (this.ended() || !this.context) {
        for (const t of stream.getTracks()) t.stop();
        return;
      }
      this.listenTo(this.context, stream);
      this.set({ notice: '' });
      this.look();
    } catch (err) {
      const { title, detail } = microphoneProblem(err);
      if (!this.ended()) this.set({ notice: `${title}. ${detail}` });
    } finally {
      this.asking = false;
    }
  }

  // --- the connection --------------------------------------------------------------

  private offline = (): void => {
    this.cutOff();
    // The browser means the network. Janus on this very computer still answers.
    void fetch('/healthz', { cache: 'no-store' }).then(this.reached, () => undefined);
  };

  /** Nothing gets through. The browser itself notices only after minutes. */
  private cutOff(): void {
    if (this.snapshot.cut || this.snapshot.state === 'ended') return;
    this.set({ cut: true });
    this.cutTimer = window.setTimeout(() => this.finish(PROBLEMS.lost), CUT_MS);
  }

  private reached = (): void => {
    if (!this.snapshot.cut || (this.socket?.bufferedAmount ?? 0) > STUCK_BYTES) return;
    clearTimeout(this.cutTimer);
    this.set({ cut: false });
  };

  /** The screen of a phone would otherwise lock in the middle of a call. */
  private async stayAwake(): Promise<void> {
    const lock = (navigator as { wakeLock?: { request: (t: 'screen') => Promise<{ release: () => Promise<void> }> } }).wakeLock;
    try {
      this.wake = (await lock?.request('screen')) ?? null;
      if (this.over) void this.wake?.release();
    } catch {
      /* not allowed now (low battery, hidden page): the call goes on */
    }
  }

  private visible = (): void => {
    if (document.visibilityState !== 'visible' || this.over) return;
    void this.stayAwake();
    void this.resume();
  };

  /** Takes the sound and the microphone back after the phone had them. */
  resume = async (): Promise<void> => {
    await this.context?.resume().catch(() => undefined);
    await this.regain();
  };

  // --- the person ---------------------------------------------------------------

  private microphone(pcm: ArrayBuffer, level: number): void {
    if (this.over) return;
    const muted = this.snapshot.muted;
    if (this.socket?.readyState === WebSocket.OPEN && this.snapshot.since > 0) {
      if (this.socket.bufferedAmount > STUCK_BYTES) this.cutOff();
      else if (navigator.onLine !== false) this.reached();
      this.socket.send(muted ? new ArrayBuffer(pcm.byteLength) : pcm);
    }
    if (muted) level = 0;
    // The room's own noise: falls at once, rises slowly.
    this.floor = level < this.floor ? level : Math.min(0.02, this.floor * 1.01 + 0.00001);
    const loud = level > Math.max(TALK_LEVEL, this.floor * 4);
    this.loudChunks = loud ? this.loudChunks + 1 : 0;
    this.quietChunks = loud ? 0 : this.quietChunks + 1;
    if (this.loudChunks >= TALK_CHUNKS && !this.talking) {
      this.talking = true;
      if (this.voiceSounds()) (this.hears ? this.hold : this.interrupt)();
    } else if (this.talking && this.quietChunks >= QUIET_CHUNKS) {
      this.talking = false;
      this.yielding = false; // the voice went on: it was only a remark
    }
    if (this.snapshot.state !== 'speaking') this.set({ level: Math.min(1, level * 6) });
  }

  private voiceSounds(): boolean {
    return performance.now() - this.lastLoud < 250;
  }

  /**
   * Silences the voice at once. GPT-Live stops talking by itself, but only
   * says so with silence, and that takes it a moment.
   */
  private interrupt = (): void => {
    this.yielding = true;
    this.hushMs = 0;
    this.speaker?.port.postMessage({ flush: true });
    this.send({ type: 'interrupted', at: Math.round(this.playedTo) });
    this.lastLoud = 0;
    this.show();
  };

  /**
   * Silences the voice while Janus finds out whether somebody talks. If it was
   * only a noise, the voice goes on where it was.
   */
  private hold = (): void => {
    this.speaker?.port.postMessage({ hold: true });
    clearTimeout(this.holding);
    this.holding = window.setTimeout(() => this.speaker?.port.postMessage({ hold: false }), HOLD_MS);
  };

  // --- the voice ------------------------------------------------------------------

  private speech(data: ArrayBuffer): void {
    const at = new DataView(data).getUint32(4, true);
    const pcm = data.slice(8);
    if (this.yielding) {
      this.hushMs = levelOf(new Int16Array(pcm)) > VOICE_LEVEL ? 0 : this.hushMs + pcm.byteLength / 48;
      if (this.hushMs < VOICE_STOPPED_MS) return;
      this.yielding = false;
    }
    this.speaker?.port.postMessage({ at, pcm }, [pcm]);
  }

  private played(report: { spans: [number, number][]; level: number }): void {
    if (report.spans.length > 0) {
      const spans = report.spans.map(([a, b]) => [Math.floor(a), Math.ceil(b)]);
      this.playedTo = spans[spans.length - 1]![1]!;
      this.send({ type: 'played', spans });
    }
    if (report.level > VOICE_LEVEL) this.lastLoud = performance.now();
    if (this.voiceSounds()) this.set({ level: Math.min(1, report.level * 5) });
    this.show();
  }

  private show(): void {
    if (this.snapshot.state === 'ended' || this.snapshot.since === 0) return;
    // A pause between two sentences is not the end of speaking.
    const speaking = this.lastLoud > 0 && performance.now() - this.lastLoud < 700;
    const state: VoiceState = speaking ? 'speaking' : this.thinking ? 'thinking' : 'listening';
    if (state !== this.snapshot.state) this.set({ state });
  }

  // --- Janus --------------------------------------------------------------------------

  private hear(m: FromJanus): void {
    // The person hung up. Only what is saved, and how it ended, still matters.
    if (this.snapshot.state === 'ended' && ['ready', 'caption', 'notice', 'thinking'].includes(m.type)) return;
    switch (m.type) {
      case 'ready':
        this.hears = m.hears === true;
        this.set({ since: Date.now(), state: 'listening', chatgptPlan: m.chatgpt_plan === true });
        break;
      case 'caption':
        this.caption(m);
        break;
      case 'notice':
        this.set({ notice: m.text });
        break;
      case 'thinking':
        this.thinking = m.on;
        this.show();
        break;
      case 'discard':
        this.yielding = false;
        clearTimeout(this.holding);
        this.speaker?.port.postMessage({ flush: true });
        break;
      case 'message':
      case 'spoken':
      case 'withdrawn':
        this.options.onEvent(m);
        break;
      case 'ending':
        this.ending = endProblem(m.reason, m.message);
        this.speaker?.port.postMessage({ flush: true });
        break;
      case 'ended':
        this.farewell = true;
        this.removed = m.chat_removed === true;
        if (!this.ending && !['completed', 'caller_dropped'].includes(m.reason))
          this.ending = endProblem(m.reason, 'What was said until then is in the chat.');
        break;
    }
  }

  private caption(m: { turn: number; who: 'you' | 'voice'; text: string; whole?: boolean }): void {
    const captions = this.snapshot.captions.slice(-3);
    const i = captions.findIndex((c) => c.turn === m.turn);
    if (i >= 0) captions[i] = { ...captions[i]!, text: m.whole ? m.text : captions[i]!.text + m.text };
    else captions.push({ turn: m.turn, who: m.who, text: m.text });
    // Talking is using the page, like typing: it keeps the person signed in.
    if (m.who === 'you' && /[\p{L}\p{N}]/u.test(m.text)) markActivity();
    this.set(m.who === 'you' ? { captions, notice: '' } : { captions });
  }

  private send(msg: Record<string, unknown>): void {
    if (this.socket?.readyState === WebSocket.OPEN) this.socket.send(JSON.stringify(msg));
  }

  // --- controls -------------------------------------------------------------------------

  mute = (muted: boolean): void => {
    // The track too, so the browser's own microphone light goes out.
    for (const t of this.stream?.getAudioTracks() ?? []) t.enabled = !muted;
    this.set({ muted, level: 0 });
  };

  hangUp = (): void => {
    if (this.over) return;
    this.speaker?.port.postMessage({ flush: true });
    if (this.socket?.readyState === WebSocket.OPEN && this.snapshot.since > 0) {
      this.farewell = true;
      this.send({ type: 'end' });
      this.quiet();
      this.set({ state: 'ended' });
      // Janus closes once the last words are saved; do not wait for ever.
      setTimeout(() => this.finish(null), 8000);
      return;
    }
    this.finish(null);
  };

  /** Lets go of the microphone and the speaker. */
  private quiet(): void {
    clearTimeout(this.holding);
    clearTimeout(this.cutTimer);
    window.removeEventListener('offline', this.offline);
    window.removeEventListener('online', this.reached);
    navigator.mediaDevices?.removeEventListener?.('devicechange', this.devices);
    for (const t of this.stream?.getTracks() ?? []) t.stop();
    void this.wake?.release().catch(() => undefined);
    this.wake = null;
    if (this.context && this.context.state !== 'closed') void this.context.close().catch(() => undefined);
    document.removeEventListener('visibilitychange', this.visible);
    window.removeEventListener('pagehide', this.hangUp);
  }

  private release(): void {
    this.quiet();
    this.socket?.close();
  }

  private finish(problem: VoiceProblem | null): void {
    if (this.over) return;
    this.over = true;
    this.release();
    this.set({ state: 'ended', problem, level: 0, paused: false, cut: false });
    this.options.onEvent({ type: 'ended', removed: this.removed, conversationId: this.conversationId });
  }
}
