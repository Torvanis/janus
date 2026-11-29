/**
 * Upstreams → a ComfyUI upstream → Workflows: the template list, adding a
 * built-in example, the editor's Suggest mapping, saving a template and a
 * test run.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { api } from '../../lib/api';
import type { Upstream } from '../../lib/types';
import { ToastProvider } from '../../components/ui';
import { ComfyWorkflows, type ComfyWorkflow } from './ComfyWorkflows';
import { UpstreamsPage } from './Upstreams';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return {
    ...actual,
    api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() },
  };
});

const mocked = vi.mocked(api);

const upstream: Upstream = {
  id: 'up-c',
  name: 'ComfyUI',
  adapter_type: 'comfyui',
  base_url: 'http://comfyui:8188',
  api_key_mask: '',
  has_api_key: false,
  enabled: true,
  last_check_at: '2026-11-21T00:00:00Z',
  last_error: '',
  last_latency_ms: 10,
  model_count: 1,
  created_at: '2026-11-21T00:00:00Z',
};

const example: ComfyWorkflow = {
  id: 'w-1',
  name: 'example-sdxl-txt2img',
  description: 'Example: SDXL base text-to-image.',
  modality: 'image',
  workflow: { '6': { class_type: 'CLIPTextEncode', inputs: { text: 'x' } } },
  config: { params: { prompt: ['6.inputs.text'] }, outputs: ['9'], defaults: { width: 1024 }, limits: { max_width: 1536 } },
  allow_unsafe_nodes: false,
  warnings: [],
  example: true,
  model_id: 'm-1',
  model_status: 'pending_approval',
  updated_at: '2026-11-21T00:00:00Z',
};

const base = '/api/v1/admin/upstreams/up-c/comfyui';

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ToastProvider>
        <ComfyWorkflows upstream={upstream} />
      </ToastProvider>
    </QueryClientProvider>,
  );
}

describe('ComfyUI workflows', () => {
  beforeEach(() => {
    mocked.get.mockImplementation((path: string) => {
      if (path === `${base}/workflows`) {
        return Promise.resolve({
          workflows: [example],
          starters: [
            {
              key: 'sdxl-txt2img',
              name: 'example-sdxl-txt2img',
              description: 'SDXL',
              modality: 'image',
              model_files: ['checkpoints/sd_xl_base_1.0.safetensors'],
            },
            { key: 'wan22-5b-t2v', name: 'example-wan22-5b-t2v', description: 'Wan', modality: 'video', model_files: [] },
          ],
          params: ['prompt', 'negative_prompt', 'width', 'height', 'seed'],
          denied_nodes: ['Load Text File'],
        });
      }
      if (path === `${base}/status`) {
        return Promise.resolve({
          reachable: true,
          version: '0.23.0',
          devices: [{ name: 'cuda:0', vram_total: 2 ** 34, vram_free: 2 ** 33 }],
          queue_running: 1,
          queue_pending: 2,
        });
      }
      return Promise.reject(new Error(`unexpected GET ${path}`));
    });
  });
  afterEach(() => {
    cleanup();
    vi.clearAllMocks();
  });

  it('lists templates as models with the example badge and engine status', async () => {
    renderPage();
    expect(await screen.findByText('example-sdxl-txt2img')).toBeTruthy();
    expect(screen.getByText('Example — adjust model names')).toBeTruthy();
    expect(screen.getByText('pending approval')).toBeTruthy();
    expect((await screen.findByTestId('comfy-status')).textContent).toContain('1 running, 2 waiting');
  });

  it('adds a built-in example', async () => {
    mocked.post.mockResolvedValue({});
    renderPage();
    await userEvent.click(await screen.findByRole('button', { name: 'Add example example-wan22-5b-t2v' }));
    await waitFor(() => expect(mocked.post).toHaveBeenCalledWith(`${base}/workflows`, { starter: 'wan22-5b-t2v' }));
  });

  it('suggests a mapping from pasted API JSON and saves the template', async () => {
    mocked.post.mockImplementation((path: string) => {
      if (path === `${base}/check`) {
        return Promise.resolve({
          report: { errors: [], warnings: [{ field: 'workflow', message: 'checked offline' }], checked_against_engine: false },
          suggestion: {
            modality: 'image',
            config: {
              params: { prompt: ['6.inputs.text'], seed: ['3.inputs.seed'] },
              outputs: ['9'],
              defaults: { width: 1024, height: 1024 },
              limits: {},
            },
            notes: [],
          },
        });
      }
      return Promise.resolve({ workflow: example });
    });
    renderPage();
    await userEvent.click(await screen.findByRole('button', { name: 'Add workflow' }));
    await userEvent.type(screen.getByLabelText('Model name', { selector: 'input' }), 'my-flux');
    const json = '{"6":{"class_type":"CLIPTextEncode","inputs":{"text":"x"}}}';
    await userEvent.click(screen.getByLabelText('Workflow (API format)', { selector: 'textarea' }));
    await userEvent.paste(json);
    await userEvent.click(screen.getByRole('button', { name: 'Suggest mapping' }));
    await waitFor(() =>
      expect((screen.getByLabelText('Node inputs for prompt') as HTMLInputElement).value).toBe('6.inputs.text'),
    );
    expect((screen.getByLabelText('Node inputs for seed') as HTMLInputElement).value).toBe('3.inputs.seed');
    expect((screen.getByLabelText('Output nodes', { selector: 'input' }) as HTMLInputElement).value).toBe('9');
    expect(screen.getByTestId('comfy-report').textContent).toContain('checked offline');

    await userEvent.click(screen.getByRole('button', { name: 'Save workflow' }));
    await waitFor(() =>
      expect(mocked.post).toHaveBeenCalledWith(`${base}/workflows`, {
        name: 'my-flux',
        description: '',
        modality: 'image',
        workflow: JSON.parse(json),
        config: {
          params: { prompt: ['6.inputs.text'], seed: ['3.inputs.seed'] },
          outputs: ['9'],
          defaults: { width: 1024, height: 1024 },
          limits: {},
        },
        allow_unsafe_nodes: false,
        example: false,
      }),
    );
  });

  it('shows a refused save and a test run result', async () => {
    mocked.put.mockRejectedValue(new Error('Node 20 (Load Text File) reads any file on the engine, so Janus refuses it.'));
    mocked.post.mockResolvedValue({
      ok: true,
      data_url: 'data:image/png;base64,iVBORw0KGgo=',
      content_type: 'image/png',
      elapsed_ms: 2400,
      engine_ms: 2000,
    });
    renderPage();
    await userEvent.click(await screen.findByRole('button', { name: 'Test run' }));
    expect((await screen.findByTestId('comfy-test-result')).textContent).toContain('Finished in 2.4 s.');
    expect(screen.getByAltText('Test result').getAttribute('src')).toContain('data:image/png');
    expect(mocked.post).toHaveBeenCalledWith(`${base}/workflows/w-1/test`, {});

    await userEvent.click(screen.getByRole('button', { name: 'Edit workflow' }));
    expect((screen.getByLabelText('Node inputs for prompt') as HTMLInputElement).value).toBe('6.inputs.text');
    await userEvent.click(screen.getByRole('button', { name: 'Save workflow' }));
    expect((await screen.findByRole('alert')).textContent).toContain('reads any file');
    expect(mocked.put).toHaveBeenCalledWith(
      `${base}/workflows/w-1`,
      expect.objectContaining({ name: 'example-sdxl-txt2img', example: true }),
    );
  });

  it('is the Workflows tab of a ComfyUI upstream', async () => {
    const inner = mocked.get.getMockImplementation();
    mocked.get.mockImplementation((path: string) => {
      if (path === '/api/v1/admin/upstreams') return Promise.resolve({ upstreams: [upstream], adapter_types: ['comfyui'] });
      if (path.startsWith('/api/v1/admin/models')) return Promise.resolve({ models: [], counts: {}, modalities: [] });
      if (path === '/api/v1/admin/certificates') return Promise.resolve({ untrusted_tls_available: false });
      return inner ? inner(path) : Promise.reject(new Error(path));
    });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <ToastProvider>
          <MemoryRouter initialEntries={['/admin/upstreams/up-c']}>
            <Routes>
              <Route path="/admin/upstreams/:id" element={<UpstreamsPage />} />
            </Routes>
          </MemoryRouter>
        </ToastProvider>
      </QueryClientProvider>,
    );
    await userEvent.click(await screen.findByRole('button', { name: 'Workflows' }));
    expect(await screen.findByText('example-sdxl-txt2img')).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Settings' }));
    expect(await screen.findByDisplayValue('http://comfyui:8188')).toBeTruthy();
  });
});
