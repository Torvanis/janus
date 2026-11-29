/**
 * Administration → AI subscription tools: status (on, off, needs
 * attention), 30-day activity with "Not reported" tokens, the filtered call
 * list, and the device-setup generators.
 */
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import AdminRoutes from './AdminRoutes';
import { api } from '../../lib/api';
import { ToastProvider } from '../../components/ui';
import type { InspectProxyStatus, InspectProxySummary, ToolHooksStatus } from '../../lib/types';

vi.mock('../../app/session', () => ({
  useSession: () => ({ me: { id: 'me', role: 'admin' }, refresh: vi.fn() }),
  useMe: () => ({ id: 'me', role: 'admin' }),
  useLocalOnly: () => false,
  useLicensed: () => true,
  useDefaultMetric: () => 'tokens',
}));
vi.mock('../../lib/api', async (original) => ({
  ...(await original<typeof import('../../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() },
}));

const CA = {
  kind: 'root' as const,
  subject: 'CN=Acme Proxy Root',
  issuer: 'CN=Acme Proxy Root',
  not_after: '2027-06-01T00:00:00Z',
  sha256: 'AA:BB:CC:DD',
  days_left: 200,
  download_url: 'https://janus.example.com/inspect-proxy/ca.pem',
  root_configured: true,
  root_signs_intermediate: true,
  warnings: [],
};
let status: InspectProxyStatus;
const tally = {
  requests: 0,
  blocked: 0,
  errors: 0,
  usage_reported: 0,
  tokens_in: 0,
  tokens_out: 0,
  tokens_cached: 0,
  tokens_cache_write: 0,
  last_seen: '',
};
let summary: InspectProxySummary;
let eventsCalls: string[];
let hooks: ToolHooksStatus;
let hookCalls: string[];

beforeEach(() => {
  status = {
    enabled: true,
    listen_addr: ':3128',
    public_addr: 'janus-proxy.example.com:3128',
    decrypted_hosts: ['api.anthropic.com', 'api.openai.com'],
    unknown_hosts: 'tunnel',
    fail_mode: 'closed',
    expiry_warning_days: 30,
    ca: CA,
  };
  summary = {
    since: '2026-10-20T00:00:00Z',
    totals: { ...tally, requests: 5, blocked: 2, usage_reported: 0 },
    people: 2,
    by_person: [
      { ...tally, key: 'u1', name: 'Pat Lee', email: 'pat@example.com', requests: 3, blocked: 1 },
      {
        ...tally,
        key: 'u2',
        name: 'Sam Roe',
        email: 'sam@example.com',
        requests: 2,
        blocked: 1,
        usage_reported: 1,
        tokens_in: 1200,
        tokens_out: 80,
      },
    ],
    by_provider: [{ ...tally, key: 'anthropic', requests: 5 }],
    by_client_app: [{ ...tally, key: 'claude-code', requests: 5 }],
    blocked_by_reason: [
      { reason: 'subscription_tools_blocked', count: 1 },
      { reason: 'secrets', count: 1 },
    ],
  };
  eventsCalls = [];
  hookCalls = [];
  hooks = {
    endpoints: {
      'claude-code': 'https://janus.example.com/api/v1/hooks/claude-code',
      codex: 'https://janus.example.com/api/v1/hooks/codex',
    },
    public_url: 'https://janus.example.com',
    fail_mode: 'closed',
    since: '2026-10-20T00:00:00Z',
    tools: [{ tool: 'claude-code', calls: 12, blocked: 2, errors: 0, people: 3, last_seen: new Date().toISOString() }],
  };
  vi.mocked(api.get).mockImplementation(async (url) => {
    if (url === '/api/v1/admin/tool-hooks/status') return hooks as never;
    if (url.startsWith('/api/v1/admin/tool-hooks/events')) {
      hookCalls.push(url);
      return {
        events: [
          {
            id: 'h1',
            created_at: '2026-11-19T10:00:00Z',
            user_id: 'u1',
            user_name: 'Pat Lee',
            user_email: 'pat@example.com',
            tool: 'claude-code',
            event: 'PreToolUse',
            session_id: 's1',
            cwd: '/w',
            tool_name: 'Bash',
            decision: 'block',
            policy_reason: 'secrets',
            latency_ms: 14,
            client_user_agent: 'axios/1.15.2',
          },
        ],
        total: 1,
        limit: 50,
        offset: 0,
      } as never;
    }
    if (url === '/api/v1/admin/inspect-proxy/status') return status as never;
    if (url === '/api/v1/admin/inspect-proxy/summary') return { enabled: status.enabled, summary } as never;
    if (url.startsWith('/api/v1/admin/inspect-proxy/events')) {
      eventsCalls.push(url);
      return {
        events: [
          {
            id: 'e1',
            created_at: '2026-11-19T10:00:00Z',
            user_id: 'u1',
            user_name: 'Pat Lee',
            user_email: 'pat@example.com',
            host: 'api.anthropic.com',
            path: '/v1/messages',
            provider: 'anthropic',
            client_app: 'claude-code',
            requested_model: 'claude-sonnet-4-5',
            http_status: 451,
            decision: 'block',
            policy_reason: 'secrets',
            usage_reported: false,
            tokens_in: 0,
            tokens_out: 0,
            tokens_cached: 0,
            tokens_cache_write_5m: 0,
            tokens_cache_write_1h: 0,
          },
        ],
        total: 1,
        limit: 50,
        offset: 0,
      } as never;
    }
    throw new Error(`Unexpected GET ${url}`);
  });
});
afterEach(() => {
  cleanup();
  vi.resetAllMocks();
});

function mount(path: string) {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <ToastProvider>
        <MemoryRouter initialEntries={[path]}>
          <Routes>
            <Route path="/admin/*" element={<AdminRoutes />} />
          </Routes>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

it('shows the read-only proxy setup and the certificate people install', async () => {
  mount('/admin/subscription-tools');
  await screen.findByRole('heading', { name: 'AI subscription tools', level: 1 });
  const settings = await screen.findByLabelText('Proxy settings');
  expect(within(settings).getByText('janus-proxy.example.com:3128')).toBeTruthy();
  expect(within(settings).getByText('api.anthropic.com')).toBeTruthy();
  expect(within(settings).getByText('Block the request')).toBeTruthy();
  expect(screen.getByText('On')).toBeTruthy();
  expect(screen.getByText('AA:BB:CC:DD')).toBeTruthy();
  expect(screen.getByText(/These settings come from the server environment/)).toBeTruthy();
  expect(screen.getByRole('link', { name: 'People → Groups' }).getAttribute('href')).toBe('/admin/users?tab=groups');
});

it('says what needs attention: a root that did not sign, and expiry within 30 days', async () => {
  status.ca = {
    ...CA,
    days_left: 12,
    root_signs_intermediate: false,
    warnings: ['The JANUS_INSPECT_PROXY_CA_ROOT certificate did not sign the intermediate.'],
  };
  mount('/admin/subscription-tools');
  await screen.findByText('On, needs attention');
  const alert = screen.getAllByRole('alert').find((a) => a.textContent?.includes('did not sign'));
  expect(alert?.textContent).toContain('expires in 12 days');
  expect(screen.getByText('Expires in 12 days')).toBeTruthy();
});

it('explains how to turn the proxy on when it is off', async () => {
  status = { enabled: false };
  mount('/admin/subscription-tools');
  await screen.findByText('The inspecting proxy is off');
  expect(screen.getByText(/set JANUS_INSPECT_PROXY_ADDR/)).toBeTruthy();
});

it('reports 30 days of activity and never shows unknown tokens as 0', async () => {
  mount('/admin/subscription-tools');
  await screen.findByText('Last 30 days');
  const byPerson = screen.getByRole('region', { name: 'By person' });
  const pat = within(byPerson).getByRole('row', { name: /Pat Lee/ });
  expect(within(pat).getAllByText('Not reported')).toHaveLength(3);
  const sam = within(byPerson).getByRole('row', { name: /Sam Roe/ });
  expect(within(sam).getByText('1,200')).toBeTruthy();
  expect(within(screen.getByRole('region', { name: 'By tool' })).getByText('Claude Code')).toBeTruthy();
  const reasons = screen.getByRole('region', { name: 'Blocked by reason' });
  expect(within(reasons).getByText('Turned off for their group')).toBeTruthy();
  expect(screen.getByText('Usage reported on 0 of 5 calls')).toBeTruthy();
});

it('agrees counts with their nouns: 1 person, 1 call, 1 day', async () => {
  summary.people = 1;
  summary.totals = { ...summary.totals, requests: 1, errors: 1, usage_reported: 1 };
  status.ca = { ...CA, days_left: 1 };
  mount('/admin/subscription-tools');
  await screen.findByText('Last 30 days');
  expect(screen.getByText('1 person')).toBeTruthy();
  expect(screen.queryByText('1 people')).toBeNull();
  expect(screen.getByText('1 check failed')).toBeTruthy();
  expect(screen.getByText('Usage reported on 1 of 1 call')).toBeTruthy();
  expect(screen.getByText('Expires in 1 day')).toBeTruthy();
});

it('keeps the plural for other counts', async () => {
  mount('/admin/subscription-tools');
  await screen.findByText('Last 30 days');
  expect(screen.getByText('2 people')).toBeTruthy();
});

it('filters the call list by person, provider and decision', async () => {
  mount('/admin/subscription-tools/activity');
  await screen.findByText('claude-sonnet-4-5');
  const row = screen.getByRole('row', { name: /claude-sonnet-4-5/ });
  expect(within(row).getByText('Blocked')).toBeTruthy();
  expect(within(row).getByText('Secrets')).toBeTruthy();
  expect(within(row).getByText('Not reported')).toBeTruthy();
  fireEvent.change(await screen.findByRole('combobox', { name: 'Person' }), { target: { value: 'u1' } });
  await waitFor(() => expect(eventsCalls.at(-1)).toBe('/api/v1/admin/inspect-proxy/events?person=u1&limit=50&offset=0'));
  fireEvent.change(screen.getByRole('combobox', { name: 'Decision' }), { target: { value: 'block' } });
  await waitFor(() =>
    expect(eventsCalls.at(-1)).toBe('/api/v1/admin/inspect-proxy/events?person=u1&decision=block&limit=50&offset=0'),
  );
  fireEvent.change(screen.getByRole('combobox', { name: 'Provider' }), { target: { value: 'anthropic' } });
  await waitFor(() =>
    expect(eventsCalls.at(-1)).toBe(
      '/api/v1/admin/inspect-proxy/events?person=u1&provider=anthropic&decision=block&limit=50&offset=0',
    ),
  );
  fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }));
  await waitFor(() => expect(eventsCalls.at(-1)).toBe('/api/v1/admin/inspect-proxy/events?limit=50&offset=0'));
});

it('generates managed settings and checks the organization ID', async () => {
  mount('/admin/subscription-tools/setup');
  fireEvent.click((await screen.findAllByRole('button', { name: 'Linux' }))[0]!);
  const codeOf = (lang: string) =>
    screen
      .getAllByText(lang)
      .map((el) => el.closest('.code-block')?.querySelector('code')?.textContent ?? '')
      .find(Boolean) ?? '';
  expect(codeOf('managed-settings.json')).toContain('"NODE_EXTRA_CA_CERTS": "/etc/janus/janus-proxy-ca.pem"');
  expect(codeOf('managed-settings.json')).not.toContain('HTTPS_PROXY');
  const org = screen.getByLabelText('Claude organization ID');
  fireEvent.change(org, { target: { value: 'not-a-uuid' } });
  expect(screen.getByText(/36 characters with dashes/)).toBeTruthy();
  expect(codeOf('managed-settings.json')).not.toContain('forceLoginOrgUUID');
  fireEvent.change(org, { target: { value: '11111111-2222-3333-4444-555555555555' } });
  expect(codeOf('managed-settings.json')).toContain('"forceLoginOrgUUID": "11111111-2222-3333-4444-555555555555"');
  fireEvent.click(screen.getByRole('checkbox', { name: /Turn off nonessential traffic/ }));
  expect(codeOf('managed-settings.json')).toContain('CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC');
  // Certificate script for the same OS, and the per-person lines with placeholders.
  const shell = screen.getAllByText('Shell').map((el) => el.closest('.code-block')?.querySelector('code')?.textContent ?? '');
  expect(shell.some((c) => c.includes("SHA256='AA:BB:CC:DD'") && c.includes('update-ca-certificates'))).toBe(true);
  expect(shell.some((c) => c.includes('export HTTPS_PROXY="http://NAME:YOUR_JANUS_KEY@janus-proxy.example.com:3128"'))).toBe(
    true,
  );
  // The person's tool checks reach Janus directly, not through the proxy.
  expect(shell.some((c) => /export NO_PROXY="[^"]+\$\{NO_PROXY:\+,\$NO_PROXY\}"/.test(c))).toBe(true);
  expect(screen.getByRole('link', { name: 'Connect a subscription tool' }).getAttribute('href')).toBe('/connect');
});

it('shows where tools send built-in checks and each tool’s last check', async () => {
  mount('/admin/subscription-tools');
  const facts = await screen.findByLabelText('Built-in check addresses');
  expect(within(facts).getByText('https://janus.example.com/api/v1/hooks/claude-code')).toBeTruthy();
  expect(within(facts).getByText('https://janus.example.com/api/v1/hooks/codex')).toBeTruthy();
  expect(within(facts).getByText('Stop the step')).toBeTruthy();
  expect(screen.getByText('In use')).toBeTruthy();
  const card = screen.getByRole('region', { name: 'Built-in tool checks' });
  const row = within(card).getByRole('row', { name: /Claude Code/ });
  expect(within(row).getByText('12')).toBeTruthy();
  expect(within(row).getByRole('link', { name: 'Claude Code' }).getAttribute('href')).toBe(
    '/admin/subscription-tools/activity?source=checks&tool=claude-code',
  );
});

it('says when no tool has sent a built-in check', async () => {
  hooks.tools = [];
  mount('/admin/subscription-tools');
  await screen.findByText('No checks yet');
  expect(screen.getByText('No tool has sent a check in the last 30 days.')).toBeTruthy();
});

it('lists built-in checks under their own source, filtered by tool and decision', async () => {
  mount('/admin/subscription-tools/activity?source=checks');
  const row = (await screen.findByText('Before a tool runs: Bash')).closest('tr')!;
  expect(within(row).getByText('Blocked')).toBeTruthy();
  expect(within(row).getByText('Secrets')).toBeTruthy();
  expect(within(row).getByText('14 ms')).toBeTruthy();
  expect(eventsCalls).toHaveLength(0);
  fireEvent.change(screen.getByRole('combobox', { name: 'Tool' }), { target: { value: 'codex' } });
  await waitFor(() => expect(hookCalls.at(-1)).toBe('/api/v1/admin/tool-hooks/events?tool=codex&limit=50&offset=0'));
  fireEvent.change(screen.getByRole('combobox', { name: 'Decision' }), { target: { value: 'block' } });
  await waitFor(() =>
    expect(hookCalls.at(-1)).toBe('/api/v1/admin/tool-hooks/events?tool=codex&decision=block&limit=50&offset=0'),
  );
  // Back to the proxy's calls.
  fireEvent.change(screen.getByRole('combobox', { name: 'Source' }), { target: { value: 'proxy' } });
  await screen.findByText('claude-sonnet-4-5');
});

function codeIn(region: HTMLElement, lang: string): string {
  return (
    within(region)
      .getAllByText(lang)
      .map((el) => el.closest('.code-block')?.querySelector('code')?.textContent ?? '')
      .find(Boolean) ?? ''
  );
}

it('generates the Claude Code built-in checks, blocking when Janus is unreachable by default', async () => {
  mount('/admin/subscription-tools/setup');
  const card = (await screen.findByRole('heading', { name: 'Built-in checks in coding tools' })).closest('section')!;
  // Command is the default: it works with a Janus on a private address.
  let json = JSON.parse(codeIn(card, 'managed-settings.json')) as Record<string, unknown>;
  const cmd = (json.hooks as Record<string, { hooks: Record<string, unknown>[] }[]>).UserPromptSubmit![0]!.hooks[0]!;
  expect(cmd.type).toBe('command');
  expect(cmd.command).toContain('https://janus.example.com/api/v1/hooks/claude-code || { echo');
  expect(json.httpHookAllowedEnvVars).toBeUndefined();
  fireEvent.click(within(card).getByRole('button', { name: 'HTTP (Janus has a public address only)' }));
  json = JSON.parse(codeIn(card, 'managed-settings.json')) as Record<string, unknown>;
  const ups = (json.hooks as Record<string, { hooks: Record<string, unknown>[] }[]>).UserPromptSubmit![0]!.hooks[0]!;
  expect(ups).toMatchObject({
    type: 'http',
    url: 'https://janus.example.com/api/v1/hooks/claude-code',
    headers: { Authorization: 'Bearer $JANUS_API_KEY' },
    allowedEnvVars: ['JANUS_API_KEY'],
    onFailure: 'block',
  });
  expect(json.httpHookAllowedEnvVars).toEqual(['JANUS_API_KEY']);
  expect(json.allowedHttpHookUrls).toEqual(['https://janus.example.com/api/v1/hooks/*']);
  expect(json.allowManagedHooksOnly).toBeUndefined();
  fireEvent.click(within(card).getByRole('checkbox', { name: /Block if Janus is unreachable/ }));
  fireEvent.click(within(card).getByRole('checkbox', { name: /Run only the checks your organization deploys/ }));
  json = JSON.parse(codeIn(card, 'managed-settings.json')) as Record<string, unknown>;
  expect(JSON.stringify(json)).toContain('"onFailure":"continue"');
  expect(json.allowManagedHooksOnly).toBe(true);
  expect(within(card).getByText(/Organization settings › Claude Code › Managed settings/)).toBeTruthy();
  // The person's key line holds a placeholder, never a key.
  fireEvent.click(within(card).getByRole('button', { name: 'Linux' }));
  expect(codeIn(card, 'Shell')).toContain('export JANUS_API_KEY="YOUR_JANUS_KEY"');
});

it('generates the Codex built-in checks, managed or as hooks.json', async () => {
  mount('/admin/subscription-tools/setup');
  const card = (await screen.findByRole('heading', { name: 'Built-in checks in coding tools' })).closest('section')!;
  fireEvent.click(within(card).getByRole('button', { name: 'Codex' }));
  const toml = codeIn(card, 'requirements.toml');
  expect(toml).toContain('[[hooks.PreToolUse.hooks]]');
  expect(toml).toContain('https://janus.example.com/api/v1/hooks/codex || { echo');
  expect(within(card).getByText(/\/etc\/codex\/requirements.toml on macOS and Linux/)).toBeTruthy();
  fireEvent.click(within(card).getByRole('button', { name: 'hooks.json' }));
  const doc = JSON.parse(codeIn(card, 'hooks.json')) as { hooks: Record<string, unknown> };
  expect(Object.keys(doc.hooks)).toEqual(['UserPromptSubmit', 'PreToolUse', 'PostToolUse']);
  expect(within(card).getByText(/review and trust these checks once/)).toBeTruthy();
});

it('generates Gemini CLI, Cursor and Copilot CLI built-in checks', async () => {
  mount('/admin/subscription-tools/setup');
  const card = (await screen.findByRole('heading', { name: 'Built-in checks in coding tools' })).closest('section')!;
  fireEvent.click(within(card).getByRole('button', { name: 'Gemini CLI' }));
  fireEvent.click(within(card).getAllByRole('button', { name: 'Linux' })[0]!);
  const gemini = JSON.parse(codeIn(card, 'settings.json')) as { hooks: Record<string, unknown> };
  expect(Object.keys(gemini.hooks)).toEqual(['BeforeAgent', 'BeforeTool', 'AfterTool']);
  expect(within(card).getByText('/etc/gemini-cli/settings.json')).toBeTruthy();
  fireEvent.click(within(card).getByRole('button', { name: 'Cursor' }));
  const cursor = JSON.parse(codeIn(card, 'hooks.json')) as { version: number; hooks: Record<string, Record<string, unknown>[]> };
  expect(cursor.version).toBe(1);
  expect(cursor.hooks.beforeShellExecution![0]!.failClosed).toBe(true);
  expect(within(card).getByText('/etc/cursor/hooks.json')).toBeTruthy();
  fireEvent.click(within(card).getByRole('button', { name: 'GitHub Copilot CLI' }));
  const copilot = codeIn(card, 'janus.json');
  expect(copilot).toContain('/api/v1/hooks/copilot?event=preToolUse');
  expect(within(card).getByText('/etc/github-copilot/policy.d/janus.json')).toBeTruthy();
});

it('offers the built-in checks even when the proxy is off', async () => {
  status = { enabled: false };
  mount('/admin/subscription-tools/setup');
  await screen.findByText('The inspecting proxy is off');
  expect(await screen.findByRole('heading', { name: 'Built-in checks in coding tools' })).toBeTruthy();
});
