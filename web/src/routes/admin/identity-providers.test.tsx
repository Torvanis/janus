/**
 * Identity providers card: upsell when unlicensed, CRUD when licensed, and
 * the Test button that probes discovery before save.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api, ApiError } from '../../lib/api';
import { ToastProvider } from '../../components/ui';
import { IdentityProvidersCard, type IdentityProviderRow } from './IdentityProvidersCard';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), patch: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

const okta: IdentityProviderRow = {
  id: 'idp-1',
  slug: 'okta',
  name: 'Okta',
  issuer_url: 'https://okta.example.com',
  client_id: 'c',
  has_secret: true,
  scopes: ['openid', 'email'],
  email_claim: 'email',
  name_claim: 'name',
  groups_claim: 'groups',
  admin_groups: ['janus-admins'],
  enabled: true,
  sort_order: 0,
  callback_url: 'https://janus.example.com/auth/callback/okta',
};

function wrap(node: React.ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ToastProvider>{node}</ToastProvider>
    </QueryClientProvider>,
  );
}

beforeEach(() => vi.clearAllMocks());
afterEach(cleanup);

describe('IdentityProvidersCard', () => {
  it('shows the Business upsell and disables Add when unlicensed', async () => {
    mocked.get.mockResolvedValue({ providers: [], licensed: false });
    wrap(<IdentityProvidersCard />);
    await screen.findByText('Multiple identity providers is a Business feature');
    expect(screen.getByRole('button', { name: 'Add provider' })).toHaveProperty('disabled', true);
  });

  it('lists providers with their callback URL and deletes after confirmation', async () => {
    mocked.get.mockResolvedValue({ providers: [okta], licensed: true });
    mocked.del.mockResolvedValue(undefined);
    wrap(<IdentityProvidersCard />);
    await screen.findByText('Okta');
    expect(screen.getByText('https://janus.example.com/auth/callback/okta')).toBeTruthy();
    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: 'Delete' }));
    await screen.findByText('Delete Okta?');
    await user.click(screen.getAllByRole('button', { name: 'Delete' }).at(-1)!);
    await waitFor(() => expect(mocked.del).toHaveBeenCalledWith('/api/v1/admin/identity-providers/idp-1'));
  });

  it('tests discovery, then creates the provider with parsed lists', async () => {
    mocked.get.mockResolvedValue({ providers: [], licensed: true });
    mocked.post
      .mockResolvedValueOnce({ ok: true, issuer: 'https://login.example.com' })
      .mockResolvedValueOnce({ ...okta, id: 'idp-2', slug: 'entra', name: 'Entra' });
    wrap(<IdentityProvidersCard />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Add provider' }));
    await user.type(screen.getByLabelText('Display name', { selector: 'input' }), 'Entra');
    await user.type(screen.getByLabelText('Slug', { selector: 'input' }), 'entra');
    expect(screen.getByText(/\/auth\/callback\/entra/)).toBeTruthy();
    await user.type(screen.getByLabelText('Issuer URL', { selector: 'input' }), 'https://login.example.com');
    await user.click(screen.getByRole('button', { name: 'Test' }));
    await screen.findByText('Reachable. Issuer: https://login.example.com');
    expect(mocked.post).toHaveBeenCalledWith('/api/v1/admin/identity-providers/test', {
      issuer_url: 'https://login.example.com',
    });
    await user.type(screen.getByLabelText('Client ID', { selector: 'input' }), 'cid');
    await user.type(screen.getByLabelText('Client secret', { selector: 'input' }), 'shh');
    await user.clear(screen.getByLabelText('Admin groups', { selector: 'input' }));
    await user.type(screen.getByLabelText('Admin groups', { selector: 'input' }), 'janus-admins, platform');
    await user.click(screen.getByRole('button', { name: 'Create provider' }));
    await waitFor(() =>
      expect(mocked.post).toHaveBeenLastCalledWith('/api/v1/admin/identity-providers', {
        slug: 'entra',
        name: 'Entra',
        issuer_url: 'https://login.example.com',
        client_id: 'cid',
        client_secret: 'shh',
        scopes: ['openid', 'email', 'profile'],
        groups_claim: 'groups',
        admin_groups: ['janus-admins', 'platform'],
        enabled: true,
      }),
    );
  });

  it('fixes the slug once accounts are tied to it', async () => {
    mocked.get.mockResolvedValue({
      providers: [
        { ...okta, slug_locked: true },
        { ...okta, id: 'idp-2', slug: 'new', name: 'New', slug_locked: false },
      ],
      licensed: true,
    });
    wrap(<IdentityProvidersCard />);
    const user = userEvent.setup();
    await user.click((await screen.findAllByRole('button', { name: 'Edit' }))[0]!);
    expect((screen.getByLabelText('Slug') as HTMLInputElement).readOnly).toBe(true);
    expect(screen.getByText(/Cannot be changed any more/)).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Close dialog' }));
    await user.click(screen.getAllByRole('button', { name: 'Edit' })[1]!);
    expect((screen.getByLabelText('Slug') as HTMLInputElement).readOnly).toBe(false);
  });

  it('opens Edit with the saved values and sends them all back', async () => {
    const stored = {
      ...okta,
      groups_claim: 'roles',
      email_claim: 'preferred_username',
      name_claim: 'display',
      sort_order: 5,
      enabled: false,
    };
    mocked.get.mockResolvedValue({ providers: [stored], licensed: true });
    mocked.put.mockResolvedValue(stored);
    wrap(<IdentityProvidersCard />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Edit' }));
    const value = (label: string) => (screen.getByLabelText(label, { selector: 'input' }) as HTMLInputElement).value;
    expect(['Issuer URL', 'Client ID', 'Groups claim', 'Admin groups', 'Email claim', 'Name claim'].map(value)).toEqual([
      'https://okta.example.com',
      'c',
      'roles',
      'janus-admins',
      'preferred_username',
      'display',
    ]);
    expect((screen.getByRole('checkbox') as HTMLInputElement).checked).toBe(false);
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() =>
      expect(mocked.put).toHaveBeenCalledWith('/api/v1/admin/identity-providers/idp-1', {
        slug: 'okta',
        name: 'Okta',
        issuer_url: 'https://okta.example.com',
        client_id: 'c',
        scopes: ['openid', 'email'],
        email_claim: 'preferred_username',
        name_claim: 'display',
        groups_claim: 'roles',
        admin_groups: ['janus-admins'],
        sort_order: 5,
        enabled: false,
      }),
    );
  });

  it('forgets a canceled draft, the client secret included', async () => {
    mocked.get.mockResolvedValue({ providers: [okta], licensed: true });
    wrap(<IdentityProvidersCard />);
    const user = userEvent.setup();
    const secret = () => screen.getByLabelText('Client secret', { selector: 'input' }) as HTMLInputElement;
    await user.click(await screen.findByRole('button', { name: 'Add provider' }));
    await user.type(secret(), 'shh');
    await user.click(screen.getByRole('button', { name: 'Cancel' }));
    await user.click(screen.getByRole('button', { name: 'Edit' }));
    expect(secret().value).toBe('');
    expect((screen.getByLabelText('Display name', { selector: 'input' }) as HTMLInputElement).value).toBe('Okta');
  });

  it('asks whether a new issuer is the same directory, and saves only after a yes', async () => {
    const question = '3 accounts already belong to the slug okta. Confirm that it is the same directory.';
    mocked.get.mockResolvedValue({ providers: [{ ...okta, slug_locked: true }], licensed: true });
    mocked.put
      .mockRejectedValueOnce(new ApiError(409, { message: question, type: 't', code: 'c', param: 'confirm_same_directory' }))
      .mockRejectedValueOnce(new ApiError(409, { message: question, type: 't', code: 'c', param: 'confirm_same_directory' }))
      .mockResolvedValueOnce(okta);
    wrap(<IdentityProvidersCard />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Edit' }));
    const issuer = screen.getByLabelText('Issuer URL', { selector: 'input' }) as HTMLInputElement;
    await user.clear(issuer);
    await user.type(issuer, 'https://new.example.com');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    const dialog = await screen.findByRole('dialog', { name: 'Is this the same directory?' });
    expect(dialog.textContent).toContain(question);
    // Cancel saves nothing and keeps what was typed.
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByText(question)).toBeNull();
    expect(mocked.put).toHaveBeenCalledTimes(1);
    expect(mocked.put.mock.calls[0]![1]).toMatchObject({ confirm_same_directory: undefined });
    expect(issuer.value).toBe('https://new.example.com');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await user.click(await screen.findByRole('button', { name: 'Yes, the same directory' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalledTimes(3));
    expect(mocked.put.mock.calls[2]![1]).toMatchObject({
      issuer_url: 'https://new.example.com',
      confirm_same_directory: true,
    });
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('lets a provider be deleted without a license', async () => {
    mocked.get.mockResolvedValue({ providers: [okta], licensed: false });
    wrap(<IdentityProvidersCard />);
    expect(await screen.findByRole('button', { name: 'Delete' })).toHaveProperty('disabled', false);
  });
});
