import { describe, expect, it } from 'vitest';
import { ERROR_CATALOG, GLOSSARY, PAGES, pageBySlug } from './content';
import openapi from '../../../public/openapi.json';

/**
 * Every error the gateway can originate must be documented, because each error
 * surface in the app deep-links to `/docs/api/errors#<code>`. A code with no
 * entry produces a dead link at the exact moment a user is confused.
 */
const CODES_EMITTED_BY_GATEWAY = [
  'policy.quota_exceeded',
  'policy.user_disabled',
  'policy.model_not_granted',
  'policy.endpoint_blocked',
  'policy.token_invalid',
  'policy.rate_limit',
  'policy.voice_limit',
  'policy.voice_event_refused',
  'policy.security_blocked',
  'policy.response_too_large',
  'policy.service_token_scope',
  'policy.service_token_expired',
  'policy.managed_model_unavailable',
  'policy.managed_model_fallback_exhausted',
  'policy.subscription_reauth_required',
  'license.required',
  'license.feature_not_licensed',
  'license.seats_exhausted',
  'license.node_limit',
  'audit.write_failed',
  'not_found_error',
  'upstream.unavailable',
  'upstream.rate_limit',
  'upstream.stream_interrupted',
  'request.stopped',
  'invalid_request_error',
  'authentication_error',
  'permission_error',
  'server_error',
];

describe('error catalog', () => {
  it('documents every code the gateway emits', () => {
    const documented = new Set(ERROR_CATALOG.map((entry) => entry.code));
    for (const code of CODES_EMITTED_BY_GATEWAY) {
      expect(documented.has(code), `missing documentation for ${code}`).toBe(true);
    }
  });

  it('gives every entry an actionable next step and a plausible status', () => {
    for (const entry of ERROR_CATALOG) {
      expect(entry.action.length, `${entry.code} has no action`).toBeGreaterThan(20);
      expect(entry.when.length, `${entry.code} has no cause`).toBeGreaterThan(20);
      expect(entry.status).toBeGreaterThanOrEqual(400);
      expect(entry.status).toBeLessThan(600);
    }
  });

  it('names every documented code on the Troubleshooting page', () => {
    const page = pageBySlug('troubleshooting');
    const text = (page?.sections ?? []).map((section) => section.body.join(' ')).join(' ');
    for (const entry of ERROR_CATALOG) {
      expect(text.includes(`\`${entry.code}\``), `troubleshooting does not mention ${entry.code}`).toBe(true);
    }
  });

  it('uses unique anchors so deep links resolve to one section', () => {
    const codes = ERROR_CATALOG.flatMap((entry) => [entry.code, ...(entry.codes ?? []).map((c) => c.code)]);
    expect(new Set(codes).size).toBe(codes.length);
  });
});

describe('pricing tables', () => {
  it('ships one table per billing model, each row matching its columns', () => {
    const page = pageBySlug('admin/pricing');
    expect(page?.group).toBe('Admin guide');
    const tables = (page?.sections ?? []).flatMap((section) => (section.pricing ? [section.pricing] : []));
    expect(tables.map((table) => table.variant)).toEqual(['tokens', 'voice', 'image', 'transcription', 'realtime']);
    for (const table of tables) {
      const bodies = table.tabs ? table.tabs.map((tab) => tab.rows) : [table.rows ?? []];
      expect(bodies.length, `${table.caption} has no rows`).toBeGreaterThan(0);
      for (const rows of bodies) {
        expect(rows.length).toBeGreaterThan(0);
        for (const row of rows) {
          expect(row.cells.length, `${table.caption}: "${row.cells[0]}" has ${row.cells.length} cells`).toBe(
            table.columns.length,
          );
          if (row.highlight !== undefined) expect(row.highlight).toBeLessThan(row.cells.length);
        }
        // A sub-row (blank model cell) must follow a row of the same group.
        rows.forEach((row, index) => {
          if (row.group && !row.cells[0]) expect(rows[index - 1]?.group).toBe(row.group);
        });
      }
    }
  });
});

describe('documentation pages', () => {
  it('resolves every page by its slug', () => {
    for (const page of PAGES) {
      expect(pageBySlug(page.slug)?.title).toBe(page.title);
    }
    expect(pageBySlug('does-not-exist')).toBeUndefined();
  });

  it('gives every page a summary and at least one section with prose', () => {
    for (const page of PAGES) {
      expect(page.summary.length, `${page.slug} has no summary`).toBeGreaterThan(10);
      expect(page.sections.length, `${page.slug} has no sections`).toBeGreaterThan(0);
      for (const section of page.sections) {
        expect(section.body.length, `${page.slug}/${section.heading} is empty`).toBeGreaterThan(0);
      }
    }
  });

  it('covers the quick start and both admin-critical runbooks', () => {
    const slugs = PAGES.map((page) => page.slug);
    expect(slugs).toContain('getting-started');
    expect(slugs).toContain('admin/upstreams');
    expect(slugs).toContain('admin/operations');
    expect(slugs).toContain('troubleshooting');
  });

  it('ships the reference set: API reference, endpoints, environment, FAQ, changelog, and legal notices', () => {
    const slugs = PAGES.map((page) => page.slug);
    for (const required of [
      'reference/api',
      'reference/proxy-endpoints',
      'reference/environment',
      'faq',
      'changelog',
      'legal/notices',
    ]) {
      expect(slugs, `missing documentation page ${required}`).toContain(required);
    }
    // The API reference must point readers at the downloadable spec.
    expect(JSON.stringify(pageBySlug('reference/api'))).toContain('/openapi.json');
  });

  it('documents every divergence from the locked decision record', () => {
    const page = pageBySlug('reference/divergences');
    expect(page, 'reference/divergences page is missing').toBeDefined();
    const text = JSON.stringify(page);
    for (const topic of ['TimescaleDB', 'Redis', 'OTLP', 'SQLite', 'JANUS_DEV_AUTH']) {
      expect(text, `divergence page does not cover ${topic}`).toContain(topic);
    }
  });
});

describe('openapi document', () => {
  it('is OpenAPI 3.1 with the three surfaces represented', () => {
    expect(openapi.openapi.startsWith('3.1')).toBe(true);
    expect(openapi.info.title.length).toBeGreaterThan(5);
    const paths = Object.keys(openapi.paths);
    expect(paths.length).toBeGreaterThan(20);
    expect(paths.some((p) => p.startsWith('/v1/'))).toBe(true);
    expect(paths.some((p) => p.startsWith('/api/v1/') && !p.startsWith('/api/v1/admin'))).toBe(true);
    expect(paths.some((p) => p.startsWith('/api/v1/admin/'))).toBe(true);
    expect(paths).toContain('/v1/chat/completions');
    expect(paths).toContain('/v1/models');
  });

  it('declares both authentication schemes', () => {
    const schemes = openapi.components.securitySchemes;
    expect(schemes.bearerToken.type).toBe('http');
    expect(schemes.sessionCookie.name).toBe('janus_session');
  });

  it('keeps quota enums in step with the documented values', () => {
    const quota = openapi.components.schemas.QuotaInput.properties;
    expect(quota.metric.enum).toEqual([
      'tokens_in',
      'tokens_out',
      'cost_usd',
      'requests',
      'image_count',
      'image_cost_usd',
      'video_count',
      'video_minutes',
      'video_cost_usd',
      'sound_count',
      'sound_minutes',
      'sound_cost_usd',
      'transcription_minutes',
      'transcription_cost_usd',
    ]);
    expect(quota.window.enum).toEqual(['daily', 'weekly', 'monthly', 'rolling_24h', 'rolling_7d', 'rolling_30d']);
  });
});

describe('glossary', () => {
  it('defines the vocabulary the UI uses without explanation', () => {
    const terms = GLOSSARY.map((entry) => entry.term.toLowerCase());
    for (const required of ['adapter', 'upstream', 'grant', 'rate card', 'modality', 'cached tokens']) {
      expect(terms, `glossary is missing "${required}"`).toContain(required);
    }
  });
});

describe('troubleshooting page', () => {
  it('covers every gateway-originated code, symptom first', () => {
    const page = pageBySlug('troubleshooting');
    const headings = (page?.sections ?? []).map((section) => section.heading);
    expect(headings).toEqual(
      expect.arrayContaining([
        'Start with the error code',
        'I got a 401: my key is not accepted',
        'I got a 403: I am not allowed',
        'I got a 429: too many requests or quota used up',
        'I got a 5xx: the model did not answer',
        'My stream stopped early',
      ]),
    );
    for (const code of CODES_EMITTED_BY_GATEWAY) {
      const text = (page?.sections ?? []).map((section) => section.body.join(' ')).join(' ');
      expect(text, `troubleshooting is missing ${code}`).toContain(`\`${code}\``);
    }
  });
});

describe('self-hosted engines page', () => {
  it('has the Custom engines section the model builder links to (#custom-engines)', () => {
    const page = pageBySlug('admin/self-hosted-engines');
    const headings = (page?.sections ?? []).map((section) => section.heading);
    expect(headings).toEqual(expect.arrayContaining(['Custom engines', 'Custom engine jobs', 'Custom engine security']));
    const custom = page?.sections.find((section) => section.heading === 'Custom engines');
    const text = custom?.body.join(' ') ?? '';
    for (const label of ['Add model', 'Engine model name', 'Fill from a curl command', 'Paste an example answer', 'Run test']) {
      expect(text, `docs should name "${label}"`).toContain(label);
    }
    expect(text).toContain(
      'What works today: every kind of work the builder offers: chat, image, image edit, video, speech, transcription, embeddings and reranking.',
    );
    expect(text).not.toContain('coming soon');
    for (const label of ['A list of vectors', 'A list of scores', 'Where each score is', 'One text per call']) {
      expect(text, `docs should name "${label}"`).toContain(label);
    }
  });

  it('has a working example template for each phase 2 kind of work', () => {
    const page = pageBySlug('admin/self-hosted-engines');
    const examples: [string, string, string][] = [
      ['Custom engine speech', 'speech', '/api/tts'],
      ['Custom engine transcription', 'transcribe', '/api/stt'],
      ['Custom engine embeddings', 'embed', '/api/embed'],
      ['Custom engine reranking', 'rerank', '/api/rank'],
    ];
    for (const [heading, op, path] of examples) {
      const section = page?.sections.find((s) => s.heading === heading);
      expect(section?.code?.language, heading).toBe('json');
      const template = JSON.parse(section?.code?.code ?? '{}') as {
        operations: Record<string, { request: { path: string }; response: { mode: string; result: Record<string, string> } }>;
      };
      expect(Object.keys(template.operations)).toEqual([op]);
      expect(template.operations[op]?.request.path).toBe(path);
      expect(template.operations[op]?.response.mode).toBe('sync');
    }
    const rerank = page?.sections.find((s) => s.heading === 'Custom engine reranking');
    const result = (JSON.parse(rerank?.code?.code ?? '{}') as { operations: { rerank: { response: { result: unknown } } } })
      .operations.rerank.response.result;
    expect(result).toEqual({ type: 'scores', path: '$.ranking', index: '$.doc', score: '$.s' });
  });

  it('documents chat: streaming, no tools, images only when declared, estimated usage, and two examples', () => {
    const page = pageBySlug('admin/self-hosted-engines');
    const chat = page?.sections.find((s) => s.heading === 'Custom engine chat');
    const text = chat?.body.join(' ') ?? '';
    for (const label of [
      'Where the reply is',
      'Where each new piece of text is',
      'Where the last-event flag is',
      'The engine only streams',
      'Tool calling is not supported',
      'only when Goes in has Image',
      'Janus estimates them',
      'Conversation format',
    ]) {
      expect(text, `chat docs should name "${label}"`).toContain(label);
    }
    type ChatTemplate = {
      operations: Record<
        string,
        {
          request: { path: string; body: Record<string, string> };
          response: { result: { type: string; path: string }; finish: string; finish_map: Record<string, string> };
          usage?: Record<string, string>;
          stream: Record<string, unknown>;
        }
      >;
    };
    const ndjson = (JSON.parse(chat?.code?.code ?? '{}') as ChatTemplate).operations.chat;
    expect(ndjson?.request).toMatchObject({
      path: '/api/complete',
      body: { prompt: '{{prompt_text}}', max_new: '{{max_tokens}}' },
    });
    expect(ndjson?.response.result).toEqual({ type: 'text', path: '$.output.text' });
    expect(ndjson?.response.finish_map).toEqual({ eos: 'stop', max_len: 'length' });
    expect(ndjson?.usage).toEqual({ prompt_tokens: '$.counts.in', completion_tokens: '$.counts.out' });
    expect(ndjson?.stream).toMatchObject({ format: 'ndjson', body: { stream: true }, delta: '$.piece', done_path: '$.done' });
    const sse = page?.sections.find((s) => s.heading === 'Custom engine chat over server-sent events');
    const sseChat = (JSON.parse(sse?.code?.code ?? '{}') as ChatTemplate).operations.chat;
    expect(sseChat?.stream).toMatchObject({
      format: 'sse',
      path: '/api/complete_sse',
      delta: '$.token.text',
      finish: '$.details.finish',
    });
  });
});
