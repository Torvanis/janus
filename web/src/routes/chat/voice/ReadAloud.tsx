/**
 * Read aloud: the speaker button under a finished reply. Pressed again, it
 * stops. The player is the one samples use (sample.ts), so one thing is heard
 * at a time, and a voice call silences it.
 */
import { useEffect, useId, useSyncExternalStore, type ReactNode } from 'react';
import { Icon } from '../../../components/IconButton';
import type { ChatMessage } from '../ChatPage';
import { replyKey, samples } from './sample';
import './sample.css';

/** A finished reply with words of its own, which nobody has heard yet. */
export function canBeRead(m: ChatMessage): boolean {
  const onlyPicture =
    !!m.attachments?.some((a) => a.kind === 'image') &&
    !m.activity?.some((x) => x.type === 'create_image' || x.type === 'edit_image');
  return (
    m.role === 'assistant' &&
    (m.status === 'complete' || m.status === 'stopped') &&
    m.content.trim() !== '' &&
    !onlyPicture &&
    !m.spoken?.voice &&
    !m.spoken?.heard
  );
}

const SPEAKER = 'M4 9.5v5h3.5L12 18.5v-13L7.5 9.5zM15.5 9a4.2 4.2 0 0 1 0 6M18 6.5a7.8 7.8 0 0 1 0 11';

export function ReadAloudButton({
  conversation,
  message,
  ahead = 1,
}: {
  conversation: string;
  message: string;
  /** How many parts to ask for at once (catalog `read_aloud`). */
  ahead?: number;
}): ReactNode {
  const now = useSyncExternalStore(samples.subscribe, samples.getSnapshot);
  const state = now.key === replyKey(message) ? now.state : 'idle';
  const errorId = useId();
  // The reply is gone from the page: another chat, a deleted one, another version.
  useEffect(() => () => samples.stopReply(message), [message]);

  const busy = state === 'loading' || state === 'playing';
  const name = busy ? 'Stop reading aloud' : 'Read aloud';
  return (
    <>
      <button
        type="button"
        className="chat-act chat-read"
        data-state={state}
        aria-label={name}
        aria-busy={state === 'loading'}
        aria-describedby={state === 'error' ? errorId : undefined}
        title={state === 'loading' ? 'Getting ready. Press to stop' : name}
        onClick={() => (busy ? samples.stop() : void samples.read(conversation, message, ahead))}
      >
        {busy ? (
          <Icon name="stop" size={15} />
        ) : (
          <svg
            width="15"
            height="15"
            viewBox="0 0 24 24"
            aria-hidden="true"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.8"
            strokeLinecap="round"
            strokeLinejoin="round"
          >
            <path d={SPEAKER} />
          </svg>
        )}
      </button>
      <span className="sr-only" role="status">
        {state === 'loading' ? 'Getting ready to read aloud' : ''}
      </span>
      {state === 'error' ? (
        <p className="chat-read-error" id={errorId} role="alert">
          {now.error}
        </p>
      ) : null}
    </>
  );
}
