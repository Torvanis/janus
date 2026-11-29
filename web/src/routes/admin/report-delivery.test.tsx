import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router-dom';
import { api } from '../../lib/api';
import { ReportDeliveryPage } from './ReportDelivery';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

const settings = {
  pause_after_failures: 3,
  max_attempts: 4,
  attachment_max_mb: 10,
  share_default_days: 7,
  share_max_days: 30,
  webhook_allow_private: false,
};
const configured = {
  configured: true,
  host: 'smtp.example.com',
  port: 587,
  from: 'janus@example.com',
  auth: true,
  security: 'STARTTLS when the server offers it',
};
const hooks = [
  {
    id: 'h1',
    name: 'Finance channel',
    kind: 'slack',
    url_hint: 'hooks.slack.com/…/AbCd',
    created_at: '2026-11-20T10:00:00Z',
    last_test_at: '2026-11-24T09:00:00Z',
    last_test_error: '',
  },
  {
    id: 'h2',
    name: 'Ops room',
    kind: 'teams',
    url_hint: 'example.webhook.office.com/…/Zz',
    created_at: '2026-11-20T10:00:00Z',
    last_test_at: '2026-11-24T09:00:00Z',
    last_test_error: 'The webhook answered HTTP 404',
  },
  {
    id: 'h3',
    name: 'Audit feed',
    kind: 'json',
    url_hint: 'audit.example.com/…/in',
    created_at: '2026-11-20T10:00:00Z',
    last_test_at: null,
    last_test_error: '',
  },
];

function serve(email = configured, list = hooks) {
  mocked.get.mockImplementation(async (path: string) => {
    if (path === '/api/v1/admin/reports/delivery') return { settings, defaults: settings, email, pdf_available: false } as never;
    if (path === '/api/v1/admin/reports/webhooks') return { webhooks: list } as never;
    throw new Error(`unexpected ${path}`);
  });
}

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <ReportDeliveryPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe('Report delivery administration', () => {
  beforeEach(() => serve());
  afterEach(() => {
    cleanup();
    vi.resetAllMocks();
  });

  it('shows the email server and sends a test email', async () => {
    mocked.post.mockResolvedValue({ sent_to: 'admin@example.com' });
    const user = userEvent.setup();
    renderPage();
    expect(await screen.findByText(/Sending through smtp.example.com:587 from janus@example.com/)).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Send test email' }));
    await waitFor(() => expect(mocked.post).toHaveBeenCalledWith('/api/v1/admin/reports/delivery/test-email', {}));
    expect((await screen.findByRole('status')).textContent).toBe('Test email sent to admin@example.com.');
    expect(screen.getByRole('link', { name: 'Report operations' }).getAttribute('href')).toBe('/admin/report-operations');
  });

  it('names what is missing when email is not set up and keeps the test off', async () => {
    serve({ ...configured, configured: false, host: '', port: 0, from: '', auth: false });
    renderPage();
    expect(await screen.findByText(/Email is not set up. Set JANUS_SMTP_HOST/)).toBeTruthy();
    expect((screen.getByRole('button', { name: 'Send test email' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('shows a failed test email in plain words', async () => {
    mocked.post.mockRejectedValue(new Error('The mail server refused the sign-in.'));
    const user = userEvent.setup();
    renderPage();
    await user.click(await screen.findByRole('button', { name: 'Send test email' }));
    expect((await screen.findByRole('alert')).textContent).toBe('The mail server refused the sign-in.');
  });

  it('lists webhook destinations with their last test, tests and removes one', async () => {
    mocked.post.mockResolvedValue({ ok: true });
    mocked.del.mockResolvedValue(undefined);
    const user = userEvent.setup();
    renderPage();
    const card = (await screen.findByRole('heading', { name: 'Webhook destinations' })).closest('section')!;
    await within(card).findByText('Finance channel');
    expect(within(card).getByText('Last test worked')).toBeTruthy();
    expect(within(card).getByText('Last test failed')).toBeTruthy();
    expect(within(card).getByText(/The webhook answered HTTP 404/)).toBeTruthy();
    expect(within(card).getByText('Not tested yet.')).toBeTruthy();
    expect(within(card).getByText(/Microsoft Teams · example.webhook.office.com/)).toBeTruthy();
    await user.click(within(card).getByRole('button', { name: 'Test Finance channel' }));
    await waitFor(() => expect(mocked.post).toHaveBeenCalledWith('/api/v1/admin/reports/webhooks/h1/test', {}));
    await user.click(within(card).getByRole('button', { name: 'Remove Ops room' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(/Schedules that post to it will show a failed delivery/)).toBeTruthy();
    await user.click(within(dialog).getByRole('button', { name: 'Confirm' }));
    await waitFor(() => expect(mocked.del).toHaveBeenCalledWith('/api/v1/admin/reports/webhooks/h2'));
  });

  it('shows why a webhook test failed', async () => {
    mocked.post.mockRejectedValue(new Error('That address is on a private network.'));
    const user = userEvent.setup();
    renderPage();
    await user.click(await screen.findByRole('button', { name: 'Test Audit feed' }));
    expect((await screen.findByRole('alert')).textContent).toContain('That address is on a private network.');
  });

  it('adds a webhook destination', async () => {
    serve(configured, []);
    mocked.post.mockResolvedValue({ webhook: hooks[0] });
    const user = userEvent.setup();
    renderPage();
    expect(await screen.findByText('No destinations yet.')).toBeTruthy();
    const form = screen.getByRole('form', { name: 'Add a webhook destination' });
    const add = within(form).getByRole('button', { name: 'Add destination' }) as HTMLButtonElement;
    expect(add.disabled).toBe(true);
    await user.type(within(form).getByLabelText('Name', { selector: 'input' }), 'Ops room');
    await user.selectOptions(within(form).getByLabelText('Kind', { selector: 'select' }), 'teams');
    await user.type(
      within(form).getByLabelText('Webhook address', { selector: 'input' }),
      'https://example.webhook.office.com/x',
    );
    await user.click(add);
    await waitFor(() =>
      expect(mocked.post).toHaveBeenCalledWith('/api/v1/admin/reports/webhooks', {
        name: 'Ops room',
        kind: 'teams',
        url: 'https://example.webhook.office.com/x',
      }),
    );
    await waitFor(() => expect((within(form).getByLabelText('Name', { selector: 'input' }) as HTMLInputElement).value).toBe(''));
  });

  it('shows a refused webhook address and keeps what was typed', async () => {
    serve(configured, []);
    mocked.post.mockRejectedValue(new Error('The address must start with https://'));
    const user = userEvent.setup();
    renderPage();
    const form = await screen.findByRole('form', { name: 'Add a webhook destination' });
    await user.type(within(form).getByLabelText('Name', { selector: 'input' }), 'Local');
    await user.type(within(form).getByLabelText('Webhook address', { selector: 'input' }), 'http://chat.local/hook');
    await user.click(within(form).getByRole('button', { name: 'Add destination' }));
    expect((await within(form).findByRole('alert')).textContent).toBe('The address must start with https://');
    expect((within(form).getByLabelText('Name', { selector: 'input' }) as HTMLInputElement).value).toBe('Local');
  });

  it('saves the delivery limits', async () => {
    mocked.put.mockImplementation(async (_p: string, body: unknown) => ({ settings: body }));
    const user = userEvent.setup();
    renderPage();
    const form = await screen.findByRole('form', { name: 'Delivery limits' });
    const save = within(form).getByRole('button', { name: 'Save delivery limits' }) as HTMLButtonElement;
    expect(save.disabled).toBe(true);
    const tries = within(form).getByLabelText('Tries per delivery', { selector: 'input' });
    await user.clear(tries);
    await user.type(tries, '6');
    await user.click(within(form).getByRole('checkbox', { name: /Allow webhook destinations on private networks/ }));
    expect(within(form).getByText(/This server itself and cloud metadata addresses are never allowed/)).toBeTruthy();
    await user.click(save);
    await waitFor(() =>
      expect(mocked.put).toHaveBeenCalledWith('/api/v1/admin/reports/delivery', {
        ...settings,
        max_attempts: 6,
        webhook_allow_private: true,
      }),
    );
  });

  it('keeps a 390 px phone layout: fields stacked, rows wrap, nothing forces width', () => {
    const css = readFileSync(join(__dirname, '../../components/reports/delivery.css'), 'utf8');
    const narrow = /@media \(max-width: 600px\) \{([\s\S]*?)\n\}/.exec(css)?.[1] ?? '';
    expect(narrow).toMatch(/\.delivery-admin-fields \{\s*grid-template-columns: minmax\(0, 1fr\);/);
    expect(narrow).toMatch(/\.delivery-row \{\s*grid-template-columns: minmax\(0, 1fr\);/);
    for (const list of ['.delivery-share-list > li', '.delivery-admin-list > li', '.delivery-paused', '.delivery-kind']) {
      const rule = new RegExp(`${list.replace(/[.>]/g, (c) => `\\${c}`)}[^{]*\\{([^}]*)\\}`).exec(css)?.[1] ?? '';
      expect(rule, list).toMatch(/flex-wrap: wrap;/);
    }
    expect(css).toMatch(/\.delivery-admin-fields \{[^}]*repeat\(3, minmax\(0, 1fr\)\)/);
    expect(css).not.toMatch(/min-width:\s*[1-9]\d{2,}px/);
    expect(css).not.toMatch(/(?<!max-)width:\s*[4-9]\d{2}px/);
    // Tap targets stay at least 36 px tall.
    expect(css).toMatch(/\.delivery-row > \.btn \{[^}]*min-height: 36px;/);
  });
});
