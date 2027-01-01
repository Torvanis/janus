/**
 * Administration → Chat: features of Chat that people do not have right now,
 * each with the reason and a link to the page where it can be put right.
 * What an administrator turned off is not listed: that is no surprise.
 */
import type { ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import { api } from '../../lib/api';

export interface ChatFeatureGap {
  feature: string;
  reason: string;
  /** Only the model chosen as the default cannot be used; another serves meanwhile. */
  default?: string;
  models: string[];
  upstreams: string[];
  link: string;
}

const NAMES: Record<string, string> = {
  chat: 'Chat models',
  image: 'Making pictures',
  image_edit: 'Editing pictures',
  video: 'Making videos',
  music: 'Making music',
  sound: 'Attached sound as text',
  compare: 'Compare',
  voice: 'Voice calls',
  web_search: 'Web search',
  research: 'Deep research',
};

const LINKS: Record<string, string> = {
  '/admin/models': 'Models',
  '/admin/grants': 'Grants',
  '/admin/upstreams': 'Upstreams',
  '/admin/chat/tools': 'Tools',
};

const and = (l: string[]) => (l.length < 2 ? (l[0] ?? '') : `${l.slice(0, -1).join(', ')} and ${l[l.length - 1]}`);

/** Why a feature is missing, in a sentence or two. */
export function gapReason(g: ChatFeatureGap): string {
  const models = and(g.models);
  const many = g.models.length > 1;
  switch (g.reason) {
    case 'not_granted':
      return `Granted to nobody: ${models}.`;
    case 'not_responding':
      if (g.feature === 'web_search') return 'The search service does not answer. Janus tries it again every minute.';
      return `Not responding: ${models}${g.upstreams.length > 0 ? ` (${and(g.upstreams)})` : ''}. ${many ? 'They come back by themselves' : 'It comes back by itself'} once a check succeeds.`;
    case 'not_configured':
      return 'No search service is set up, and no chat model searches the web by itself.';
    case 'needs_other':
      return 'It needs web search.';
    default:
      if (g.feature === 'compare') return 'It needs two chat models that people may use.';
      return models ? `Not enabled, or hidden from Chat: ${models}.` : 'No model that can do this has been added.';
  }
}

export function ChatFeatureGaps(): ReactNode {
  const gaps = useQuery({
    queryKey: ['admin', 'chat', 'features'],
    queryFn: () => api.get<{ gaps: ChatFeatureGap[] }>('/api/v1/admin/chat/features'),
    refetchInterval: 60_000,
    retry: false,
  });
  const list = gaps.data?.gaps ?? [];
  if (list.length === 0) return null;
  // What stopped working comes first.
  const sorted = [...list].sort((a, b) => Number(b.reason === 'not_responding') - Number(a.reason === 'not_responding'));
  return (
    <section className="card stack" aria-labelledby="chat-gaps-title">
      <h2 id="chat-gaps-title" style={{ margin: 0 }}>
        Not available in Chat right now
      </h2>
      <p className="muted small" style={{ margin: 0 }}>
        Chat shows a feature only while a model can serve it. People whose own plan can do one of these still have it.
      </p>
      <ul className="chat-gaps">
        {sorted.map((g) => (
          <li key={g.feature} data-reason={g.reason}>
            <div className="chat-gaps-text">
              <strong>{NAMES[g.feature] ?? g.feature}</strong>
              {g.default ? <span> · the default, {g.default}, is passed over</span> : null}
              <span className="muted small chat-gaps-why">
                {gapReason(g)}
                {g.default ? ' Another model does the job meanwhile; your choice is kept.' : ''}
              </span>
            </div>
            <Link to={g.link} aria-label={`${NAMES[g.feature] ?? g.feature}: open ${LINKS[g.link] ?? 'the page'}`}>
              Open {LINKS[g.link] ?? 'the page'}
            </Link>
          </li>
        ))}
      </ul>
    </section>
  );
}
