/**
 * Administration → Chat. Instance-wide Janus Chat settings:
 *
 * - General: on/off, default model, organization instructions, starter
 *   suggestions, and what people can use (temporary chats, attachments,
 *   deep research, compare, their own instructions and thinking choice,
 *   share links, export, personal plans) — each can be turned off for
 *   everyone, which wins over a person's own setting.
 * - Tools: the chat tools, each can be turned off for everyone.
 * - Web pages: which pages models may make Janus read (JANUS_WEB_*
 *   variables set at startup win and show locked).
 * - Models: what the picker shows — hide, category, order, recommended —
 *   for every model granted to anyone; chat names/descriptions live on
 *   grants (Administration → Grants) and are shown here read-only.
 * - Access (Business): everyone, or only chosen groups, teams and people.
 *
 * Admins can configure Chat but never read anyone's chats.
 */
import { useMemo, useState, type ReactNode } from 'react';
import { Link, useNavigate, useParams } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import { api } from '../../lib/api';
import { AsyncSection, Badge, Field } from '../../components/ui';
import { RetainedPanel } from '../../components/RouteTopNav';
import { LookupInput } from '../../components/LookupInput';
import { groupLookup, teamLookup, userLookup } from '../../lib/lookups';
import { publicModelName, type Grant, type ManagedModel, type Model } from '../../lib/types';
import { formatDateTime } from '../../lib/format';
import { useUnsavedGuard, useUnsavedLinkGuard } from '../../lib/hooks';
import { useSession } from '../../app/session';
import { SampleButton } from '../chat/voice/SampleButton';
import { ChatFeatureGaps } from './ChatFeatureGaps';
import { ToolsTab } from './ChatToolsTab';
import { useDirtyTabs, useEdits, useReportDirty, useSaveChat } from './chatEdits';
import { stepsRef, VoiceStepsList, type SpeechModel, type VoiceSteps } from './VoiceSteps';
import './voice-steps.css';
import './chat-gaps.css';
import { WebPagesTab } from './WebPagePolicyCard';

export interface ChatModelSetting {
  hidden?: boolean;
  category?: string;
  order?: number;
  recommended?: boolean;
}

export interface WebPagePolicy {
  default: boolean;
  allow_private: boolean;
  allow_networks: string[];
  deny_networks: string[];
  allow_domains: string[];
  deny_domains: string[];
  ports: string[];
  https_only: boolean;
  proxy: string;
  tls_trust: 'system' | 'custom' | 'custom-only';
}

/** The editable web page rules (Admin → Chat → Web pages). */
export interface ChatWebPages {
  allow_private: boolean;
  allow_networks: string[];
  deny_networks: string[];
  allow_domains: string[];
  deny_domains: string[];
  ports: string[];
  https_only: boolean;
  /** '' (system), custom or custom-only. */
  tls_trust: string;
}

export interface ChatAdminDoc {
  enabled: boolean;
  access: { mode: 'everyone' | 'restricted'; groups: string[]; teams: string[]; users: string[]; message: string };
  default_model: string;
  temporary_ttl_hours: number;
  shares_enabled: boolean;
  export_enabled: boolean;
  personal_plans: boolean;
  /** Features people can use; an administrator can turn each off for everyone. */
  temporary_enabled?: boolean;
  attachments_enabled?: boolean;
  research_enabled?: boolean;
  compare_enabled?: boolean;
  instructions_enabled?: boolean;
  effort_enabled?: boolean;
  voice_enabled?: boolean;
  /** Models may use their provider's own web search (default true). */
  provider_search?: boolean;
  /** Voice models people may talk to (empty = every one they are granted). */
  voice_models?: string[];
  /** Who answers people who chose nothing ('' = the first available). */
  voice_model?: string;
  voice_name?: string;
  /** Read-only: the enabled voice models and the voices of each kind. */
  voice_choices?: {
    models: { name: string; label: string; kind: string }[];
    voices: Record<string, { id: string; label: string }[]>;
    /** What a voice can be put together from. */
    listen?: SpeechModel[];
    speak?: SpeechModel[];
  };
  /** Voices put together from two speech models. */
  voice_steps?: VoiceSteps[];
  org_instructions: string;
  starter_prompts: string[];
  /** Tools turned off for everyone (tools are on by default). */
  tools_off?: string[];
  /** The model create_image uses by default ('' = the first one granted). */
  image_model?: string;
  video_model?: string;
  music_model?: string;
  /** Turn attached sound into text / describe attached videos for models
   * that cannot take them ('' = the first one a person may use). */
  transcribe_model?: string;
  describe_model?: string;
  /** How chats get titles: the chat's own model (default), naming_model for
   * every chat, or off. '' follows JANUS_CHAT_AUTO_TITLE. */
  naming?: '' | 'same_model' | 'model' | 'off';
  naming_model?: string;
  /** Janus-run web search for models whose provider has none. */
  search?: ChatSearchSettings;
  /** Read-only: which search services have a stored key. */
  search_keys_set?: Record<string, boolean>;
  /** The web page rules in use now (web_pages with the JANUS_WEB_* variables winning). Read-only. */
  web_page_policy?: WebPagePolicy;
  /** Saved web page rules. */
  web_pages?: ChatWebPages;
  /** Per web_pages field, the JANUS_WEB_* variable that wins over it. Read-only. */
  web_page_locks?: Record<string, string>;
  /** The saved web proxy without its password. Read-only. */
  web_page_proxy?: string;
  /** Write-only: a new web proxy URL, or clear it. */
  web_proxy?: string;
  web_proxy_clear?: boolean;
  /** Write-only: a new key for search.provider, or clear it. */
  search_key?: string;
  search_key_clear?: boolean;
  models: Record<string, ChatModelSetting>;
  updated_at?: string;
  access_licensed: boolean;
}

export interface ChatSearchSettings {
  enabled: boolean;
  provider: '' | 'searxng' | 'brave' | 'exa' | 'tavily';
  url: string;
  max_results: number;
  /** SearXNG address installed with this deployment (Helm), read-only. */
  deployed?: string;
}

export const CHAT_ADMIN_KEY = ['admin', 'chat'] as const;
export const CHAT_ADMIN_URL = '/api/v1/admin/chat';

export const CATEGORY_LABELS: Record<string, string> = {
  general: 'General',
  fast: 'Fast',
  reasoning: 'Reasoning',
  coding: 'Coding',
  vision: 'Vision',
  local: 'Local & private',
  creative: 'Creative',
};

const TABS = ['general', 'models', 'tools', 'web', 'access'] as const;
type Tab = (typeof TABS)[number];
const TAB_LABELS: Record<Tab, string> = {
  general: 'General',
  models: 'Models',
  tools: 'Tools',
  web: 'Web pages',
  access: 'Who can use Chat',
};

export function ChatAdminPage(): ReactNode {
  const params = useParams<{ tab?: string }>();
  const navigate = useNavigate();
  const tab: Tab = (TABS as readonly string[]).includes(params.tab ?? '') ? (params.tab as Tab) : 'general';
  const doc = useQuery({ queryKey: CHAT_ADMIN_KEY, queryFn: () => api.get<ChatAdminDoc>(CHAT_ADMIN_URL) });
  const [dirty, report] = useDirtyTabs();
  useUnsavedGuard(dirty);
  useUnsavedLinkGuard(dirty, 'The Chat settings have unsaved changes. Leave and discard them?', '/admin/chat');
  return (
    <div className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Chat</h1>
          <p className="page-subtitle">
            How Janus Chat works for everyone on this instance. Administrators configure Chat but can never read anyone's chats.
          </p>
        </div>
      </header>
      <div className="segmented" role="tablist" aria-label="Chat settings" style={{ marginBottom: 'var(--janus-space-4)' }}>
        {TABS.map((item) => (
          <button
            key={item}
            type="button"
            role="tab"
            aria-selected={tab === item}
            aria-pressed={tab === item}
            onClick={() => navigate(item === 'general' ? '/admin/chat' : `/admin/chat/${item}`)}
          >
            {TAB_LABELS[item]}
          </button>
        ))}
      </div>
      <AsyncSection query={doc}>
        {(d) => (
          <>
            {/* A tab that was opened stays, with what was typed there. */}
            <RetainedPanel active={tab === 'general'}>
              <div className="stack" style={{ gap: 'var(--janus-space-5)' }}>
                <ChatFeatureGaps />
                <GeneralTab doc={d} onDirty={report('general')} />
              </div>
            </RetainedPanel>
            <RetainedPanel active={tab === 'models'}>
              <ModelsTab doc={d} onDirty={report('models')} />
            </RetainedPanel>
            <RetainedPanel active={tab === 'tools'}>
              <ToolsTab doc={d} onDirty={report('tools')} />
            </RetainedPanel>
            <RetainedPanel active={tab === 'web'}>
              <WebPagesTab doc={d} onDirty={report('web')} />
            </RetainedPanel>
            <RetainedPanel active={tab === 'access'}>
              <AccessTab doc={d} onDirty={report('access')} />
            </RetainedPanel>
          </>
        )}
      </AsyncSection>
    </div>
  );
}

/** What every tab gets. */
export interface ChatTabProps {
  doc: ChatAdminDoc;
  /** Called when the tab begins or ceases to have unsaved changes. */
  onDirty: (dirty: boolean) => void;
}

/** Every model granted to anyone: what the default and curation lists offer. */
export function useChatModelNames() {
  const models = useQuery({
    queryKey: ['admin', 'models', 'for-grant-names'],
    queryFn: () => api.get<{ models: Model[] }>('/api/v1/admin/models'),
    staleTime: 60_000,
  });
  const managed = useQuery({
    queryKey: ['admin', 'managed-models', 'for-grants'],
    queryFn: () => api.get<{ managed_models: ManagedModel[] }>('/api/v1/admin/managed-models'),
  });
  const grants = useQuery({
    queryKey: ['admin', 'grants'],
    queryFn: () => api.get<{ grants: Grant[] }>('/api/v1/admin/grants'),
  });
  const rows = useMemo(() => {
    const granted = new Set((grants.data?.grants ?? []).map((g) => g.model_id));
    const labels = new Map<string, Grant[]>();
    for (const g of grants.data?.grants ?? []) {
      if (!g.chat_name && !g.chat_description) continue;
      labels.set(g.model_id, [...(labels.get(g.model_id) ?? []), g]);
    }
    const out: {
      id: string;
      name: string;
      kind: 'model' | 'managed';
      upstream?: string;
      chat: boolean;
      /** video / music: models create_video / create_music can use;
       * stt: speech-to-text (transcribes attached sound). */
      media?: 'video' | 'music' | 'stt';
      labels: Grant[];
    }[] = [];
    for (const m of models.data?.models ?? []) {
      if (!granted.has(m.id) || m.classifier_role || m.status !== 'enabled') continue;
      const mods = m.modalities ?? [];
      out.push({
        id: m.id,
        name: publicModelName(m),
        kind: 'model',
        upstream: m.upstream_name,
        chat: mods.includes('chat'),
        media: mods.includes('video')
          ? 'video'
          : mods.includes('stt') && !/realtime|live|diarize/i.test(m.name)
            ? 'stt'
            : /^(.*\/)?lyria/i.test(m.name) && !/realtime/i.test(m.name)
              ? 'music'
              : undefined,
        labels: labels.get(m.id) ?? [],
      });
    }
    for (const mm of managed.data?.managed_models ?? []) {
      if (!granted.has(mm.id)) continue;
      out.push({ id: mm.id, name: mm.name, kind: 'managed', chat: true, labels: labels.get(mm.id) ?? [] });
    }
    return out.sort((a, b) => a.name.localeCompare(b.name));
  }, [models.data, managed.data, grants.data]);
  return {
    rows,
    loading: models.isLoading || grants.isLoading || managed.isLoading,
    known: !!models.data && !!managed.data && !!grants.data,
  };
}

/** The option of a stored choice that is not among the others: off, granted to nobody, or gone.
 * Without it the list would show its first option, as if nothing had been chosen. */
export function StoredOption({
  value,
  names,
  known = true,
}: {
  value: string | undefined;
  names: string[];
  /** The names are not there yet. */
  known?: boolean;
}): ReactNode {
  if (!value || names.includes(value)) return null;
  return (
    <option value={value}>
      {value}
      {known ? ' (not available now)' : ''}
    </option>
  );
}

function GeneralTab({ doc, onDirty }: ChatTabProps): ReactNode {
  const edits = useEdits(doc, doc);
  const save = useSaveChat({ saved: edits.settle, conflict: edits.rebase });
  useReportDirty(edits.dirty, onDirty);
  const { draft, set } = edits;
  const { rows, known } = useChatModelNames();
  const chatModels = rows.filter((r) => r.chat && !doc.models[r.name]?.hidden);
  const prompts = [...draft.starter_prompts, ''];
  return (
    <form
      className="stack"
      style={{ gap: 'var(--janus-space-5)' }}
      onSubmit={(e) => {
        e.preventDefault();
        save.mutate({ ...edits.changes, base: edits.base });
      }}
    >
      <section className="card stack" aria-labelledby="chat-general-title">
        <h2 id="chat-general-title" style={{ margin: 0 }}>
          Chat for this instance
        </h2>
        <label className="switch">
          <input
            type="checkbox"
            checked={draft.enabled}
            onChange={(e) => set('enabled', e.target.checked)}
            aria-label="Janus Chat is on"
          />
          <span>
            <strong>Janus Chat is {draft.enabled ? 'on' : 'off'}</strong>
            <span className="small muted" style={{ display: 'block' }}>
              Off hides Chat from everyone and refuses new messages. Nothing is deleted; turning it back on restores every
              conversation.
            </span>
          </span>
        </label>
        <Field label="Default model" hint="What a person starts with until they pick their own.">
          <select
            className="select"
            aria-label="Default model"
            value={draft.default_model}
            onChange={(e) => set('default_model', e.target.value)}
          >
            <option value="">First available model</option>
            {chatModels.map((m) => (
              <option key={m.id} value={m.name}>
                {m.name}
                {m.upstream ? ` · ${m.upstream}` : ''}
              </option>
            ))}
            <StoredOption value={draft.default_model} names={chatModels.map((m) => m.name)} known={known} />
          </select>
        </Field>
        <Field
          label="Instructions for every chat"
          hint="Sent first in every conversation, before each person's own instructions. Up to 8,000 characters."
        >
          <textarea
            className="textarea"
            aria-label="Instructions for every chat"
            rows={4}
            maxLength={8000}
            value={draft.org_instructions}
            onChange={(e) => set('org_instructions', e.target.value)}
            placeholder="For example: You are the assistant for Acme Corp. Answer in American English."
          />
        </Field>
        <fieldset className="stack" style={{ border: 0, padding: 0, margin: 0, gap: 'var(--janus-space-2)' }}>
          <legend className="field-label">Suggestions on the empty chat screen</legend>
          {prompts.slice(0, 8).map((p, i) => (
            <input
              key={i}
              className="input"
              aria-label={`Suggestion ${i + 1}`}
              value={p}
              maxLength={200}
              placeholder={i === 0 ? 'For example: Summarize this document' : 'Add another (optional)'}
              onChange={(e) => {
                const next = [...draft.starter_prompts];
                next[i] = e.target.value;
                set(
                  'starter_prompts',
                  next.filter((x, j) => x.trim() !== '' || j < next.length - 1),
                );
              }}
            />
          ))}
        </fieldset>
      </section>

      <section className="card stack" aria-labelledby="chat-features-title">
        <div>
          <h2 id="chat-features-title" style={{ margin: 0 }}>
            What people can use
          </h2>
          <p className="small secondary" style={{ margin: '4px 0 0', maxWidth: '62ch' }}>
            All on by default. Turning one off applies to everyone and wins over their own settings: Chat shows it as turned off
            by your administrator, and Janus refuses it. Tools, memory and past-chat search are on the Tools tab.
          </p>
        </div>
        <h3 className="field-label" style={{ margin: 0 }}>
          Sending
        </h3>
        <ToggleRow
          label="Attach files"
          hint="People can attach documents, pictures, sound and video to a message."
          checked={draft.attachments_enabled !== false}
          onChange={(v) => set('attachments_enabled', v)}
        />
        <ToggleRow
          label="Deep research"
          hint="Many searches and page reads, then a cited report. Takes a few minutes and more tokens."
          checked={draft.research_enabled !== false}
          onChange={(v) => set('research_enabled', v)}
        />
        <ToggleRow
          label="Compare"
          hint="Send one message to two or three models and see the answers side by side. Each reply is billed."
          checked={draft.compare_enabled !== false}
          onChange={(v) => set('compare_enabled', v)}
        />
        <h3 className="field-label" style={{ margin: 0 }}>
          Personal settings
        </h3>
        <ToggleRow
          label="Their own instructions"
          hint="People can add instructions for all their chats and for one chat. Off: only the instructions above are sent."
          checked={draft.instructions_enabled !== false}
          onChange={(v) => set('instructions_enabled', v)}
        />
        <ToggleRow
          label="Choose thinking effort"
          hint="People can pick how long models think before answering. Off: every model uses its own default."
          checked={draft.effort_enabled !== false}
          onChange={(v) => set('effort_enabled', v)}
        />
        <h3 className="field-label" style={{ margin: 0 }}>
          Chats
        </h3>
        <ToggleRow
          label="Share links"
          hint="People can share a read-only copy of a chat with others signed in to this instance."
          checked={draft.shares_enabled}
          onChange={(v) => set('shares_enabled', v)}
        />
        <ToggleRow
          label="Export"
          hint="People can download their chats as Markdown or JSON."
          checked={draft.export_enabled}
          onChange={(v) => set('export_enabled', v)}
        />
        <ToggleRow
          label="Personal plans in Chat"
          hint="People can chat with their own connected vendor plans (ChatGPT, Grok…). Those are paid by their owner, show $0 here, and still count in usage and reports."
          checked={draft.personal_plans}
          onChange={(v) => set('personal_plans', v)}
        />
        <ToggleRow
          label="Temporary chats"
          hint="Chats that are not saved to history or searchable, and are deleted once idle."
          checked={draft.temporary_enabled !== false}
          onChange={(v) => set('temporary_enabled', v)}
        />
        <Field label="Keep temporary chats for" hint="Temporary chats are deleted once idle this long.">
          <select
            className="select"
            aria-label="Keep temporary chats for"
            value={draft.temporary_ttl_hours}
            disabled={draft.temporary_enabled === false}
            onChange={(e) => set('temporary_ttl_hours', Number(e.target.value))}
          >
            {[1, 6, 24, 72, 168, 720].map((h) => (
              <option key={h} value={h}>
                {h < 24 ? `${h} hour${h === 1 ? '' : 's'}` : `${h / 24} day${h === 24 ? '' : 's'}`}
              </option>
            ))}
          </select>
        </Field>
      </section>
      <VoiceCard draft={draft} set={set} />
      <SaveBar doc={doc} busy={save.isPending} dirty={edits.dirty} conflict={edits.conflict} onReset={edits.discard} />
    </form>
  );
}

/** Voice calls in Chat: on or off, with which models, and the usual voice. */
function VoiceCard({
  draft,
  set,
}: {
  draft: ChatAdminDoc;
  set: <K extends keyof ChatAdminDoc>(key: K, value: ChatAdminDoc[K]) => void;
}): ReactNode {
  const models = draft.voice_choices?.models ?? [];
  const picked = draft.voice_models ?? [];
  const allowed = models.filter((m) => picked.length === 0 || picked.includes(m.name));
  const on = draft.voice_enabled !== false;
  const steps = draft.voice_steps ?? [];
  const usualSteps = steps.find((v) => stepsRef(v) === draft.voice_model);
  // Voices belong to a kind of model; without a default, the first one speaks.
  // One put together below has a voice of its own.
  const talker = usualSteps ? undefined : (allowed.find((m) => m.name === draft.voice_model) ?? allowed[0]);
  const voices = draft.voice_choices?.voices[talker?.kind ?? ''] ?? [];
  const heard = voices.find((v) => v.id === draft.voice_name) ?? voices[0];
  const pick = (name: string, checked: boolean): void => {
    const next = checked
      ? [...picked, name]
      : (picked.length === 0 ? models.map((m) => m.name) : picked).filter((x) => x !== name);
    const all = models.every((m) => next.includes(m.name));
    set('voice_models', all ? [] : next);
    if (!checked && draft.voice_model === name) set('voice_model', '');
  };
  return (
    <section className="card stack" aria-labelledby="chat-voice-title">
      <div>
        <h2 id="chat-voice-title" style={{ margin: 0 }}>
          Voice calls
        </h2>
        <p className="small secondary" style={{ margin: '4px 0 0', maxWidth: '62ch' }}>
          People can talk instead of typing. A live voice model does the talking and is billed for the length of the call; answers
          come from the chat model the person picked and are billed like any reply. Sound is never stored; what was said is saved
          in the chat. Limits on calls are under Settings → General → Voice calls.
        </p>
      </div>
      <ToggleRow
        label="Voice calls"
        hint="Also turns on Read aloud, the speaker button under replies in Chat. It uses a voice from two speech models below, or a text-to-speech model people have access to, and a model that runs on your own servers before a paid one. Off removes both for everyone and ends calls that are running."
        checked={on}
        onChange={(v) => set('voice_enabled', v)}
      />
      {models.length === 0 ? (
        <p className="small muted" style={{ margin: 0 }}>
          {steps.length > 0
            ? 'No live voice model is enabled.'
            : 'No voice model is enabled yet, so nobody sees the voice button. Enable one under Models (gpt-live, gpt-realtime or grok-voice) and give people access to it, or add a voice below.'}
        </p>
      ) : (
        <fieldset className="stack" style={{ border: 0, padding: 0, margin: 0, gap: 'var(--janus-space-2)' }} disabled={!on}>
          <legend className="field-label">Voice models people may talk to</legend>
          {models.map((m) => (
            <label key={m.name} className="row" style={{ gap: 'var(--janus-space-2)', alignItems: 'center' }}>
              <input
                type="checkbox"
                aria-label={m.name}
                checked={allowed.includes(m)}
                disabled={allowed.length === 1 && allowed.includes(m)}
                onChange={(e) => pick(m.name, e.target.checked)}
              />
              <span>{m.name}</span>
            </label>
          ))}
        </fieldset>
      )}
      <VoiceStepsList
        value={steps}
        listen={draft.voice_choices?.listen ?? []}
        speak={draft.voice_choices?.speak ?? []}
        disabled={!on}
        onChange={(next) => {
          set('voice_steps', next);
          if (usualSteps && !next.some((v) => v.id === usualSteps.id)) set('voice_model', '');
        }}
      />
      {models.length + steps.length === 0 ? null : (
        <>
          <Field label="Default voice model" hint="Used until a person picks their own in Chat.">
            <select
              className="select"
              aria-label="Default voice model"
              value={draft.voice_model ?? ''}
              disabled={!on}
              onChange={(e) => set('voice_model', e.target.value)}
            >
              <option value="">First available</option>
              {allowed.map((m) => (
                <option key={m.name} value={m.name}>
                  {m.name}
                </option>
              ))}
              {steps.map((v) => (
                <option key={v.id} value={stepsRef(v)}>
                  {v.name.trim() || 'New voice'}
                </option>
              ))}
              <StoredOption value={draft.voice_model} names={[...allowed.map((m) => m.name), ...steps.map(stepsRef)]} />
            </select>
          </Field>
          {talker ? (
            <div className="field">
              <label className="field-label" htmlFor="chat-voice-name">
                Default voice
              </label>
              <SampleButton model={talker?.name ?? ''} voice={heard?.id ?? ''} label={heard?.label ?? ''} disabled={!on}>
                <select
                  id="chat-voice-name"
                  className="select"
                  value={draft.voice_name ?? ''}
                  disabled={!on}
                  onChange={(e) => set('voice_name', e.target.value)}
                >
                  <option value="">Standard</option>
                  {voices.map((v) => (
                    <option key={v.id} value={v.id}>
                      {v.label}
                    </option>
                  ))}
                  <StoredOption value={draft.voice_name} names={voices.map((v) => v.id)} />
                </select>
              </SampleButton>
              <span className="field-hint">How it sounds until a person picks their own.</span>
            </div>
          ) : null}
        </>
      )}
    </section>
  );
}

export function toggleOff(list: string[] | undefined, id: string, on: boolean): string[] {
  const cur = list ?? [];
  return on ? cur.filter((x) => x !== id) : [...new Set([...cur, id])];
}

export function ToggleRow({
  label,
  hint,
  checked,
  onChange,
  disabled = false,
}: {
  label: string;
  hint: string;
  checked: boolean;
  onChange: (v: boolean) => void;
  disabled?: boolean;
}): ReactNode {
  return (
    <label
      className="switch"
      aria-disabled={disabled || undefined}
      style={disabled ? { opacity: 0.6, cursor: 'not-allowed' } : undefined}
    >
      <input
        type="checkbox"
        checked={checked}
        disabled={disabled}
        onChange={(e) => onChange(e.target.checked)}
        aria-label={label}
      />
      <span>
        <strong>{label}</strong>
        <span className="small muted" style={{ display: 'block' }}>
          {hint}
        </span>
      </span>
    </label>
  );
}

export function SaveBar({
  doc,
  busy,
  dirty,
  conflict = false,
  onReset,
}: {
  doc: ChatAdminDoc;
  busy: boolean;
  dirty: boolean;
  /** A save was refused because somebody else changed the same thing. */
  conflict?: boolean;
  onReset: () => void;
}): ReactNode {
  return (
    <div className="row" style={{ gap: 'var(--janus-space-2)', alignItems: 'center', flexWrap: 'wrap' }}>
      {conflict && dirty ? (
        <div className="banner banner-warning" role="alert" style={{ flexBasis: '100%' }}>
          Somebody else changed one of these settings while you were editing. Your changes are not saved. Discard changes shows
          what they saved; Save replaces it with yours.
        </div>
      ) : null}
      <button type="submit" className="btn btn-primary" disabled={busy || !dirty}>
        {busy ? 'Saving…' : 'Save'}
      </button>
      <button type="button" className="btn btn-ghost" disabled={busy || !dirty} onClick={onReset}>
        Discard changes
      </button>
      {doc.updated_at && !doc.updated_at.startsWith('0001') ? (
        <span className="small muted">Last saved {formatDateTime(doc.updated_at)}</span>
      ) : null}
    </div>
  );
}

/** A model's picker settings as Janus stores them: only what is set. */
function tidy(m: ChatModelSetting): ChatModelSetting {
  return Object.fromEntries(Object.entries(m).filter(([, v]) => v));
}

function ModelsTab({ doc, onDirty }: ChatTabProps): ReactNode {
  // One edit per model: two administrators can change different ones.
  const edits = useEdits<Record<string, ChatModelSetting | undefined>>(doc.models, doc);
  const save = useSaveChat({ saved: (sent) => edits.settle(sent.models), conflict: (now) => edits.rebase(now.models) });
  useReportDirty(edits.dirty, onDirty);
  const { draft } = edits;
  const { rows, loading } = useChatModelNames();
  const [filter, setFilter] = useState('');
  const shown = rows.filter((r) => !filter || r.name.toLowerCase().includes(filter.toLowerCase()));
  const update = (name: string, patch: Partial<ChatModelSetting>) => {
    const next = tidy({ ...draft[name], ...patch });
    // An entry is cleared by sending it empty; one that never was is not sent.
    edits.set(name, Object.keys(next).length > 0 || doc.models[name] ? next : undefined);
  };
  return (
    <form
      className="stack"
      style={{ gap: 'var(--janus-space-4)' }}
      onSubmit={(e) => {
        e.preventDefault();
        const models = edits.changes as Record<string, ChatModelSetting>;
        save.mutate({ models, base: { models: edits.base } });
      }}
    >
      <p className="small secondary" style={{ margin: 0 }}>
        Every model granted to someone, and how it appears in the Chat picker. People only ever see the models they are granted.
        The friendly <strong>chat name</strong> and <strong>description</strong> are set per grant on{' '}
        <Link to="/admin/grants">Grants</Link>, so a model can read differently for different teams.
      </p>
      <input
        className="input"
        aria-label="Filter models"
        placeholder="Filter models"
        value={filter}
        onChange={(e) => setFilter(e.target.value)}
        style={{ maxWidth: 320 }}
      />
      <div className="table-wrap">
        <table className="data data-compact" aria-label="Chat models">
          <thead>
            <tr>
              <th scope="col">Model</th>
              <th scope="col">Chat name (from grants)</th>
              <th scope="col">In Chat</th>
              <th scope="col">Category</th>
              <th scope="col">Order</th>
              <th scope="col">Recommended</th>
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr>
                <td colSpan={6} className="muted">
                  Loading…
                </td>
              </tr>
            ) : shown.length === 0 ? (
              <tr>
                <td colSpan={6} className="muted">
                  No granted models{filter ? ' match' : ' yet'}.
                </td>
              </tr>
            ) : (
              shown.map((r) => {
                const set = draft[r.name] ?? {};
                return (
                  <tr key={r.id}>
                    <td>
                      <div style={{ fontWeight: 600 }}>{r.name}</div>
                      <div className="small muted">
                        {r.kind === 'managed' ? 'Managed model' : r.upstream}
                        {!r.chat ? ' · not a chat model' : ''}
                      </div>
                    </td>
                    <td className="small">
                      {r.labels.length === 0 ? (
                        <span className="muted">—</span>
                      ) : (
                        r.labels.map((g) => (
                          <div key={g.id}>
                            {g.chat_name || <span className="muted">(no name)</span>}
                            <span className="muted"> · {g.grantee_name || g.grantee_type.replace('_', ' ')}</span>
                          </div>
                        ))
                      )}
                    </td>
                    <td>
                      <label className="switch" style={{ margin: 0 }}>
                        <input
                          type="checkbox"
                          checked={!set.hidden}
                          aria-label={`Show ${r.name} in Chat`}
                          onChange={(e) => update(r.name, { hidden: !e.target.checked })}
                        />
                      </label>
                    </td>
                    <td>
                      <select
                        className="select"
                        style={{ height: 32, minWidth: 150 }}
                        aria-label={`Category for ${r.name}`}
                        value={set.category ?? ''}
                        disabled={set.hidden}
                        onChange={(e) => update(r.name, { category: e.target.value || undefined })}
                      >
                        <option value="">—</option>
                        {Object.entries(CATEGORY_LABELS).map(([id, label]) => (
                          <option key={id} value={id}>
                            {label}
                          </option>
                        ))}
                      </select>
                    </td>
                    <td>
                      <input
                        className="input"
                        type="number"
                        min={0}
                        max={999}
                        style={{ width: 72, height: 32 }}
                        aria-label={`Order for ${r.name}`}
                        value={set.order ?? ''}
                        disabled={set.hidden}
                        onChange={(e) =>
                          update(r.name, { order: e.target.value === '' ? undefined : Math.max(0, Number(e.target.value)) })
                        }
                      />
                    </td>
                    <td>
                      <input
                        type="checkbox"
                        aria-label={`Recommend ${r.name}`}
                        checked={!!set.recommended}
                        disabled={set.hidden}
                        onChange={(e) => update(r.name, { recommended: e.target.checked || undefined })}
                      />
                    </td>
                  </tr>
                );
              })
            )}
          </tbody>
        </table>
      </div>
      <p className="small muted" style={{ margin: 0 }}>
        Categories become the groups in the Chat picker; lower order comes first. Hidden models stay usable through the API — this
        only curates Chat. Whether a model sees images, hears sound or watches video is part of the model&apos;s capabilities:
        open <Link to="/admin/models">Models</Link>, Edit the model, and use Change on its Capabilities (Measure now checks
        images, sound and video). Until it is known, Chat gives the model a description or a transcript instead.
      </p>
      <SaveBar doc={doc} busy={save.isPending} dirty={edits.dirty} conflict={edits.conflict} onReset={edits.discard} />
    </form>
  );
}

function AccessTab({ doc, onDirty }: ChatTabProps): ReactNode {
  // Who may use Chat is one setting: two halves by two people make no sense.
  const edits = useEdits(doc, doc);
  const save = useSaveChat({ saved: edits.settle, conflict: edits.rebase });
  useReportDirty(edits.dirty, onDirty);
  const { me } = useSession();
  const draft = edits.draft.access;
  const setDraft = (access: ChatAdminDoc['access']) => edits.set('access', access);
  const licensed = doc.access_licensed;
  const empty = draft.groups.length + draft.teams.length + draft.users.length === 0;
  return (
    <form
      className="stack"
      style={{ gap: 'var(--janus-space-4)' }}
      onSubmit={(e) => {
        e.preventDefault();
        save.mutate({ access: draft, base: edits.base });
      }}
    >
      <section className="card stack" aria-labelledby="chat-access-title">
        <div className="row-between">
          <h2 id="chat-access-title" style={{ margin: 0 }}>
            Who can use Chat
          </h2>
          <Badge tone={licensed ? 'primary' : 'warning'}>Business</Badge>
        </div>
        {!licensed ? (
          <div className="banner banner-info" role="note">
            Limiting Chat to chosen groups, teams and people is part of Janus Business
            {me?.license?.edition ? ` (this instance runs ${me.license.edition})` : ''}. On Community, everyone with an account
            can use Chat; you can still turn Chat off for the whole instance on the General tab.{' '}
            <a href="https://janusedge.com/pricing" target="_blank" rel="noreferrer">
              See plans
            </a>
          </div>
        ) : null}
        {!licensed && doc.access.mode === 'restricted' ? (
          <div className="banner banner-warning row-between" role="note">
            <span>
              A restriction saved under the earlier license still applies: only the groups, teams and people chosen below can use
              Chat. You can lift it; changing it needs Janus Business.
            </span>
            <button
              type="button"
              className="btn btn-sm"
              disabled={save.isPending}
              onClick={() => save.mutate({ access: { ...doc.access, mode: 'everyone' }, base: { access: doc.access } })}
            >
              Let everyone use Chat
            </button>
          </div>
        ) : null}
        <fieldset className="stack" disabled={!licensed} style={{ border: 0, padding: 0, margin: 0 }}>
          <label className="radio">
            <input
              type="radio"
              name="chat-access"
              checked={draft.mode === 'everyone'}
              onChange={() => setDraft({ ...draft, mode: 'everyone' })}
            />
            <span>
              <strong>Everyone</strong> <span className="small muted">— every signed-in person</span>
            </span>
          </label>
          <label className="radio">
            <input
              type="radio"
              name="chat-access"
              checked={draft.mode === 'restricted'}
              onChange={() => setDraft({ ...draft, mode: 'restricted' })}
            />
            <span>
              <strong>Only these groups, teams and people</strong>{' '}
              <span className="small muted">— administrators always keep access</span>
            </span>
          </label>
          {draft.mode === 'restricted' ? (
            <div className="stack" style={{ paddingLeft: 'var(--janus-space-5)' }}>
              <LookupInput
                label="Groups"
                value={draft.groups}
                onChange={(groups) => setDraft({ ...draft, groups })}
                search={groupLookup.search}
                resolve={groupLookup.resolve}
                placeholder="Search groups"
              />
              <LookupInput
                label="Teams"
                value={draft.teams}
                onChange={(teams) => setDraft({ ...draft, teams })}
                search={teamLookup.search}
                resolve={teamLookup.resolve}
                placeholder="Search teams"
              />
              <LookupInput
                label="People"
                value={draft.users}
                onChange={(users) => setDraft({ ...draft, users })}
                search={userLookup.search}
                resolve={userLookup.resolve}
                placeholder="Search people"
              />
              {empty ? (
                <p className="small" style={{ color: 'var(--janus-color-warning-fg)', margin: 0 }}>
                  Choose at least one group, team or person.
                </p>
              ) : null}
              <Field label="Message for people without access" hint="Shown instead of Chat.">
                <input
                  className="input"
                  aria-label="Message for people without access"
                  maxLength={300}
                  value={draft.message}
                  placeholder="Janus Chat isn't available to your account. Ask an administrator for access."
                  onChange={(e) => setDraft({ ...draft, message: e.target.value })}
                />
              </Field>
            </div>
          ) : null}
        </fieldset>
      </section>
      {licensed ? (
        <SaveBar
          doc={doc}
          busy={save.isPending}
          dirty={edits.dirty && !(draft.mode === 'restricted' && empty)}
          conflict={edits.conflict}
          onReset={edits.discard}
        />
      ) : null}
    </form>
  );
}
