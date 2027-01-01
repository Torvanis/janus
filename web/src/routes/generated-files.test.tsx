/**
 * Generated files: the person's own list (Settings → Files) and the admin
 * policy card (Settings → General).
 */
import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { ReactNode } from 'react';
import { api } from '../lib/api';
import { ToastProvider } from '../components/ui';
import { GeneratedFilesCard, MediaStorageCard, type AdminMediaDocument, type MyMediaDocument } from './GeneratedFiles';

vi.mock('../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

afterEach(() => {
  cleanup();
  vi.resetAllMocks();
});

function wrap(node: ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ToastProvider>
        <MemoryRouter>{node}</MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

const mine: MyMediaDocument = {
  files: [
    {
      id: 'file_janus_a',
      kind: 'video',
      content_type: 'video/mp4',
      size_bytes: 3 * 1024 * 1024,
      model_name: 'wan-video',
      created_at: '2026-11-20T10:00:00Z',
      url: 'https://janus.example/v1/media/file_janus_a?expires=1&sig=x',
      delete_at: '2027-02-18T10:00:00Z',
    },
  ],
  used_bytes: 3 * 1024 * 1024,
  cap_bytes: 2 * 1024 ** 3,
  retention_days: 90,
  store_files: true,
};

describe('GeneratedFilesCard', () => {
  it('lists the files with usage against the limit and deletes one', async () => {
    mocked.get.mockResolvedValue(mine);
    mocked.del.mockResolvedValue(undefined);
    wrap(<GeneratedFilesCard />);
    expect(await screen.findByText('file_janus_a')).toBeTruthy();
    expect(screen.getByText(/3\.0 MB of 2\.0 GB used/)).toBeTruthy();
    expect(screen.getByText(/oldest files are removed first/)).toBeTruthy();
    expect(screen.getByRole('link', { name: 'file_janus_a' }).getAttribute('href')).toBe(mine.files[0]!.url);
    await userEvent.click(screen.getByRole('button', { name: 'Delete file_janus_a' }));
    await waitFor(() => expect(mocked.del).toHaveBeenCalledWith('/api/v1/me/media/file_janus_a'));
  });
});

const adminDoc: AdminMediaDocument = {
  setting: { store_files: true, retention_days: 90, owner_cap_bytes: 2 * 1024 ** 3, link_ttl_minutes: 60, video_jobs: true },
  owners: [
    {
      owner_type: 'user',
      owner_id: 'u1',
      name: 'Ann <ann@example.com>',
      files: 4,
      bytes: 3 * 1024 ** 3,
      oldest: '2026-10-01T00:00:00Z',
      newest: '2026-11-01T00:00:00Z',
      over_cap: true,
    },
  ],
  total_bytes: 3 * 1024 ** 3,
  total_files: 4,
  max_object_bytes: 25 * 1024 * 1024,
};

describe('MediaStorageCard', () => {
  it('shows the defaults and per-person totals, and saves a change', async () => {
    mocked.get.mockResolvedValue(adminDoc);
    mocked.put.mockResolvedValue(adminDoc);
    wrap(<MediaStorageCard />);
    const days = (await screen.findByLabelText('Keep for (days)', { selector: 'input' })) as HTMLInputElement;
    expect(days.value).toBe('90');
    expect((screen.getByLabelText('Limit per person (GB)', { selector: 'input' }) as HTMLInputElement).value).toBe('2');
    expect(screen.getByText('Ann <ann@example.com>')).toBeTruthy();
    expect(screen.getByText('over limit')).toBeTruthy();
    await userEvent.clear(days);
    await userEvent.type(days, '30');
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() =>
      expect(mocked.put).toHaveBeenCalledWith('/api/v1/admin/media', {
        store_files: true,
        retention_days: 30,
        owner_cap_bytes: 2 * 1024 ** 3,
        link_ttl_minutes: 60,
        video_jobs: true,
      }),
    );
  });

  it.each([300 * 1024 ** 2, 5 * 1024 ** 2])('keeps a limit of %d bytes exactly when another setting changes', async (cap) => {
    const doc = { ...adminDoc, setting: { ...adminDoc.setting, owner_cap_bytes: cap } };
    mocked.get.mockResolvedValue(doc);
    mocked.put.mockResolvedValue(doc);
    wrap(<MediaStorageCard />);
    const days = await screen.findByLabelText('Keep for (days)', { selector: 'input' });
    const limit = screen.getByLabelText('Limit per person (GB)', { selector: 'input' }) as HTMLInputElement;
    expect(Number(limit.value)).toBeGreaterThan(0);
    await userEvent.clear(days);
    await userEvent.type(days, '30');
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() =>
      expect(mocked.put).toHaveBeenCalledWith(
        '/api/v1/admin/media',
        expect.objectContaining({ retention_days: 30, owner_cap_bytes: cap }),
      ),
    );
  });
});
