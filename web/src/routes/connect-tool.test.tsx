/**
 * Connect a subscription tool: hidden behind the proxy switch, plain
 * refusal for a blocked group or Child Safety, and the three setup steps
 * plus the person's own recent calls. A key created here fills the lines;
 * otherwise a placeholder, never an existing key.
 */
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../lib/api';
import { ToastProvider } from '../components/ui';
import type { MyInspectProxy, MyToolChecks } from '../lib/types';
import { ConnectToolPage } from './ConnectTool';

vi.mock('../app/session', () => ({
  useSession: () => ({ me: { id: 'me', role: 'user', chat_available: true, teams: [] }, refresh: vi.fn() }),
  useMe: () => ({ id: 'me', role: 'user', chat_available: true, teams: [] }),
  useLocalOnly: () => false,
  useLicensed: () => true,
  useDefaultMetric: () => 'tokens',
}));
vi.mock('../lib/api', async (original) => ({
  ...(await original<typeof import('../lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() },
}));

let info: MyInspectProxy;
let checks: MyToolChecks;
beforeEach(() => {
  checks = { in_use: false, public_url: 'https://janus.example.com', endpoints: {}, recent: [] };
  Object.defineProperty(window.navigator, 'userAgent', {
    value: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0)',
    configurable: true,
  });
  info = {
    enabled: true,
    public_addr: 'janus-proxy.example.com:3128',
    public_url: 'https://janus.corp.internal',
    proxy_user: 'pat',
    access: 'allowed',
    ca: {
      kind: 'root',
      subject: 'CN=Acme Proxy Root',
      issuer: 'CN=Acme Proxy Root',
      not_after: '2027-06-01T00:00:00Z',
      sha256: 'AA:BB:CC:DD',
      days_left: 200,
      download_url: 'https://janus.example.com/inspect-proxy/ca.pem',
    },
    recent: [],
  };
  vi.mocked(api.get).mockImplementation(async (url) => {
    if (url === '/api/v1/me/inspect-proxy') return info as never;
    if (url === '/api/v1/me/tool-checks') return checks as never;
    throw new Error(`Unexpected GET ${url}`);
  });
  vi.mocked(api.post).mockImplementation(async (url) => {
    if (url === '/api/v1/tokens')
      return { token: { id: 't1', description: 'Claude Code laptop' }, value: 'janus_NEWKEY123' } as never;
    throw new Error(`Unexpected POST ${url}`);
  });
});
afterEach(() => {
  cleanup();
  vi.resetAllMocks();
});

function mount() {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <ToastProvider>
        <MemoryRouter initialEntries={['/connect']}>
          <Routes>
            <Route path="/connect" element={<ConnectToolPage />} />
          </Routes>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

const codes = () => [...document.querySelectorAll('.code-block code')].map((c) => c.textContent ?? '');

it('says it is not available while the proxy is off', async () => {
  info = { enabled: false };
  mount();
  await screen.findByText('Not available here');
  expect(screen.getByRole('link', { name: 'Open Janus Chat' }).getAttribute('href')).toBe('/chat');
  expect(screen.getByRole('link', { name: 'Use a tool with a Janus key' })).toBeTruthy();
  expect(screen.queryByText('Install the company certificate')).toBeNull();
});

it('tells a person in a blocking group plainly, with somewhere else to go', async () => {
  info.access = 'subscription_tools_blocked';
  mount();
  await screen.findByText('Turned off for you');
  expect(screen.getByText(/turned off tools signed in with your own plan for your group/)).toBeTruthy();
  expect(screen.getByRole('link', { name: 'Open Janus Chat' })).toBeTruthy();
  expect(screen.queryByText('Install the company certificate')).toBeNull();
});

it('names Child Safety when it applies', async () => {
  info.access = 'child_safety';
  mount();
  await screen.findByText(/Child Safety applies to your account/);
  expect(screen.queryByText('Set up your tool')).toBeNull();
});

it('walks through certificate, key and tool, with a placeholder until a key is created', async () => {
  mount();
  await screen.findByText('Install the company certificate');
  expect(screen.getByText('AA:BB:CC:DD')).toBeTruthy();
  // macOS guessed from the browser; the per-user script verifies the fingerprint.
  expect(codes().some((c) => c.includes("SHA256='AA:BB:CC:DD'") && c.includes('login.keychain-db'))).toBe(true);
  expect(codes().some((c) => c.includes('export HTTPS_PROXY="http://pat:YOUR_JANUS_KEY@janus-proxy.example.com:3128"'))).toBe(
    true,
  );
  expect(codes().some((c) => c.includes('NODE_EXTRA_CA_CERTS="$HOME/.janus/janus-proxy-ca.pem"'))).toBe(true);
  // Janus itself is reached directly (tool checks), added to any NO_PROXY already set.
  expect(codes().some((c) => c.includes('export NO_PROXY="janus.corp.internal${NO_PROXY:+,$NO_PROXY}"'))).toBe(true);

  // Codex reads the bundle, not the single certificate.
  fireEvent.click(screen.getByRole('button', { name: 'Codex' }));
  expect(codes().some((c) => c.includes('CODEX_CA_CERTIFICATE="$HOME/.janus/ca-bundle.pem"'))).toBe(true);

  // Certificate installed by IT: system paths, no script.
  fireEvent.click(screen.getByRole('button', { name: 'My IT team installed it' }));
  expect(screen.getByText('/Library/Application Support/Janus/janus-proxy-ca.pem')).toBeTruthy();
  expect(codes().some((c) => c.includes('CODEX_CA_CERTIFICATE="/Library/Application Support/Janus/ca-bundle.pem"'))).toBe(true);

  // Create a key here: it is filled in, once.
  fireEvent.click(screen.getByRole('button', { name: 'Create a key' }));
  const dialog = await screen.findByRole('dialog');
  fireEvent.change(within(dialog).getByPlaceholderText(/./), { target: { value: 'Claude Code laptop' } });
  fireEvent.click(within(dialog).getByRole('button', { name: /^Create/ }));
  await screen.findByText(/is filled in below/);
  await waitFor(() =>
    expect(codes().some((c) => c.includes('http://pat:janus_NEWKEY123@janus-proxy.example.com:3128'))).toBe(true),
  );
  expect(codes().some((c) => c.includes('YOUR_JANUS_KEY'))).toBe(false);
});

it('shows the person’s own recent calls so they can see it works', async () => {
  info.recent = [
    {
      id: 'e1',
      created_at: '2026-11-19T10:00:00Z',
      user_id: 'me',
      user_name: 'Pat',
      user_email: 'pat@example.com',
      host: 'api.anthropic.com',
      path: '/v1/messages',
      provider: 'anthropic',
      client_app: 'claude-cli',
      requested_model: 'claude-sonnet-4-5',
      http_status: 200,
      decision: 'allow',
      usage_reported: true,
      tokens_in: 1500,
      tokens_out: 42,
      tokens_cached: 0,
      tokens_cache_write_5m: 0,
      tokens_cache_write_1h: 0,
    },
  ];
  mount();
  const row = await screen.findByRole('row', { name: /claude-sonnet-4-5/ });
  expect(within(row).getByText('Claude Code')).toBeTruthy();
  expect(within(row).getByText('Allowed')).toBeTruthy();
  expect(within(row).getByText('1,500 in · 42 out')).toBeTruthy();
  expect(screen.queryByRole('columnheader', { name: 'Person' })).toBeNull();
});

it('explains JANUS_API_KEY for built-in checks when the organization uses them, even with the proxy off', async () => {
  info = { enabled: false };
  checks = {
    in_use: true,
    public_url: 'https://janus.example.com',
    endpoints: { 'claude-code': 'https://janus.example.com/api/v1/hooks/claude-code' },
    recent: [
      {
        id: 'h1',
        created_at: '2026-11-19T10:00:00Z',
        user_id: 'me',
        user_name: '',
        user_email: '',
        tool: 'codex',
        event: 'UserPromptSubmit',
        session_id: 's',
        cwd: '/w',
        tool_name: '',
        decision: 'allow',
        latency_ms: 9,
        client_user_agent: 'curl/8.5.0',
      },
    ],
  };
  mount();
  await screen.findByRole('heading', { name: 'Built-in checks in your coding tools' });
  expect(screen.queryByText('Not available here')).toBeNull();
  expect(codes().some((c) => c.includes('export JANUS_API_KEY="YOUR_JANUS_KEY"'))).toBe(true);
  expect(screen.getByRole('row', { name: /Prompt/ })).toBeTruthy();
  // Creating a key fills it in.
  fireEvent.click(screen.getByRole('button', { name: 'Create a key' }));
  const dialog = await screen.findByRole('dialog');
  fireEvent.change(within(dialog).getAllByRole('textbox')[0]!, { target: { value: 'Claude Code laptop' } });
  fireEvent.click(within(dialog).getByRole('button', { name: /Create/ }));
  await waitFor(() => expect(codes().some((c) => c.includes('export JANUS_API_KEY="janus_NEWKEY123"'))).toBe(true));
  // Self-service settings for a person whose IT team did not deploy them.
  fireEvent.click(screen.getByText(/Add them yourself/));
  // Command by default (any Janus address), HTTP on request.
  expect(
    codes().some((c) => c.includes('"type": "command"') && c.includes('https://janus.example.com/api/v1/hooks/claude-code ||')),
  ).toBe(true);
  fireEvent.click(screen.getByRole('button', { name: 'HTTP (Janus has a public address only)' }));
  expect(codes().some((c) => c.includes('"url": "https://janus.example.com/api/v1/hooks/claude-code"'))).toBe(true);
  fireEvent.click(screen.getByRole('button', { name: 'GitHub Copilot CLI' }));
  expect(codes().some((c) => c.includes('/api/v1/hooks/copilot?event=userPromptSubmitted'))).toBe(true);
  expect(screen.getByText(/~\/.copilot\/hooks\/janus.json/)).toBeTruthy();
});

it('hides the built-in checks section when the organization does not use them', async () => {
  mount();
  await screen.findByText('Install the company certificate');
  expect(screen.queryByRole('heading', { name: 'Built-in checks in your coding tools' })).toBeNull();
});
