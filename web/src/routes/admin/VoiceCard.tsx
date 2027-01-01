/**
 * The administrator's limits on real-time voice calls (Settings → General).
 */
import { useEffect, useState } from 'react';
import type { ReactNode } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import { api } from '../../lib/api';
import { AsyncSection, Field, useToast } from '../../components/ui';

export interface VoiceSetting {
  max_minutes: number;
  idle_minutes: number;
  per_caller: number;
  per_replica: number;
  web_search: boolean;
  mcp: boolean;
  /** Calls on people's own ChatGPT plans (experimental). */
  chatgpt_plan?: boolean;
}

export interface AdminVoiceDocument {
  setting: VoiceSetting;
  defaults: VoiceSetting;
  updated_at?: string;
  /** Calls in progress on every replica. */
  running: number;
  /** Voice models that are turned on. */
  models: number;
  /** Whether this build can make calls on ChatGPT plans. */
  chatgpt_plan_supported?: boolean;
}

type LimitKey = 'max_minutes' | 'idle_minutes' | 'per_caller' | 'per_replica';

const LIMITS: { key: LimitKey; label: string; hint: (v: number) => string; max: number }[] = [
  {
    key: 'max_minutes',
    label: 'Longest call (minutes)',
    hint: (v) => `Default ${v}. The provider’s own limit applies too.`,
    max: 1440,
  },
  { key: 'idle_minutes', label: 'End a silent call after (minutes)', hint: (v) => `Default ${v}.`, max: 1440 },
  {
    key: 'per_caller',
    label: 'Calls at once per person',
    hint: (v) => `Default ${v}. Counts all replicas; also applies to each service token.`,
    max: 1000,
  },
  { key: 'per_replica', label: 'Calls at once per gateway replica', hint: (v) => `Default ${v}.`, max: 10000 },
];

export function VoiceCard(): ReactNode {
  const queryClient = useQueryClient();
  const toast = useToast();
  const query = useQuery({ queryKey: ['admin', 'voice'], queryFn: () => api.get<AdminVoiceDocument>('/api/v1/admin/voice') });
  const [limits, setLimits] = useState<Record<LimitKey, string> | null>(null);
  const [tools, setTools] = useState<Pick<VoiceSetting, 'web_search' | 'mcp' | 'chatgpt_plan'> | null>(null);
  const load = (s: VoiceSetting) => {
    setLimits({
      max_minutes: String(s.max_minutes),
      idle_minutes: String(s.idle_minutes),
      per_caller: String(s.per_caller),
      per_replica: String(s.per_replica),
    });
    setTools({ web_search: s.web_search, mcp: s.mcp, chatgpt_plan: s.chatgpt_plan ?? false });
  };
  useEffect(() => {
    if (query.data && limits === null) load(query.data.setting);
  }, [query.data, limits]);
  const save = useMutation({
    mutationFn: () =>
      api.put<AdminVoiceDocument>('/api/v1/admin/voice', {
        ...tools,
        ...Object.fromEntries(LIMITS.map(({ key }) => [key, Number(limits?.[key])])),
      }),
    onSuccess: (doc) => {
      queryClient.setQueryData(['admin', 'voice'], doc);
      load(doc.setting);
      toast('Voice call settings saved.');
    },
    onError: (error: Error) => toast(error.message, 'danger'),
  });
  return (
    <section className="card" id="voice-calls" aria-labelledby="voice-calls-heading">
      <AsyncSection query={query}>
        {(doc) => (
          <div className="stack">
            <div>
              <h2 id="voice-calls-heading" className="card-title" style={{ margin: 0 }}>
                Voice calls
              </h2>
              <p className="small secondary" style={{ margin: 'var(--janus-space-1) 0 0' }}>
                Live conversations with a voice model, for programs that use an API token. Audio passes through Janus and is never
                stored.{' '}
                {doc.models === 0 ? (
                  <>
                    Voice is off: no voice model is turned on. Turn one on under <Link to="/admin/models">Models</Link>.
                  </>
                ) : null}{' '}
                <Link to="/docs/guides/voice">How voice calls work</Link>
              </p>
            </div>
            <div className="grid grid-halves">
              {LIMITS.map(({ key, label, hint, max }) => (
                <Field key={key} label={label} hint={hint(doc.defaults[key])}>
                  <input
                    className="input"
                    type="number"
                    min={1}
                    max={max}
                    aria-label={label}
                    value={limits?.[key] ?? ''}
                    onChange={(e) => limits && setLimits({ ...limits, [key]: e.target.value })}
                  />
                </Field>
              ))}
              <label className="row">
                <input
                  type="checkbox"
                  checked={tools?.web_search ?? false}
                  onChange={(e) => tools && setTools({ ...tools, web_search: e.target.checked })}
                  aria-label="Let the provider search the web"
                />
                Let the provider search the web
              </label>
              <label className="row">
                <input
                  type="checkbox"
                  checked={tools?.mcp ?? false}
                  onChange={(e) => tools && setTools({ ...tools, mcp: e.target.checked })}
                  aria-label="Let the provider call MCP servers directly"
                />
                Let the provider call MCP servers directly
              </label>
            </div>
            <p className="small muted" style={{ margin: 0 }}>
              These two tools run at the provider, so Janus does not see what they send or fetch.
            </p>
            {doc.chatgpt_plan_supported ? (
              <div className="stack" style={{ gap: 'var(--janus-space-1)' }}>
                <label className="row">
                  <input
                    type="checkbox"
                    checked={tools?.chatgpt_plan ?? false}
                    onChange={(e) => tools && setTools({ ...tools, chatgpt_plan: e.target.checked })}
                    aria-label="Let people talk on their own ChatGPT plan"
                    aria-describedby="voice-chatgpt-plan-note"
                  />
                  Let people talk on their own ChatGPT plan <span className="badge badge-warning">Experimental</span>
                </label>
                <p id="voice-chatgpt-plan-note" className="small muted" style={{ margin: 0 }}>
                  OpenAI does not document this connection and its terms do not cover it, so it can stop working at any time and
                  may put people’s ChatGPT accounts at risk.{' '}
                  <Link to="/docs/guides/voice#your-own-chatgpt-plan-experimental">Read this first</Link>
                </p>
              </div>
            ) : null}
            <div className="row">
              <button
                type="button"
                className="btn btn-primary"
                disabled={save.isPending || !limits}
                onClick={() => save.mutate()}
              >
                Save
              </button>
              <span className="small muted">
                {doc.running} {doc.running === 1 ? 'call' : 'calls'} in progress
              </span>
            </div>
          </div>
        )}
      </AsyncSection>
    </section>
  );
}
