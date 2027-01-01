import { cleanup, render, screen, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api } from '../../lib/api';
import { ChatFeatureGaps, gapReason, type ChatFeatureGap } from './ChatFeatureGaps';

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const gap = (over: Partial<ChatFeatureGap>): ChatFeatureGap => ({
  feature: 'image',
  reason: 'not_enabled',
  models: [],
  upstreams: [],
  link: '/admin/models',
  ...over,
});

function show(gaps: ChatFeatureGap[]) {
  vi.spyOn(api, 'get').mockResolvedValue({ gaps } as never);
  return render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MemoryRouter>
        <ChatFeatureGaps />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe('features missing from Chat', () => {
  it('are listed with the reason and where to put it right, broken ones first', async () => {
    show([
      gap({ feature: 'music' }),
      gap({
        feature: 'image',
        reason: 'not_responding',
        default: 'qwen-image',
        models: ['qwen-image'],
        upstreams: ['Qwen Image'],
        link: '/admin/upstreams',
      }),
      gap({ feature: 'video', reason: 'not_granted', models: ['wan'], link: '/admin/grants' }),
    ]);
    const rows = await screen.findAllByRole('listitem');
    expect(rows.map((r) => within(r).getByRole('link').getAttribute('href'))).toEqual([
      '/admin/upstreams',
      '/admin/models',
      '/admin/grants',
    ]);
    expect(rows[0]!.textContent).toContain('the default, qwen-image, is passed over');
    expect(rows[0]!.textContent).toContain('Not responding: qwen-image (Qwen Image).');
    expect(rows[1]!.textContent).toContain('No model that can do this has been added.');
    expect(rows[2]!.textContent).toContain('Granted to nobody: wan.');
  });

  it('nothing is shown when nothing is missing', async () => {
    const { container } = show([]);
    await vi.waitFor(() => expect(api.get).toHaveBeenCalledWith('/api/v1/admin/chat/features'));
    expect(container.textContent).toBe('');
  });

  it('says what the search service and compare need', () => {
    expect(gapReason(gap({ feature: 'web_search', reason: 'not_responding' }))).toMatch(/search service does not answer/);
    expect(gapReason(gap({ feature: 'web_search', reason: 'not_configured' }))).toMatch(/No search service is set up/);
    expect(gapReason(gap({ feature: 'compare' }))).toMatch(/two chat models/);
    expect(gapReason(gap({ feature: 'research', reason: 'needs_other' }))).toMatch(/needs web search/);
  });
});
