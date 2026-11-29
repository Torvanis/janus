import { describe, expect, it } from 'vitest';
import {
  CACHE_PREFIX,
  cacheNameFor,
  isCacheableResponse,
  isNeverCached,
  offlinePage,
  routeRequest,
  staleCaches,
  type RequestFacts,
} from './routing';
import { SW_CACHE_PREFIX } from '../lib/pwa';

const ORIGIN = 'https://janus.example.com';
const PRECACHED = new Set([
  '/index.html',
  '/assets/index-abc.js',
  '/assets/index-abc.css',
  '/manifest.webmanifest',
  '/favicon.svg',
]);

function req(path: string, over: Partial<RequestFacts> = {}): RequestFacts {
  return { method: 'GET', url: ORIGIN + path, mode: 'cors', ...over };
}

describe('service worker routing', () => {
  it('serves page loads network-first with the shell as the offline fallback', () => {
    for (const path of ['/', '/dashboard', '/chat', '/chat/abc', '/admin/settings/general', '/requests?model=x']) {
      expect(routeRequest(req(path, { mode: 'navigate' }), ORIGIN, PRECACHED)).toBe('navigate');
    }
  });

  it('serves the app files from the cache', () => {
    for (const path of [
      '/assets/index-abc.js',
      '/assets/ChatPage-xyz.js',
      '/assets/index-abc.css',
      '/icons/icon-192.png',
      '/manifest.webmanifest',
      '/favicon.svg',
    ]) {
      expect(routeRequest(req(path, { mode: 'no-cors' }), ORIGIN, PRECACHED)).toBe('asset');
    }
  });

  it('never touches the API, the gateway, sign-in, reports, files or streams', () => {
    const never = [
      '/api/v1/me',
      '/api/v1/chat/runs/r1/events',
      '/api/v1/chat/attachments/a1/content',
      '/api/v1/requests.csv',
      '/api/v1/chat/conversations/c1/export',
      '/api/hello',
      '/v1/chat/completions',
      '/v1/models',
      '/v1/media/m1',
      '/v1beta/models/gemini:generateContent',
      '/v1alpha/x',
      '/auth/start',
      '/auth/callback/okta',
      '/auth/logout',
      '/auth/login',
      '/oauth/authorize',
      '/oidc/callback',
      '/saml/acs',
      '/scim/v2/Users',
      '/csp-report',
      '/chat/preview-frame',
      '/healthz',
      '/readyz',
      '/metrics',
      '/inspect-proxy/ca.pem',
      '/.well-known/openid-configuration',
      '/files/report.pdf',
      '/media/clip.mp4',
      '/download/x',
    ];
    for (const path of never) {
      expect(isNeverCached(path), path).toBe(true);
      // Not even page loads: an SSO redirect goes to the browser untouched.
      expect(routeRequest(req(path, { mode: 'navigate' }), ORIGIN, PRECACHED), path).toBe('passthrough');
      expect(routeRequest(req(path), ORIGIN, PRECACHED), path).toBe('passthrough');
    }
  });

  it('passes through anything that is not a plain same-origin GET', () => {
    for (const method of ['POST', 'PUT', 'PATCH', 'DELETE', 'HEAD', 'OPTIONS']) {
      expect(routeRequest(req('/assets/index-abc.js', { method }), ORIGIN, PRECACHED)).toBe('passthrough');
      expect(routeRequest(req('/dashboard', { method, mode: 'navigate' }), ORIGIN, PRECACHED)).toBe('passthrough');
    }
    expect(routeRequest({ method: 'GET', url: 'https://cdn.example.org/assets/x.js', mode: 'no-cors' }, ORIGIN, PRECACHED)).toBe(
      'passthrough',
    );
    expect(routeRequest(req('/dashboard', { accept: 'text/event-stream' }), ORIGIN, PRECACHED)).toBe('passthrough');
    expect(routeRequest(req('/assets/clip-abc.png', { range: 'bytes=0-' }), ORIGIN, PRECACHED)).toBe('passthrough');
    expect(routeRequest(req('/something-else.json'), ORIGIN, PRECACHED)).toBe('passthrough');
    expect(routeRequest(req('/openapi.json'), ORIGIN, PRECACHED)).toBe('passthrough');
    expect(routeRequest({ method: 'GET', url: 'not a url', mode: 'cors' }, ORIGIN, PRECACHED)).toBe('passthrough');
  });

  it('writes only plain same-origin 200s without cookies to the cache', () => {
    const res = (status: number, type: string, headers: Record<string, string> = {}) => ({
      status,
      type,
      headers: { get: (name: string) => headers[name.toLowerCase()] ?? null },
    });
    expect(isCacheableResponse(res(200, 'basic', { 'content-type': 'text/javascript' }))).toBe(true);
    expect(isCacheableResponse(res(200, 'basic', { 'set-cookie': 'janus_session=x' }))).toBe(false);
    expect(isCacheableResponse(res(200, 'basic', { 'cache-control': 'no-store' }))).toBe(false);
    expect(isCacheableResponse(res(200, 'basic', { 'cache-control': 'private, max-age=60' }))).toBe(false);
    expect(isCacheableResponse(res(200, 'basic', { 'content-type': 'text/event-stream' }))).toBe(false);
    expect(isCacheableResponse(res(206, 'basic'))).toBe(false);
    expect(isCacheableResponse(res(404, 'basic'))).toBe(false);
    expect(isCacheableResponse(res(200, 'opaque'))).toBe(false);
    expect(isCacheableResponse(res(200, 'cors'))).toBe(false);
  });

  it('names caches per build and drops the other builds', () => {
    const current = cacheNameFor('b2');
    expect(current).toBe('janus-shell-b2');
    expect(staleCaches(['janus-shell-b1', current, 'janus-shell-b0', 'someone-else'], current)).toEqual([
      'janus-shell-b1',
      'janus-shell-b0',
    ]);
  });

  it('shares the cache prefix with the page (sign-out clears the same caches)', () => {
    expect(SW_CACHE_PREFIX).toBe(CACHE_PREFIX);
  });

  it('offline page: calm copy, a Try again link back to the same page, no script', () => {
    const html = offlinePage('/chat/abc');
    expect(html).toContain("You're offline.");
    expect(html).toContain('Janus needs a connection.');
    expect(html).toContain('href="/chat/abc"');
    expect(html).not.toContain('<script');
    expect(offlinePage('//evil.example')).toContain('href="/"');
    expect(offlinePage('/"><img src=x>')).not.toContain('"><img');
  });
});
