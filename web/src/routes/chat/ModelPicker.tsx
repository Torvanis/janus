/**
 * The chat model picker: a button that opens a list grouped by the admin's
 * categories (Administration → Chat → Models), with the chat name and
 * description a grant gives each model, a Recommended badge, and the
 * caller's own plans and image models in their own groups.
 *
 * A native, visually hidden <select aria-label="Model"> mirrors the choice so
 * keyboard/AT users and automation keep the plain control.
 */
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { api } from '../../lib/api';

export interface ChatCatalogModel {
  name: string;
  chat_name?: string;
  description?: string;
  category?: string;
  order?: number;
  recommended?: boolean;
  /** Chat tools this model's provider runs (the admin's and the person's
   * switches are applied by the chat: admin_off, settings.tools_off). */
  tools?: string[];
  /** Janus-run tools it may call: create_file, create_video, create_music, memory. */
  assist?: string[];
  /** Providers whose own web search it could use ("Grok"); none when the
   * administrator does not allow it. */
  search_by?: string[];
  /** Its provider fails check after check: shown, not selectable. */
  not_responding?: boolean;
  /** Deep research works with it. */
  research?: boolean;
  /** It hears attached sound itself. */
  sound?: boolean;
}

export interface ChatCatalog {
  models: ChatCatalogModel[];
  hidden: string[];
  default_model: string;
  starter_prompts: string[];
  categories: string[];
  /** Features the administrator can turn off for everyone. */
  features: {
    shares: boolean;
    export: boolean;
    personal_plans: boolean;
    temporary?: boolean;
    attachments?: boolean;
    research?: boolean;
    compare?: boolean;
    instructions?: boolean;
    effort?: boolean;
    /** Models may use their provider's own web search. */
    provider_search?: boolean;
    /** Janus's own web search is set up and answers. */
    janus_search?: boolean;
  };
  /** Tools the administrator turned off for everyone. */
  admin_off?: string[];
  /** How long an idle temporary chat is kept, in hours. */
  temporary_ttl_hours?: number;
  /** Every Chat tool, for labels. */
  tools?: { id: string; label: string; description: string }[];
  /** Image models Create images can use for this person. */
  image_models?: string[];
  default_image_model?: string;
  video_models?: string[];
  music_models?: string[];
  /** Media kinds Child Safety keeps from this person: image, video, music, transcription. */
  child_media_off?: string[];
  /** What nothing can serve for this person right now, with the reason (no_model or
   * not_responding): chat, image, image_edit, video, music, sound, compare, research. */
  unavailable?: Record<string, string>;
  /** Voice calls: whether this person can start one, and with what. */
  voice?: ChatVoiceCatalog;
  /** Read aloud: whether replies have the button, and which voice reads. */
  read_aloud?: ChatReaderCatalog;
}

export interface ChatReaderCatalog {
  available: boolean;
  /** Why not, as for `voice`. */
  reason?: string;
  /** The voice as people know it, and how it sounds ('' = its own default). */
  name?: string;
  voice?: string;
  /** It is the voice the person picked for calls. */
  chosen?: boolean;
  /** How many parts of a reply the page asks for at once. */
  ahead?: number;
}

interface ChatVoiceCatalog {
  available: boolean;
  /** Why not: off (the administrator), child (Child Safety), no_model, not_responding. */
  reason?: string;
  /** `voices`: the model's own, its default first; else those of its kind. `plan`: the person's own plan pays. */
  models: { name: string; label: string; kind: string; plan?: boolean; voices?: { id: string; label: string }[] }[];
  default_model: string;
  default_voice: string;
  /** The voices of each kind of model, its own default first. */
  voices: Record<string, { id: string; label: string }[]>;
}

export const CATEGORY_TITLES: Record<string, string> = {
  general: 'General',
  fast: 'Fast',
  reasoning: 'Reasoning',
  coding: 'Coding',
  vision: 'Vision',
  local: 'Local & private',
  creative: 'Creative',
};

/** How often an open chat asks again which models and features there are. */
export const CATALOG_EVERY = 60_000;

export const NOT_RESPONDING = 'Not responding';

/** The models that are listed and cannot be used right now. */
export function modelsDown(catalog: ChatCatalog | undefined): Set<string> {
  return new Set((Array.isArray(catalog?.models) ? catalog.models : []).filter((m) => m.not_responding).map((m) => m.name));
}

export function useChatCatalog(teamId: string) {
  return useQuery({
    queryKey: ['chat', 'catalog', teamId],
    queryFn: () => api.get<ChatCatalog>('/api/v1/chat/catalog'),
    staleTime: 60_000,
    // An open page follows what stops responding and what is back.
    refetchInterval: CATALOG_EVERY,
    // An older gateway without the endpoint: the picker works without it.
    retry: false,
  });
}

export interface PickerOption {
  value: string;
  label: string;
  personal?: boolean;
  image?: boolean;
  owner?: string;
}

interface Group {
  key: string;
  title: string;
  options: (PickerOption & { meta?: ChatCatalogModel })[];
}

/** Applies the admin curation: drops hidden models, groups, orders. */
export function arrangeOptions(options: PickerOption[], catalog: ChatCatalog | undefined, orgTitle: string): Group[] {
  const meta = new Map((Array.isArray(catalog?.models) ? catalog.models : []).map((m) => [m.name, m]));
  const hidden = new Set(Array.isArray(catalog?.hidden) ? catalog.hidden : []);
  const org = options.filter((o) => !o.personal && !o.image && !hidden.has(o.value));
  const byCat = new Map<string, Group['options']>();
  for (const o of org) {
    const m = meta.get(o.value);
    const cat = m?.category ?? '';
    byCat.set(cat, [...(byCat.get(cat) ?? []), { ...o, meta: m }]);
  }
  const sortOpts = (list: Group['options']) =>
    list.sort((a, b) => {
      const ao = a.meta?.order ?? 500;
      const bo = b.meta?.order ?? 500;
      if (ao !== bo) return ao - bo;
      if (!!a.meta?.recommended !== !!b.meta?.recommended) return a.meta?.recommended ? -1 : 1;
      return (a.meta?.chat_name || a.label).localeCompare(b.meta?.chat_name || b.label);
    });
  const groups: Group[] = [];
  const categorized = [...byCat.keys()].filter((k) => k !== '');
  const order = Array.isArray(catalog?.categories) ? catalog.categories : Object.keys(CATEGORY_TITLES);
  categorized.sort((a, b) => order.indexOf(a) - order.indexOf(b));
  // Uncategorized models: one group under the "Working under" title, or
  // "Other" once the admin has started categorizing.
  if (categorized.length === 0) {
    if (org.length) groups.push({ key: 'org', title: orgTitle, options: sortOpts(byCat.get('') ?? []) });
  } else {
    for (const c of categorized)
      groups.push({ key: `cat-${c}`, title: CATEGORY_TITLES[c] ?? c, options: sortOpts(byCat.get(c) ?? []) });
    const rest = byCat.get('') ?? [];
    if (rest.length) groups.push({ key: 'cat-other', title: 'Other', options: sortOpts(rest) });
  }
  const images = options.filter((o) => o.image && !hidden.has(o.value));
  if (images.length)
    groups.push({ key: 'images', title: 'Make images', options: images.map((o) => ({ ...o, meta: meta.get(o.value) })) });
  const plans = options.filter((o) => o.personal);
  if (plans.length && catalog?.features?.personal_plans !== false) {
    groups.push({ key: 'plans', title: 'Your subscriptions', options: plans });
  }
  return groups;
}

export function ModelPicker({
  value,
  onChange,
  options,
  catalog,
  orgTitle,
}: {
  value: string;
  onChange: (v: string) => void;
  options: PickerOption[];
  catalog: ChatCatalog | undefined;
  orgTitle: string;
}): ReactNode {
  const groups = useMemo(() => arrangeOptions(options, catalog, orgTitle), [options, catalog, orgTitle]);
  const flat = groups.flatMap((g) => g.options);
  const current = flat.find((o) => o.value === value);
  const [open, setOpen] = useState(false);
  const [filter, setFilter] = useState('');
  const [active, setActive] = useState(0);
  const ref = useRef<HTMLDivElement>(null);
  const searchRef = useRef<HTMLInputElement>(null);
  const showSearch = flat.length > 8;
  const [place, setPlace] = useState<CSSProperties | undefined>(undefined);

  // Keep the open menu inside the window and clear of the sticky top bar and
  // the phone bottom nav: it opens upward from the composer unless there is
  // more room below, and slides left so it never runs off a phone screen.
  useLayoutEffect(() => {
    if (!open) return;
    const fit = () => {
      const anchor = ref.current;
      if (!anchor) return;
      const a = anchor.getBoundingClientRect();
      const margin = 12;
      const width = Math.min(360, window.innerWidth - 2 * margin);
      const left = Math.min(Math.max(a.left, margin), window.innerWidth - margin - width) - a.left;
      const ceiling = Math.max(0, document.querySelector('header.topbar')?.getBoundingClientRect().bottom ?? 0);
      // The phone keyboard covers the bottom of the window (the visual
      // viewport ends above it), and hides the bottom nav while it is up.
      const vv = window.visualViewport;
      const nav = document.querySelector('.bottom-nav');
      const navTop = nav && nav.getClientRects().length > 0 ? nav.getBoundingClientRect().top : Infinity;
      const floor = Math.min(window.innerHeight, vv ? vv.offsetTop + vv.height : Infinity, navTop);
      const above = a.top - 8 - ceiling - margin;
      const below = floor - a.bottom - 8 - margin;
      const down = above < 280 && below > above;
      const maxHeight = Math.max(160, Math.min(440, down ? below : above));
      setPlace(down ? { left, width, maxHeight, top: 'calc(100% + 8px)', bottom: 'auto' } : { left, width, maxHeight });
    };
    fit();
    window.addEventListener('resize', fit);
    window.visualViewport?.addEventListener('resize', fit);
    return () => {
      window.removeEventListener('resize', fit);
      window.visualViewport?.removeEventListener('resize', fit);
    };
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      if (ref.current && !ref.current.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener('mousedown', onDown);
    return () => document.removeEventListener('mousedown', onDown);
  }, [open]);
  const openMenu = () => {
    setFilter('');
    setActive(
      Math.max(
        0,
        flat.findIndex((o) => o.value === value),
      ),
    );
    setOpen(true);
    setTimeout(() => searchRef.current?.focus(), 0);
  };

  const q = filter.trim().toLowerCase();
  const visible = groups
    .map((g) => ({
      ...g,
      options: g.options.filter(
        (o) =>
          !q ||
          o.label.toLowerCase().includes(q) ||
          (o.meta?.chat_name ?? '').toLowerCase().includes(q) ||
          (o.meta?.description ?? '').toLowerCase().includes(q),
      ),
    }))
    .filter((g) => g.options.length > 0);
  const visibleFlat = visible.flatMap((g) => g.options);

  const choose = (o: Group['options'][number]) => {
    if (o.meta?.not_responding) return;
    onChange(o.value);
    setOpen(false);
  };
  const title = current?.meta?.chat_name || current?.label || 'Pick a model';
  const down = !!current?.meta?.not_responding;

  return (
    <div
      className="chat-picker"
      ref={ref}
      onKeyDown={(e) => {
        if (!open || e.key !== 'Escape') return;
        e.preventDefault();
        setOpen(false);
      }}
    >
      <select className="sr-only" aria-label="Model" tabIndex={-1} value={value} onChange={(e) => onChange(e.target.value)}>
        {groups.map((g) => (
          <optgroup key={g.key} label={g.title}>
            {g.options.map((o) => (
              <option key={o.value} value={o.value} disabled={o.meta?.not_responding}>
                {o.label}
                {o.meta?.not_responding ? ` (${NOT_RESPONDING.toLowerCase()})` : ''}
              </option>
            ))}
          </optgroup>
        ))}
      </select>
      <button
        type="button"
        className="chat-picker-button"
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-label={`Model: ${title}${down ? ` (${NOT_RESPONDING.toLowerCase()})` : ''}`}
        data-down={down || undefined}
        title={current ? (current.meta?.chat_name ? `${current.meta.chat_name} (${current.label})` : current.label) : undefined}
        onClick={() => (open ? setOpen(false) : openMenu())}
      >
        <span className="chat-picker-name">{title}</span>
        <span className="chat-picker-caret" aria-hidden="true">
          ▾
        </span>
      </button>
      {open ? (
        <div
          className="chat-picker-menu"
          style={place}
          onKeyDown={(e) => {
            if (e.key === 'ArrowDown') {
              e.preventDefault();
              setActive((i) => Math.min(visibleFlat.length - 1, i + 1));
            } else if (e.key === 'ArrowUp') {
              e.preventDefault();
              setActive((i) => Math.max(0, i - 1));
            } else if (e.key === 'Enter') {
              e.preventDefault();
              const o = visibleFlat[active];
              if (o) choose(o);
            }
          }}
        >
          {showSearch ? (
            <input
              ref={searchRef}
              className="input chat-picker-search"
              aria-label="Find a model"
              placeholder="Find a model"
              value={filter}
              onChange={(e) => {
                setFilter(e.target.value);
                setActive(0);
              }}
            />
          ) : null}
          <div
            className="chat-picker-list"
            role="listbox"
            aria-label="Models"
            tabIndex={showSearch ? -1 : 0}
            ref={showSearch ? undefined : (el) => el?.focus()}
          >
            {visible.length === 0 ? <p className="small muted chat-picker-none">No model matches.</p> : null}
            {visible.map((g) => (
              <div key={g.key} role="group" aria-label={g.title} className="chat-picker-group">
                <div className="chat-picker-group-title" aria-hidden="true">
                  {g.title}
                </div>
                {g.options.map((o) => {
                  const idx = visibleFlat.indexOf(o);
                  const named = o.meta?.chat_name;
                  return (
                    <div
                      key={o.value}
                      role="option"
                      aria-selected={o.value === value}
                      aria-disabled={o.meta?.not_responding || undefined}
                      data-active={idx === active}
                      className="chat-picker-option"
                      onMouseEnter={() => setActive(idx)}
                      onClick={() => choose(o)}
                    >
                      <div className="chat-picker-option-main">
                        <span className="chat-picker-option-name">{named || o.label}</span>
                        {o.meta?.not_responding ? <span className="chat-picker-down">{NOT_RESPONDING}</span> : null}
                        {o.meta?.recommended ? <span className="chat-picker-badge">Recommended</span> : null}
                        {o.value === value ? (
                          <span className="chat-picker-check" aria-hidden="true">
                            ✓
                          </span>
                        ) : null}
                      </div>
                      {o.meta?.description ? <div className="chat-picker-option-desc">{o.meta.description}</div> : null}
                      {named ? <div className="chat-picker-option-model">{o.label}</div> : null}
                    </div>
                  );
                })}
              </div>
            ))}
          </div>
        </div>
      ) : null}
    </div>
  );
}
