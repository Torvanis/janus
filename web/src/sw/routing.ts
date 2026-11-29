/**
 * What the service worker (sw.ts) may do with a request: the rules as pure
 * functions so they are tested without a browser.
 *
 * The worker keeps the app shell only: the built page, its fingerprinted
 * scripts and styles, the icons and the manifest. It never stores anything a
 * person did or saw: no API answer, no gateway (/v1) traffic, no sign-in
 * step, no file or attachment, no stream, nothing sent with a cookie set,
 * nothing that is not a plain GET. Those requests are not even intercepted:
 * the browser handles them exactly as it would without a worker.
 */

/** Every cache the worker owns starts with this; sign-out deletes them all. */
export const CACHE_PREFIX = 'janus-shell-';

/** The cache key the cached app page is stored under. */
export const SHELL_URL = '/index.html';

/** How the worker handles one request. */
export type RequestRoute =
  /** A page load: network first, the cached shell when offline. */
  | 'navigate'
  /** A file of the app itself: cache first, network otherwise. */
  | 'asset'
  /** Not the worker's business: the browser handles it as usual. */
  | 'passthrough';

export interface RequestFacts {
  method: string;
  url: string;
  /** Request.mode: 'navigate' for a page load. */
  mode: string;
  /** The Accept header, if any. */
  accept?: string | null;
  /** The Range header, if any (media players ask for byte ranges). */
  range?: string | null;
}

// Server paths that are never the app shell, whatever the request looks like.
const NEVER_PREFIXES = [
  '/api/', // application API (and /api/hello)
  '/v1/', // the gateway: model traffic, generated media (/v1/media)
  '/v1beta/',
  '/v1alpha/',
  '/auth/', // sign-in, SSO/OIDC callbacks, sign-out
  '/oauth',
  '/oidc',
  '/saml',
  '/sso',
  '/scim/',
  '/csp-report',
  '/chat/preview-frame', // has a policy of its own
  '/healthz',
  '/readyz',
  '/metrics',
  '/inspect-proxy/',
  '/.well-known/',
  '/media/',
  '/files/',
  '/download',
];

const NEVER_EXACT = new Set(['/api', '/v1', '/v1beta', '/v1alpha', '/auth', '/scim']);

// Anything that looks like a file, a download or a stream, wherever it lives.
const NEVER_PATTERNS = [/\/attachments?\//, /\/stream(s|ing)?(\/|$)/, /\/events(\/|$)/, /\/export(\/|$)/, /\.csv$/i];

/** True for a path the worker must never answer from or write to a cache. */
export function isNeverCached(pathname: string): boolean {
  const path = pathname.toLowerCase();
  if (NEVER_EXACT.has(path)) return true;
  if (NEVER_PREFIXES.some((prefix) => path.startsWith(prefix))) return true;
  return NEVER_PATTERNS.some((pattern) => pattern.test(path));
}

/** The app's own files that may be cached once fetched: fingerprinted bundles and icons. */
function isAppFile(pathname: string, precached: ReadonlySet<string>): boolean {
  return precached.has(pathname) || pathname.startsWith('/assets/') || pathname.startsWith('/icons/');
}

/** Decides how the worker handles a request. */
export function routeRequest(req: RequestFacts, origin: string, precached: ReadonlySet<string>): RequestRoute {
  if (req.method.toUpperCase() !== 'GET') return 'passthrough';
  let url: URL;
  try {
    url = new URL(req.url);
  } catch {
    return 'passthrough';
  }
  if (url.origin !== origin) return 'passthrough';
  if (isNeverCached(url.pathname)) return 'passthrough';
  if (req.accept?.includes('text/event-stream')) return 'passthrough';
  if (req.range) return 'passthrough';
  if (req.mode === 'navigate') return 'navigate';
  if (isAppFile(url.pathname, precached)) return 'asset';
  return 'passthrough';
}

export interface ResponseFacts {
  status: number;
  /** Response.type: 'basic' for a same-origin answer. */
  type: string;
  headers: { get(name: string): string | null };
}

/**
 * Whether a response may be written to the cache: a plain, complete,
 * same-origin 200 that sets no cookie, is not marked private or no-store,
 * and is not a stream.
 */
export function isCacheableResponse(res: ResponseFacts): boolean {
  if (res.status !== 200 || res.type !== 'basic') return false;
  if (res.headers.get('set-cookie')) return false;
  const cacheControl = (res.headers.get('cache-control') ?? '').toLowerCase();
  if (cacheControl.includes('no-store') || cacheControl.includes('private')) return false;
  const type = (res.headers.get('content-type') ?? '').toLowerCase();
  if (type.includes('text/event-stream')) return false;
  return true;
}

/** The cache for one build. */
export function cacheNameFor(build: string): string {
  return CACHE_PREFIX + build;
}

/** Caches from other builds, to delete once this build is in charge. */
export function staleCaches(names: readonly string[], current: string): string[] {
  return names.filter((name) => name.startsWith(CACHE_PREFIX) && name !== current);
}

/** The page shown when there is no connection and no cached shell yet. */
export function offlinePage(retryPath: string): string {
  const href = retryPath.startsWith('/') && !retryPath.startsWith('//') ? retryPath : '/';
  const escaped = href.replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);
  return `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover"><meta name="color-scheme" content="dark light"><title>Janus — offline</title><style>
body{margin:0;min-height:100dvh;display:grid;place-items:center;font:16px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;background:#08090f;color:#e7e9f3;padding:24px;box-sizing:border-box;text-align:center}
@media (prefers-color-scheme: light){body{background:#f7f8fc;color:#141622}}
h1{font-size:20px;font-weight:600;margin:0 0 8px}p{margin:0 0 20px;opacity:.8}
a{display:inline-flex;align-items:center;justify-content:center;min-height:44px;padding:0 20px;border-radius:10px;background:#5b63f0;color:#fff;text-decoration:none;font-weight:600}
</style></head><body><main><h1>You're offline.</h1><p>Janus needs a connection.</p><a href="${escaped}">Try again</a></main></body></html>`;
}
