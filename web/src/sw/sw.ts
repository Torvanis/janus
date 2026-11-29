/**
 * The Janus service worker: makes the web app installable and lets it open
 * without a connection to a calm "you're offline" state. It keeps the app
 * shell only (see routing.ts for what it may and may not touch).
 *
 * Built by vite.config.ts into dist/sw.js as one self-contained classic
 * script; the build writes this build's file list into BUILD_MANIFEST.
 *
 * Updates: a new build installs in the background and WAITS. Open pages keep
 * the build they started with (their lazily loaded parts stay available from
 * that build's cache), and a running chat stream is never interrupted. The
 * page shows "A new version of Janus is ready" with Reload, which tells the
 * waiting worker to take over; closing every Janus window does the same.
 */
import { SHELL_URL, cacheNameFor, isCacheableResponse, offlinePage, routeRequest, staleCaches, CACHE_PREFIX } from './routing';

interface SWExtendableEvent extends Event {
  waitUntil(promise: Promise<unknown>): void;
}
interface SWFetchEvent extends SWExtendableEvent {
  readonly request: Request;
  respondWith(response: Promise<Response> | Response): void;
}
interface SWMessageEvent extends SWExtendableEvent {
  readonly data: unknown;
}
interface SWScope {
  readonly location: Location;
  skipWaiting(): Promise<void>;
  readonly clients: { claim(): Promise<void> };
  addEventListener(type: 'install' | 'activate', listener: (event: SWExtendableEvent) => void): void;
  addEventListener(type: 'fetch', listener: (event: SWFetchEvent) => void): void;
  addEventListener(type: 'message', listener: (event: SWMessageEvent) => void): void;
}

const sw = self as unknown as SWScope;

// Replaced at build time with {"build": "...", "precache": ["/index.html", ...]}.
const BUILD_MANIFEST = '__JANUS_SW_MANIFEST__';
const { build, precache } = JSON.parse(BUILD_MANIFEST) as { build: string; precache: string[] };
const CACHE = cacheNameFor(build);
const PRECACHED = new Set(precache);

async function fillCache(): Promise<void> {
  const cache = await caches.open(CACHE);
  // cache: 'reload' skips the HTTP cache so a deploy is never half old.
  await cache.addAll(precache.map((path) => new Request(path, { cache: 'reload', credentials: 'same-origin' })));
}

sw.addEventListener('install', (event) => {
  event.waitUntil(fillCache());
});

sw.addEventListener('activate', (event) => {
  event.waitUntil(
    (async () => {
      for (const name of staleCaches(await caches.keys(), CACHE)) await caches.delete(name);
      await sw.clients.claim();
    })(),
  );
});

sw.addEventListener('message', (event) => {
  const type = (event.data as { type?: string } | null)?.type;
  if (type === 'janus:skip-waiting') {
    void sw.skipWaiting();
  } else if (type === 'janus:clear-caches') {
    // Sign-out. The caches hold the build's own files only, never anything
    // a person did; they are dropped anyway and the shell fetched fresh.
    event.waitUntil(
      (async () => {
        for (const name of await caches.keys()) if (name.startsWith(CACHE_PREFIX)) await caches.delete(name);
        await fillCache().catch(() => undefined);
      })(),
    );
  }
});

async function fromNetworkOrShell(request: Request): Promise<Response> {
  try {
    return await fetch(request);
  } catch {
    const shell = await caches.match(SHELL_URL, { cacheName: CACHE });
    if (shell) return shell;
    return new Response(offlinePage(new URL(request.url).pathname), {
      status: 503,
      headers: { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' },
    });
  }
}

async function fromCacheOrNetwork(request: Request): Promise<Response> {
  // Any Janus cache: an open page of the previous build still finds its files.
  const cached = await caches.match(request, { ignoreSearch: true });
  if (cached) return cached;
  const response = await fetch(request);
  if (isCacheableResponse(response)) {
    const copy = response.clone();
    void caches.open(CACHE).then((cache) => cache.put(request, copy));
  }
  return response;
}

sw.addEventListener('fetch', (event) => {
  const { request } = event;
  const route = routeRequest(
    {
      method: request.method,
      url: request.url,
      mode: request.mode,
      accept: request.headers.get('accept'),
      range: request.headers.get('range'),
    },
    sw.location.origin,
    PRECACHED,
  );
  if (route === 'navigate') event.respondWith(fromNetworkOrShell(request));
  else if (route === 'asset') event.respondWith(fromCacheOrNetwork(request));
  // passthrough: no respondWith, the browser handles it as if there were no worker.
});
