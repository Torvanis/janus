import { afterEach, expect, it, vi } from 'vitest';
import { api } from './api';

afterEach(() => vi.unstubAllGlobals());

it('tells Janus Chat, and only Chat, which time zone the person is in', async () => {
  const sent: Record<string, string>[] = [];
  vi.stubGlobal(
    'fetch',
    vi.fn((_path: string, init: RequestInit) => {
      sent.push(init.headers as Record<string, string>);
      return Promise.resolve(new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } }));
    }),
  );
  await api.post('/api/v1/chat/conversations/c1/messages', { content: 'What day is it?' });
  await api.post('/api/v1/chat/voice/tickets', { conversation_id: 'c1' });
  await api.post('/api/v1/tokens', {});
  const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  expect(zone).toBeTruthy();
  expect(sent.map((h) => h['X-Janus-Time-Zone'])).toEqual([zone, zone, undefined]);
});
