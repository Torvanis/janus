import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { App } from './App';
import { ToastProvider } from './components/ui';
import { ApiError, api } from './lib/api';

// Signed in with a temporary password: the server answers only /config, /me,
// /me/local, the password change and sign-out, and 403 to everything else.
vi.mock('./lib/api', async (original) => ({
  ...(await original<typeof import('./lib/api')>()),
  api: { get: vi.fn(), post: vi.fn(), put: vi.fn(), patch: vi.fn(), del: vi.fn() },
}));
vi.mock('./app/Shell', () => ({ Shell: () => <h1>The app</h1> }));
vi.mock('./routes/Login', () => ({ LoginPage: () => <h1>Sign in</h1>, SignedOutPage: () => <h1>Signed out</h1> }));
const mocked = vi.mocked(api);
let changed = false;

beforeEach(() => {
  vi.clearAllMocks();
  changed = false;
  mocked.get.mockImplementation((path: string) => {
    if (path === '/api/v1/config') return Promise.resolve({ feature_flags: {} });
    if (path === '/api/v1/me')
      return Promise.resolve({
        role: 'admin',
        groups: [],
        teams: [],
        email: 'a@example.com',
        password_change_required: !changed,
      });
    if (path === '/api/v1/me/local')
      return Promise.resolve({ has_password: true, totp_enabled: false, must_change: !changed, recovery_codes_left: 0 });
    return Promise.reject(new Error(`unexpected ${path}`));
  });
  mocked.put.mockImplementation(() => {
    changed = true;
    return Promise.resolve({ changed: true });
  });
});
afterEach(cleanup);

function mount(path: string) {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <ToastProvider>
        <MemoryRouter initialEntries={[path]}>
          <App />
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

it.each(['/settings?password=change', '/admin/users'])('shows only the password form on %s, then the app', async (path) => {
  mount(path);
  const user = userEvent.setup();
  await user.type(await screen.findByLabelText('New password', { selector: 'input' }), 'my-own-password-1');
  expect(screen.queryByText('The app')).toBeNull();
  expect(screen.queryByLabelText('Current password')).toBeNull();
  expect(screen.queryByText('Two-factor authentication')).toBeNull();
  await user.type(screen.getByLabelText('Confirm password', { selector: 'input' }), 'my-own-password-1');
  await user.click(screen.getByRole('button', { name: 'Change password' }));
  expect(await screen.findByText('The app')).toBeTruthy();
  const asked = new Set(mocked.get.mock.calls.map(([p]) => p));
  expect([...asked].sort()).toEqual(['/api/v1/config', '/api/v1/me', '/api/v1/me/local']);
});

it('signs out from there, and says so when the server could not', async () => {
  mount('/dashboard');
  const user = userEvent.setup();
  const button = await screen.findByRole('button', { name: 'Sign out' });
  mocked.post.mockRejectedValueOnce(
    new ApiError(503, { message: 'Try again in a few seconds.', code: 'server_error', type: 'server_error' }),
  );
  await user.click(button);
  expect(await screen.findByText('Try again in a few seconds.')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Sign out' })).toBeTruthy();
  mocked.post.mockResolvedValueOnce({ signed_out: true });
  await user.click(screen.getByRole('button', { name: 'Sign out' }));
  expect(await screen.findByText('Signed out')).toBeTruthy();
  expect(mocked.post).toHaveBeenLastCalledWith('/auth/logout');
});
