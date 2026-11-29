/**
 * Child Safety → Image safety card: always-on wording with the classifier
 * name, the no-classifier state, and what Save sends.
 */
import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import type { ImageSafetyDoc } from '../../lib/types';
import { ToastProvider } from '../../components/ui';
import { ImageSafetyCard } from './ImageSafety';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

function doc(over: Partial<ImageSafetyDoc> = {}): ImageSafetyDoc {
  return {
    settings: { classifier_model_id: '' },
    classifiers: [{ id: 'vis-1', name: 'systemone', upstream_name: 'Office-DGX-SystemOne', model_name: 'systemone' }],
    categories: [],
    classifier: '',
    state: 'not_configured',
    child_defaults: [],
    adult_defaults: [],
    ...over,
  };
}

function mount(d: ImageSafetyDoc) {
  mocked.get.mockResolvedValue(d as never);
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <ImageSafetyCard />
      </ToastProvider>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('Child Safety — video safety', () => {
  it('lists video models, saves the classifier and the child rule', async () => {
    mount(
      doc({
        settings: { classifier_model_id: 'vis-1' },
        state: 'ready',
        classifier: 'x',
        video_classifiers: [
          { id: 'gem-1', name: 'gemini-2.5-flash', upstream_name: 'Google Gemini', model_name: 'gemini-2.5-flash' },
        ],
        video_state: 'not_configured',
        child_video_require_check: true,
        video_limits: { timeout_ms: 120000, max_bytes: 12 << 20, max_seconds: 60 },
      }),
    );
    expect(await screen.findByText(/children cannot make videos even when their age range allows it/)).toBeTruthy();
    expect(screen.getByText(/Videos up to 12 MiB and 60 s are checked/)).toBeTruthy();
    const require = screen.getByLabelText('Require a video check for children') as HTMLInputElement;
    expect(require.checked).toBe(true);
    expect(require.disabled).toBe(true);
    mocked.put.mockResolvedValue(
      doc({ state: 'ready', video_state: 'ready', video_classifier: 'Google Gemini / gemini-2.5-flash' }) as never,
    );
    const user = userEvent.setup();
    await user.selectOptions(screen.getByLabelText('Video safety classifier'), 'gem-1');
    await user.click(require);
    await user.click(screen.getByRole('button', { name: 'Save video settings' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const [path, body] = mocked.put.mock.calls[0] as [string, Record<string, unknown>];
    expect(path).toBe('/api/v1/admin/image-safety');
    expect(body).toMatchObject({
      classifier_model_id: 'vis-1',
      video_classifier_model_id: 'gem-1',
      child_video_require_check: false,
    });
  });
});

describe('Child Safety — image safety', () => {
  it('says it is always on and names the classifier', async () => {
    mount(doc({ settings: { classifier_model_id: 'vis-1' }, classifier: 'Office-DGX-SystemOne / systemone', state: 'ready' }));
    expect(await screen.findByText('Image safety: always on (classifier: Office-DGX-SystemOne / systemone).')).toBeTruthy();
    expect(screen.getByText('Always on')).toBeTruthy();
    expect(screen.getByText(/cannot be switched off for children/)).toBeTruthy();
  });

  it('warns that children cannot make pictures without a classifier, and saves the choice', async () => {
    mount(doc());
    expect(await screen.findByText(/children cannot make pictures until you choose one/)).toBeTruthy();
    mocked.put.mockResolvedValue(doc({ settings: { classifier_model_id: 'vis-1' }, state: 'ready', classifier: 'x' }) as never);
    const user = userEvent.setup();
    await user.selectOptions(screen.getByLabelText('Image safety classifier'), 'vis-1');
    await user.click(screen.getByRole('button', { name: 'Save classifier' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const [path, body] = mocked.put.mock.calls[0] as [string, { classifier_model_id: string }];
    expect(path).toBe('/api/v1/admin/image-safety');
    expect(body.classifier_model_id).toBe('vis-1');
  });
});
