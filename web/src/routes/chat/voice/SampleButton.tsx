/**
 * Plays a sample of a voice; pressed again, it stops. It stands next to the
 * field that chooses the voice.
 */
import { useEffect, useId, useSyncExternalStore, type ReactNode } from 'react';
import { Icon } from '../../../components/IconButton';
import { sampleKey, samples } from './sample';
import './sample.css';

export function SampleButton({
  model,
  voice,
  label,
  disabled = false,
  children,
}: {
  model: string;
  voice: string;
  /** The voice's name. */
  label: string;
  disabled?: boolean;
  /** The field. */
  children: ReactNode;
}): ReactNode {
  const key = sampleKey(model, voice);
  const now = useSyncExternalStore(samples.subscribe, samples.getSnapshot);
  const state = now.key === key ? now.state : 'idle';
  const errorId = useId();
  useEffect(() => samples.open(), []);
  // Another choice, or none: what is heard is no longer what is chosen.
  useEffect(() => samples.stopSample, [key, disabled]);

  const busy = state === 'loading' || state === 'playing';
  const name = busy ? `Stop the sample of ${label}` : `Play a sample of ${label}`;
  return (
    <div className="voice-sample">
      <div className="voice-sample-row">
        <div className="voice-sample-field">{children}</div>
        <button
          type="button"
          className="icon-btn voice-sample-button"
          data-state={state}
          aria-label={name}
          aria-busy={state === 'loading'}
          aria-describedby={state === 'error' ? errorId : undefined}
          data-tooltip={name}
          disabled={disabled || !model || !voice}
          onClick={() => (busy ? samples.stop() : void samples.play(model, voice))}
        >
          <Icon name={busy ? 'stop' : 'play'} size={18} />
        </button>
      </div>
      <span className="sr-only" role="status">
        {state === 'loading' ? 'Getting the sample' : ''}
      </span>
      {state === 'error' ? (
        <p className="voice-sample-error" id={errorId} role="alert">
          {now.error}
        </p>
      ) : null}
    </div>
  );
}
