/**
 * Voices an administrator puts together from two models: one writes down what
 * a person says, the person's own chat model answers, and another model reads
 * the answer aloud. Part of the voice card in Administration → Chat.
 */
import { type ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { api } from '../../lib/api';
import { Field } from '../../components/ui';
import { SampleButton } from '../chat/voice/SampleButton';

export interface VoiceSteps {
  id: string;
  name: string;
  /** The speech-to-text and the text-to-speech model. */
  listen: string;
  speak: string;
  voice: string;
  /** Read-only: the voices people can choose from. */
  voices?: string[];
  /** '' goes by the model; on or off says how it takes speech. */
  live: '' | 'on' | 'off';
}

export interface SpeechModel {
  name: string;
  live: boolean;
}

export const stepsRef = (v: { id: string }): string => `steps:${v.id}`;

/** An id until Janus has saved it; crypto.randomUUID needs https. */
const newId = (): string => `v${Date.now().toString(36)}${Math.floor(Math.random() * 1e6).toString(36)}`;

function options(models: SpeechModel[], chosen: string): ReactNode {
  return (
    <>
      <option value="">Choose…</option>
      {models.map((m) => (
        <option key={m.name} value={m.name}>
          {m.name}
        </option>
      ))}
      {chosen && !models.some((m) => m.name === chosen) ? <option value={chosen}>{chosen} (turned off)</option> : null}
    </>
  );
}

function VoiceStepsRow({
  value,
  listen,
  speak,
  disabled,
  onChange,
  onRemove,
}: {
  value: VoiceSteps;
  listen: SpeechModel[];
  speak: SpeechModel[];
  disabled: boolean;
  onChange: (v: VoiceSteps) => void;
  onRemove: () => void;
}): ReactNode {
  const names = useQuery({
    queryKey: ['admin', 'chat', 'voice-names', value.speak],
    queryFn: () => api.get<{ voices: string[] }>(`/api/v1/admin/chat/voice-names?model=${encodeURIComponent(value.speak)}`),
    enabled: value.speak !== '',
    staleTime: 60_000,
  });
  const voices = names.data?.voices ?? value.voices ?? [];
  const live = value.live === 'on' || (value.live === '' && listen.some((m) => m.name === value.listen && m.live));
  const title = value.name.trim() || 'New voice';
  const set = (change: Partial<VoiceSteps>): void => onChange({ ...value, ...change });
  return (
    <fieldset className="voice-steps" disabled={disabled} aria-label={title}>
      <Field label="Name" hint="What people see in their list of voices.">
        <input className="input" value={value.name} maxLength={60} onChange={(e) => set({ name: e.target.value })} />
      </Field>
      <div>
        <Field
          label="Speech to text"
          hint={
            !value.listen
              ? 'Writes down what people say.'
              : live
                ? 'Words appear while people speak.'
                : 'Words appear after each pause.'
          }
        >
          <select className="select" value={value.listen} onChange={(e) => set({ listen: e.target.value, live: '' })}>
            {options(listen, value.listen)}
          </select>
        </Field>
        {value.listen ? (
          <label className="row small voice-steps-live">
            <input type="checkbox" checked={live} onChange={(e) => set({ live: e.target.checked ? 'on' : 'off' })} />
            This model can listen live
          </label>
        ) : null}
      </div>
      <Field label="Text to speech" hint="Reads the answers aloud.">
        <select className="select" value={value.speak} onChange={(e) => set({ speak: e.target.value, voice: '' })}>
          {options(speak, value.speak)}
        </select>
      </Field>
      <div className="field">
        <label className="field-label" htmlFor={`voice-${value.id}`}>
          Voice
        </label>
        <SampleButton
          model={value.speak ? `speak:${value.speak}` : ''}
          voice={value.voice || voices[0] || ''}
          label={value.voice || voices[0] || 'this voice'}
          disabled={disabled}
        >
          {voices.length > 0 ? (
            <select
              id={`voice-${value.id}`}
              className="select"
              value={value.voice}
              onChange={(e) => set({ voice: e.target.value })}
            >
              <option value="">First one ({voices[0]})</option>
              {voices.map((v) => (
                <option key={v} value={v}>
                  {v}
                </option>
              ))}
              {value.voice && !voices.includes(value.voice) ? <option value={value.voice}>{value.voice}</option> : null}
            </select>
          ) : (
            <input
              id={`voice-${value.id}`}
              className="input"
              value={value.voice}
              placeholder="The model’s own"
              onChange={(e) => set({ voice: e.target.value })}
            />
          )}
        </SampleButton>
        <span className="field-hint">
          {voices.length > 0 || !value.speak
            ? 'Used until a person picks another one.'
            : 'This model does not list its voices. Type a name it knows, or leave it empty.'}
        </span>
      </div>
      <div className="voice-steps-end">
        <button type="button" className="btn btn-sm" aria-label={`Remove ${title}`} onClick={onRemove}>
          Remove
        </button>
      </div>
    </fieldset>
  );
}

export function VoiceStepsList({
  value,
  listen,
  speak,
  disabled,
  onChange,
}: {
  value: VoiceSteps[];
  listen: SpeechModel[];
  speak: SpeechModel[];
  disabled: boolean;
  onChange: (v: VoiceSteps[]) => void;
}): ReactNode {
  const possible = listen.length > 0 && speak.length > 0;
  return (
    <div className="stack" role="group" aria-labelledby="voice-steps-title">
      <div>
        <h3 id="voice-steps-title" className="voice-steps-title">
          Voices from your own speech models
        </h3>
        <p className="small secondary voice-steps-about">
          Put a voice together from a speech-to-text and a text-to-speech model, on your own servers or at a provider. The chat
          model the person picked gives the answers. Everything is checked before it is spoken, so this also works where a
          security policy refuses live voices. Everyone who may use Chat can use these voices: nobody needs access to the two
          models. Each request is billed and logged as usual; the call itself costs nothing.
        </p>
      </div>
      {value.map((v) => (
        <VoiceStepsRow
          key={v.id}
          value={v}
          listen={listen}
          speak={speak}
          disabled={disabled}
          onChange={(next) => onChange(value.map((o) => (o.id === v.id ? next : o)))}
          onRemove={() => onChange(value.filter((o) => o.id !== v.id))}
        />
      ))}
      {possible || value.length > 0 ? (
        <div>
          <button
            type="button"
            className="btn btn-sm"
            disabled={disabled || !possible}
            onClick={() =>
              onChange([
                ...value,
                {
                  id: newId(),
                  name: '',
                  listen: listen.length === 1 ? listen[0]!.name : '',
                  speak: speak.length === 1 ? speak[0]!.name : '',
                  voice: '',
                  live: '',
                },
              ])
            }
          >
            Add a voice
          </button>
        </div>
      ) : (
        <p className="small muted" style={{ margin: 0 }}>
          To add one, enable a speech-to-text model and a text-to-speech model under Models first.
        </p>
      )}
    </div>
  );
}
