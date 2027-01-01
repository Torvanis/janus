/**
 * Typed client for the Janus application API.
 *
 * Every failure is normalized into ApiError so views can render the gateway's
 * human-readable message and error code instead of a raw status or stack trace.
 */

import { markForegroundRequest, personActive } from './activity';

export interface ApiErrorPayload {
  message: string;
  code: string;
  type: string;
  param?: string;
  reason?: string;
  retry_after?: number;
  reset_at?: string;
  request_id?: string;
  docs_url?: string;
}

export class ApiError extends Error {
  readonly status: number;
  readonly payload: ApiErrorPayload;

  constructor(status: number, payload: ApiErrorPayload) {
    super(payload.message);
    this.name = 'ApiError';
    this.status = status;
    this.payload = payload;
  }

  get code(): string {
    return this.payload.code;
  }

  /** True when the caller simply needs to sign in again. */
  get isUnauthenticated(): boolean {
    return this.status === 401;
  }

  get isForbidden(): boolean {
    return this.status === 403;
  }
}

export function readCookie(name: string): string {
  const match = document.cookie.split('; ').find((row) => row.startsWith(`${name}=`));
  return match ? decodeURIComponent(match.slice(name.length + 1)) : '';
}

/** The CSRF header every mutating app-API call must carry (double-submit cookie). */
export function csrfHeaders(): Record<string, string> {
  const csrf = readCookie('janus_csrf');
  return csrf ? { 'X-Janus-CSRF': csrf } : {};
}

type Method = 'GET' | 'POST' | 'PATCH' | 'PUT' | 'DELETE';

interface RequestOptions {
  /** Give up after this long with a "did not answer" error instead of waiting forever. */
  timeoutMs?: number;
  /** Abort the request (a superseded preview); the abort error is rethrown as is. */
  signal?: AbortSignal;
  /** Query parameters of a GET. */
  params?: Record<string, string>;
}

function requestSignal(opts: RequestOptions): AbortSignal | undefined {
  const timeout = opts.timeoutMs ? AbortSignal.timeout(opts.timeoutMs) : undefined;
  if (!opts.signal || !timeout) return opts.signal ?? timeout;
  const both = new AbortController();
  for (const s of [opts.signal, timeout]) {
    if (s.aborted) both.abort(s.reason);
    else s.addEventListener('abort', () => both.abort(s.reason), { once: true });
  }
  return both.signal;
}

async function request<T>(method: Method, path: string, body?: unknown, opts: RequestOptions = {}): Promise<T> {
  const headers: Record<string, string> = { Accept: 'application/json' };
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
  }
  if (method !== 'GET') {
    // Double-submit CSRF: the cookie is readable, the header is not forgeable
    // cross-origin. Bearer-token callers do not need this.
    Object.assign(headers, csrfHeaders());
  }
  if (method === 'POST' && path.startsWith('/api/v1/chat/')) {
    // The date where the person is, for the chat model.
    headers['X-Janus-Time-Zone'] = Intl.DateTimeFormat().resolvedOptions().timeZone ?? '';
  }
  if (method === 'GET' && !personActive()) {
    // The app refreshing by itself: not activity for the idle sign-out.
    headers['X-Janus-Activity'] = 'background';
  } else {
    markForegroundRequest();
  }

  let response: Response;
  try {
    response = await fetch(path, {
      method,
      headers,
      credentials: 'same-origin',
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: requestSignal(opts),
    });
  } catch (error) {
    if (opts.signal?.aborted) throw error;
    // By name: the abort reason is a DOMException, whose class differs
    // between the browser, jsdom and Node.
    if ((error as { name?: string } | null)?.name === 'TimeoutError') {
      throw new ApiError(0, {
        message: `The gateway did not answer within ${Math.round((opts.timeoutMs ?? 0) / 1000)} seconds.`,
        code: 'timeout',
        type: 'server_error',
      });
    }
    throw new ApiError(0, {
      message: 'The gateway could not be reached. Check your connection — Janus will retry automatically.',
      code: 'network_error',
      type: 'server_error',
    });
  }

  if (response.status === 204) {
    return undefined as T;
  }

  const parsed = readJson(await response.text());
  if (!response.ok) throw refusal(response.status, parsed);
  return parsed as T;
}

function readJson(text: string): unknown {
  try {
    return text ? JSON.parse(text) : null;
  } catch {
    return null;
  }
}

function refusal(status: number, parsed: unknown): ApiError {
  const envelope = (parsed as { error?: ApiErrorPayload } | null)?.error;
  return new ApiError(
    status,
    envelope ?? {
      message: `The gateway returned an unexpected response (HTTP ${status}).`,
      code: 'server_error',
      type: 'server_error',
    },
  );
}

/**
 * Posts and hands over the answer line by line as it comes: one JSON object a
 * line. A refusal is thrown as an ApiError, like everywhere else.
 */
export async function postLines<T>(path: string, body: unknown, signal: AbortSignal, onLine: (line: T) => void): Promise<void> {
  markForegroundRequest();
  const response = await fetch(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', ...csrfHeaders() },
    credentials: 'same-origin',
    body: JSON.stringify(body),
    signal,
  });
  if (!response.ok || !response.body) throw refusal(response.status, readJson(await response.text()));
  const reader = response.body.getReader();
  const text = new TextDecoder();
  let rest = '';
  for (;;) {
    const { done, value } = await reader.read();
    if (done) return;
    const lines = (rest + text.decode(value, { stream: true })).split('\n');
    rest = lines.pop() ?? '';
    for (const line of lines) if (line) onLine(JSON.parse(line) as T);
  }
}

export const api = {
  get: <T>(path: string, opts?: RequestOptions) => request<T>('GET', path + qs(opts?.params ?? {}), undefined, opts),
  post: <T>(path: string, body?: unknown) => request<T>('POST', path, body ?? {}),
  patch: <T>(path: string, body?: unknown) => request<T>('PATCH', path, body ?? {}),
  put: <T>(path: string, body?: unknown) => request<T>('PUT', path, body ?? {}),
  del: <T>(path: string) => request<T>('DELETE', path),
};

/** Builds a query string, omitting empty values so URLs stay readable. */
export function qs(params: Record<string, string | number | undefined | null>): string {
  const search = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if (value !== undefined && value !== null && value !== '') {
      search.set(key, String(value));
    }
  }
  const encoded = search.toString();
  return encoded ? `?${encoded}` : '';
}
