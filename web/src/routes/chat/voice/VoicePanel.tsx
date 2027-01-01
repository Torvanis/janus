/**
 * Voice calls in Chat: the button in the composer, and the panel that takes
 * the composer's place while a call runs.
 */
import { useEffect, useRef, useState, useSyncExternalStore, type CSSProperties, type ReactNode } from 'react';
import { PLAN_VOICE } from '../ChatSettings';
import type { ChatCatalog } from '../ModelPicker';
import type { SpokenMark, VoiceCall, VoiceState } from './call';
import './voice.css';

const STATE_LABELS: Record<VoiceState, string> = {
  starting: 'Connecting…',
  listening: 'Listening',
  thinking: 'Thinking',
  speaking: 'Speaking',
  ended: 'Ending…',
};

/** 75 → "1:15", 3675 → "1:01:15". */
export function clock(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds));
  const two = (n: number) => String(n).padStart(2, '0');
  const h = Math.floor(s / 3600);
  const m = Math.floor(s / 60) % 60;
  return h > 0 ? `${h}:${two(m)}:${two(s % 60)}` : `${m}:${two(s % 60)}`;
}

function Glyph({ d, size = 18 }: { d: string; size?: number }): ReactNode {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      aria-hidden="true"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.9"
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      <path d={d} />
    </svg>
  );
}

const WAVES = 'M4 10v4M8 6.5v11M12 3.5v17M16 6.5v11M20 10v4';
const MICROPHONE = 'M12 3a3 3 0 0 0-3 3v5a3 3 0 0 0 6 0V6a3 3 0 0 0-3-3zM5.5 11a6.5 6.5 0 0 0 13 0M12 17.5V21';
const MICROPHONE_OFF = `${MICROPHONE}M4 4l16 16`;
const HANG_UP =
  'M3.5 14.5c0-5.5 17-5.5 17 0v1.2c0 .8-.7 1.3-1.4 1.2l-3-.6a1.2 1.2 0 0 1-1-1.2v-1.8a10 10 0 0 0-6.2 0v1.8c0 .6-.4 1.1-1 1.2l-3 .6c-.7.1-1.4-.4-1.4-1.2z';

/** The composer's voice button: one icon, left of Send. */
export function VoiceButton({ onStart, disabled }: { onStart: () => void; disabled: boolean }): ReactNode {
  return (
    <button
      type="button"
      className="chat-voice-button"
      aria-label="Talk"
      title={disabled ? 'Wait for the reply to finish, then talk' : 'Talk instead of typing'}
      disabled={disabled}
      onClick={onStart}
    >
      <Glyph d={WAVES} size={19} />
    </button>
  );
}

export function VoicePanel({ call, onClose, onRetry }: { call: VoiceCall; onClose: () => void; onRetry: () => void }): ReactNode {
  const v = useSyncExternalStore(call.subscribe, call.getSnapshot);
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 500);
    return () => clearInterval(t);
  }, []);
  const muteRef = useRef<HTMLButtonElement>(null);
  const closeRef = useRef<HTMLButtonElement>(null);
  const problem = v.problem;
  // The button that began the call is gone: keep the keyboard in the call.
  useEffect(() => {
    (problem ? closeRef : muteRef).current?.focus();
  }, [problem]);

  if (problem) {
    return (
      <section className="chat-voice chat-voice-problem" aria-label="Voice call">
        <div role="alert">
          <h2 className="chat-voice-title">{problem.title}</h2>
          <p className="chat-voice-detail">{problem.detail}</p>
        </div>
        <div className="chat-voice-actions">
          {problem.retry ? (
            <button type="button" className="btn btn-sm" onClick={onRetry}>
              Try again
            </button>
          ) : null}
          <button type="button" className="btn btn-sm" ref={closeRef} onClick={onClose}>
            Back to typing
          </button>
        </div>
      </section>
    );
  }

  const live = v.since > 0 && v.state !== 'ended';
  const cut = v.cut && live;
  const label = cut
    ? 'Connection lost, trying again'
    : v.paused && live
      ? 'Paused'
      : v.muted && v.state === 'listening'
        ? 'Microphone off'
        : STATE_LABELS[v.state];
  const lines = v.captions.slice(-2);
  return (
    <section className="chat-voice" aria-label="Voice call" data-state={v.paused ? 'paused' : v.state} data-muted={v.muted}>
      {/* What a screen reader says. It stays short: the call is spoken. */}
      <p className="sr-only" role="status">
        {!live || cut
          ? label
          : v.paused
            ? 'The call is paused.'
            : v.muted
              ? 'Your microphone is off.'
              : 'The call is on. You can talk.'}
      </p>
      <div className="chat-voice-head">
        <span className="chat-voice-orb" aria-hidden="true" style={{ '--level': v.level.toFixed(2) } as CSSProperties}>
          <span />
          <span />
          <span />
          <span />
        </span>
        <span className="chat-voice-state">{label}</span>
        {live ? (
          <span className="chat-voice-time" role="timer" aria-label={`${clock((now - v.since) / 1000)} so far`}>
            {clock((now - v.since) / 1000)}
          </span>
        ) : null}
        {v.chatgptPlan ? (
          <span className="chat-voice-time" title={PLAN_VOICE}>
            Your ChatGPT plan · Experimental
          </span>
        ) : null}
      </div>
      <div className="chat-voice-captions" aria-label="Captions">
        {lines.map((c) => (
          <p key={c.turn} className={`chat-voice-line chat-voice-line-${c.who}`}>
            <span className="chat-voice-who">{c.who === 'you' ? 'You' : 'Voice'}</span>
            <span className="chat-voice-words">
              <span>{c.text.trim()}</span>
            </span>
          </p>
        ))}
        {lines.length === 0 ? (
          <p className="chat-voice-hint">{live ? 'Say something. You can interrupt at any time.' : 'Getting ready to listen.'}</p>
        ) : null}
      </div>
      {v.notice ? (
        <p className="chat-voice-notice" role="status">
          {v.notice}
        </p>
      ) : null}
      <div className="chat-voice-actions">
        {v.paused && live ? (
          <button type="button" className="btn btn-sm" onClick={() => void call.resume()}>
            Continue
          </button>
        ) : null}
        <button
          type="button"
          ref={muteRef}
          className="chat-voice-round"
          aria-pressed={v.muted}
          aria-label={v.muted ? 'Turn microphone on' : 'Turn microphone off'}
          title={v.muted ? 'Turn microphone on' : 'Turn microphone off'}
          onClick={() => call.mute(!v.muted)}
        >
          <Glyph d={v.muted ? MICROPHONE_OFF : MICROPHONE} size={20} />
        </button>
        <button
          type="button"
          className="chat-voice-round chat-voice-end"
          aria-label="End call"
          title="End call"
          disabled={v.state === 'ended'}
          onClick={call.hangUp}
        >
          <Glyph d={HANG_UP} size={22} />
        </button>
      </div>
    </section>
  );
}

/** Who pays during a call: the voice and the answers can be on different plans. */
export function CallBilling({
  call,
  voicePlan,
  answers,
  team,
}: {
  call: VoiceCall;
  /** The plan of the voice, '' when the team pays for it. */
  voicePlan: string;
  answers: string;
  team: string;
}): ReactNode {
  const { chatgptPlan } = useSyncExternalStore(call.subscribe, call.getSnapshot);
  const voice = voicePlan || (chatgptPlan ? 'your ChatGPT plan' : team);
  if (voice === answers)
    return (
      <>
        Billed to <strong>{voice}</strong>
      </>
    );
  return (
    <>
      Voice billed to <strong>{voice}</strong>, answers to <strong>{answers}</strong>
    </>
  );
}

/** What a message of a voice call shows below its text. */
export function SpokenNote({ spoken, localOnly }: { spoken?: SpokenMark; localOnly: boolean }): ReactNode {
  if (!spoken) return null;
  const { call, heard, interrupted } = spoken;
  return (
    <>
      {heard ? (
        <details className="chat-reasoning chat-heard">
          <summary>What you heard</summary>
          <div className="chat-reasoning-body">{heard}</div>
        </details>
      ) : null}
      {interrupted ? <div className="chat-stopped">You interrupted here</div> : null}
      {call ? (
        <p className="chat-call-end">
          <Glyph d={HANG_UP} size={14} /> Voice call · {clock(call.seconds)}
          {!localOnly && call.cost_usd ? ` · $${call.cost_usd < 0.01 ? call.cost_usd.toFixed(5) : call.cost_usd.toFixed(4)}` : ''}
        </p>
      ) : null}
    </>
  );
}

/** Whether the composer offers a call. */
export function voiceOffered(catalog: ChatCatalog | undefined): boolean {
  return catalog?.voice?.available === true;
}
