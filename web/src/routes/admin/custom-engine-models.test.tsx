/**
 * Upstreams → a custom engine upstream → Models: the list, the builder
 * (modalities, palette, curl import, example answer, JSON view), saving with
 * server problems, and the Test report.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router-dom';
import { api, ApiError } from '../../lib/api';
import type { Upstream } from '../../lib/types';
import { ToastProvider } from '../../components/ui';
import { CustomEngineModels, type CustomEngineModel } from './CustomEngineModels';
import type { TestReport } from './CustomEngineTest';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return {
    ...actual,
    api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() },
  };
});

const mocked = vi.mocked(api);

const upstream: Upstream = {
  id: 'up-e',
  name: 'Engine',
  adapter_type: 'custom_engine',
  base_url: 'http://engine:8000',
  api_key_mask: '',
  has_api_key: false,
  enabled: true,
  last_check_at: '2026-12-01T00:00:00Z',
  last_error: '',
  last_latency_ms: 10,
  model_count: 1,
  created_at: '2026-12-01T00:00:00Z',
};

const saved: CustomEngineModel = {
  id: 'cm-1',
  upstream_id: 'up-e',
  name: 'wan-t2v',
  display_name: 'Wan video',
  description: '',
  template: {
    modalities: { in: ['text'], out: ['image', 'video'] },
    operations: {
      image: {
        request: { method: 'POST', path: '/img', content_type: 'json', body: { prompt: '{{prompt}}' } },
        response: { mode: 'sync', result: { type: 'raw' } },
        limits: {},
      },
      video: {
        request: { method: 'POST', path: '/vid', content_type: 'json', body: { prompt: '{{prompt}}' } },
        response: { mode: 'sync', result: { type: 'raw' } },
        limits: {},
      },
    },
  },
  operations: ['image', 'video'],
  warnings: ['operations.video: neither frames nor seconds is placed'],
  version: 3,
  model_id: 'm-1',
  model_status: 'pending_approval',
  created_at: '2026-12-01T00:00:00Z',
  updated_at: '2026-12-01T00:00:00Z',
};

const base = '/api/v1/admin/upstreams/up-e/custom-engine';

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <ToastProvider>
          <CustomEngineModels upstream={upstream} />
        </ToastProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

async function openNew() {
  renderPage();
  await userEvent.click(await screen.findByRole('button', { name: 'Add model' }));
}

async function newImageModel() {
  await openNew();
  await userEvent.click(screen.getByRole('checkbox', { name: 'Comes out: Image' }));
}

const bodyField = () => screen.getByRole('textbox', { name: 'Body' }) as HTMLTextAreaElement;

describe('Custom engine models', () => {
  beforeEach(() => {
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    mocked.get.mockImplementation((path: string) => {
      if (path === `${base}/models`) return Promise.resolve({ models: [saved] });
      if (path === `${base}/engine-models`) {
        return Promise.resolve({ models: [], message: 'The engine does not list its models. Type the model name.' });
      }
      if (path === '/api/v1/admin/custom-engine/presets') return Promise.resolve([]);
      return Promise.reject(new Error(`unexpected GET ${path}`));
    });
  });
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    vi.clearAllMocks();
  });

  it('lists models with operations, version, status and warnings', async () => {
    renderPage();
    const row = (await screen.findByText('wan-t2v')).closest('tr') as HTMLElement;
    expect(within(row).getByText('Wan video')).toBeTruthy();
    expect(within(row).getByText('Image')).toBeTruthy();
    expect(within(row).getByText('Video')).toBeTruthy();
    expect(within(row).getByText('Version 3')).toBeTruthy();
    expect(within(row).getByText('pending approval')).toBeTruthy();
    expect(within(row).getByText('1 warning(s)')).toBeTruthy();
  });

  it('turns modality checkboxes into sections', async () => {
    await openNew();
    expect(await screen.findByText('The engine does not list its models. Type the model name.')).toBeTruthy();
    await userEvent.click(screen.getByRole('checkbox', { name: 'Comes out: Image' }));
    // One kind of work: a heading instead of a lone tab.
    expect(screen.getByRole('heading', { name: 'Image: how to call the engine' })).toBeTruthy();
    expect(screen.queryByRole('tab')).toBeNull();
    expect(bodyField().value).toContain('"prompt": "{{prompt}}"');
    await userEvent.click(screen.getByRole('checkbox', { name: 'Goes in: Image' }));
    expect(screen.getByRole('tab', { name: 'Image' })).toBeTruthy();
    expect(screen.getByRole('tab', { name: 'Image edit' })).toBeTruthy();
    await userEvent.click(screen.getByRole('checkbox', { name: 'Comes out: Text' }));
    expect(within(screen.getByTestId('ce-operations')).getByText('Chat')).toBeTruthy();
    expect(screen.queryByText(/coming soon/)).toBeNull();
    expect(screen.getByRole('tab', { name: 'Chat' })).toBeTruthy();
  });

  it('inserts a tapped parameter at the caret and marks it placed', async () => {
    await newImageModel();
    const body = bodyField();
    fireEvent.change(body, { target: { value: '{"prompt": "{{prompt}}", "seed": }' } });
    const caret = body.value.indexOf(' }') + 1;
    fireEvent.focus(body);
    body.setSelectionRange(caret, caret);
    fireEvent.click(screen.getByRole('button', { name: 'Insert seed' }));
    expect(bodyField().value).toBe('{"prompt": "{{prompt}}", "seed": "{{seed}}"}');
    expect(screen.getByRole('button', { name: 'Insert seed (already placed)' })).toBeTruthy();
    expect(within(screen.getByTestId('ce-param-seed')).getByText('Placed')).toBeTruthy();
  });

  it('fills a section from a curl command and shows the guesses', async () => {
    mocked.post.mockResolvedValue({
      section: {
        request: { method: 'POST', path: '/generate', content_type: 'json', body: { prompt: '{{prompt}}', steps: 4 } },
        response: { result: { type: 'raw' } },
        limits: {},
      },
      guesses: [{ where: 'body.prompt', original: 'a cat on a sofa', placeholder: 'prompt' }],
      warnings: ['The Authorization header was left out: put the key on the upstream.'],
    });
    await newImageModel();
    await userEvent.click(screen.getByRole('button', { name: 'Fill from a curl command' }));
    fireEvent.change(screen.getByRole('textbox', { name: 'curl command' }), {
      target: { value: `curl http://engine:8000/generate -d '{"prompt":"a cat on a sofa","steps":4}'` },
    });
    await userEvent.click(screen.getByRole('button', { name: 'Fill the request' }));
    await waitFor(() => expect((screen.getByRole('textbox', { name: 'Path' }) as HTMLInputElement).value).toBe('/generate'));
    expect(mocked.post).toHaveBeenCalledWith('/api/v1/admin/custom-engine/import-curl', {
      curl: expect.stringContaining('curl'),
      operation: 'image',
    });
    const result = screen.getByTestId('ce-curl-result');
    expect(within(result).getByText('"a cat on a sofa" became {{prompt}}')).toBeTruthy();
    expect(within(result).getByText(/Authorization header was left out/)).toBeTruthy();
    expect(bodyField().value).toContain('"steps": 4');
  });

  it('sets the result path from a tapped value in an example answer', async () => {
    await newImageModel();
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'The result is' }), 'url');
    await userEvent.click(screen.getByRole('button', { name: 'Paste an example answer' }));
    fireEvent.change(screen.getByRole('textbox', { name: 'Example answer (JSON)' }), {
      target: { value: '{"output": {"url": "http://engine/a.png"}}' },
    });
    await userEvent.click(within(screen.getByTestId('ce-answer-tree')).getByRole('button', { name: 'Use $.output.url' }));
    expect((screen.getByRole('textbox', { name: 'Where the result is' }) as HTMLInputElement).value).toBe('$.output.url');
  });

  it('shows server problems next to the section and at the top', async () => {
    mocked.post.mockRejectedValue(
      new ApiError(400, {
        message: 'The template has problems.',
        code: 'invalid_template',
        type: 'invalid_request_error',
        param: 'template',
        problems: [
          { where: 'operations.image.request', message: 'the path must not contain a scheme or host' },
          { where: 'fetch_hosts', message: '"http://x" is not a hostname' },
        ],
      } as never),
    );
    await newImageModel();
    await userEvent.type(screen.getByRole('combobox', { name: 'Engine model name' }), 'flux');
    await userEvent.click(screen.getByRole('button', { name: 'Save model' }));
    expect(await screen.findByText('the path must not contain a scheme or host')).toBeTruthy();
    expect(screen.getByText('"http://x" is not a hostname')).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'Image: how to call the engine (1 problem(s))' })).toBeTruthy();
    expect(mocked.post).toHaveBeenCalledWith(
      `${base}/models`,
      expect.objectContaining({ name: 'flux', template: expect.objectContaining({ operations: expect.any(Object) }) }),
    );
  });

  it('after saving, says the model waits for approval with a link to Models', async () => {
    mocked.post.mockResolvedValue({ model: { ...saved, id: 'cm-2', name: 'flux', warnings: ['a warning'] } });
    await newImageModel();
    await userEvent.type(screen.getByRole('combobox', { name: 'Engine model name' }), 'flux');
    await userEvent.click(screen.getByRole('button', { name: 'Save model' }));
    expect(await screen.findByText(/waits for approval/)).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Open Models' }).getAttribute('href')).toBe('/admin/models');
    expect(screen.getByText(/a warning/)).toBeTruthy();
  });

  it('keeps the JSON view and the form in sync', async () => {
    await newImageModel();
    await userEvent.click(screen.getByRole('button', { name: 'JSON' }));
    const json = screen.getByRole('textbox', { name: 'Whole template (JSON)' }) as HTMLTextAreaElement;
    expect(json.value).toContain('"operations"');
    fireEvent.change(json, { target: { value: '{ not json' } });
    await userEvent.click(screen.getByRole('button', { name: 'Form' }));
    // Still in the JSON view, with the parse problem named.
    expect(screen.getByRole('textbox', { name: 'Whole template (JSON)' })).toBeTruthy();
    expect(screen.getByRole('alert').textContent).toMatch(/line 1/);
    fireEvent.change(json, {
      target: {
        value: JSON.stringify({
          modalities: { in: ['text'], out: ['image'] },
          operations: {
            image: {
              request: { method: 'POST', path: '/v2/run', body: { text: '{{prompt}}' } },
              response: { result: { type: 'raw' } },
              limits: {},
            },
          },
        }),
      },
    });
    await userEvent.click(screen.getByRole('button', { name: 'Form' }));
    expect((screen.getByRole('textbox', { name: 'Path' }) as HTMLInputElement).value).toBe('/v2/run');
    expect(bodyField().value).toContain('"text": "{{prompt}}"');
  });

  it('runs a test and reports the preview and the errors', async () => {
    let resolve: (r: TestReport) => void = () => undefined;
    mocked.post.mockReturnValue(new Promise((r) => (resolve = r as never)) as never);
    renderPage();
    const row = (await screen.findByText('wan-t2v')).closest('tr') as HTMLElement;
    await userEvent.click(within(row).getByRole('button', { name: 'Test' }));
    await userEvent.click(screen.getByRole('button', { name: 'Run test' }));
    expect(screen.getByText(/Waiting for the engine… \(0 s\)/)).toBeTruthy();
    expect(mocked.post).toHaveBeenCalledWith(`${base}/models/cm-1/test`, { operation: 'image', inputs: {} });
    resolve({
      operation: 'image',
      request: {
        method: 'POST',
        path: '/img',
        content_type: 'application/json',
        headers: ['Content-Type'],
        body: { prompt: 'a red apple' },
      },
      status: 200,
      raw_content_type: 'application/json',
      raw_response: '{"images": ["AAAA"]}',
      duration_ms: 1500,
      normalized: {
        kind: 'image',
        media: [{ content_type: 'image/png', bytes: 3, preview_data_url: 'data:image/png;base64,AAAA' }],
      },
      errors: ['the result is not a PNG, JPEG or WebP image'],
    });
    const report = await screen.findByTestId('ce-test-report');
    expect(within(report).getByRole('img', { name: 'Test result 1' }).getAttribute('src')).toBe('data:image/png;base64,AAAA');
    expect(within(report).getByText('the result is not a PNG, JPEG or WebP image')).toBeTruthy();
    expect(within(report).getByText(/Status 200 after 1.5 s/)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Edit the template' })).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Edit the template' }));
    expect(screen.getByRole('heading', { name: 'Edit wan-t2v' })).toBeTruthy();
  });

  it('makes a Speech section with the input placed, one-step answers and character usage', async () => {
    await openNew();
    await userEvent.click(screen.getByRole('checkbox', { name: 'Comes out: Audio' }));
    expect(screen.getByRole('heading', { name: 'Speech: how to call the engine' })).toBeTruthy();
    expect(bodyField().value).toContain('"input": "{{input}}"');
    expect(screen.getByRole('button', { name: 'Insert input (already placed)' }).textContent).toContain('*');
    expect(screen.getByRole('button', { name: 'Insert voice' })).toBeTruthy();
    expect(screen.queryByRole('radio', { name: 'Starts a job' })).toBeNull();
    const types = within(screen.getByRole('combobox', { name: 'The result is' }))
      .getAllByRole('option')
      .map((o) => o.textContent);
    expect(types).toEqual(['The file itself', 'Base64 text', 'A link', 'A data URL']);
    expect(screen.getByRole('textbox', { name: 'Where the character count is' })).toBeTruthy();
    expect(screen.queryByRole('textbox', { name: 'Where the image count is' })).toBeNull();
    expect(screen.getByRole('textbox', { name: 'Most characters per text' })).toBeTruthy();
    expect(screen.queryByRole('textbox', { name: 'Most images per request' })).toBeNull();
  });

  it('makes a Transcription section that sends the audio as a file part and reads text', async () => {
    await openNew();
    await userEvent.click(screen.getByRole('checkbox', { name: 'Goes in: Audio' }));
    await userEvent.click(screen.getByRole('checkbox', { name: 'Comes out: Text' }));
    // Text goes in too, so chat gets a section beside transcription.
    expect(screen.getByRole('tab', { name: 'Chat' })).toBeTruthy();
    await userEvent.click(screen.getByRole('tab', { name: 'Transcription' }));
    expect((screen.getByRole('combobox', { name: 'Body type' }) as HTMLSelectElement).value).toBe('multipart');
    expect((screen.getByRole('textbox', { name: 'Field for file' }) as HTMLInputElement).value).toBe('file');
    expect((screen.getByRole('combobox', { name: 'Sent as (file)' }) as HTMLSelectElement).value).toBe('part');
    expect(screen.queryByRole('textbox', { name: 'Field for mask' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Insert file (already placed)' })).toBeTruthy();
    const types = within(screen.getByRole('combobox', { name: 'The result is' })).getAllByRole('option');
    expect(types.map((o) => o.textContent)).toEqual(['Text']);
    expect((screen.getByRole('textbox', { name: 'Where the text is' }) as HTMLInputElement).value).toBe('$.text');
    expect(screen.getByRole('textbox', { name: 'Where the seconds are' })).toBeTruthy();
  });

  it('makes an Embeddings section with vectors, token usage and one text per call', async () => {
    await openNew();
    await userEvent.click(screen.getByRole('checkbox', { name: 'Comes out: Embedding' }));
    expect(screen.getByRole('heading', { name: 'Embeddings: how to call the engine' })).toBeTruthy();
    const types = within(screen.getByRole('combobox', { name: 'The result is' })).getAllByRole('option');
    expect(types.map((o) => o.textContent)).toEqual(['A list of vectors']);
    expect((screen.getByRole('textbox', { name: 'Where the vectors are' }) as HTMLInputElement).value).toBe('$.embeddings');
    expect(screen.queryByRole('radio', { name: 'Starts a job' })).toBeNull();
    expect(screen.queryByRole('textbox', { name: 'Where several results are' })).toBeNull();
    expect(screen.getByRole('textbox', { name: 'Where the token count is' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Insert dimensions' })).toBeTruthy();
    const one = screen.getByRole('checkbox', { name: 'One text per call' });
    await userEvent.click(one);
    await userEvent.click(screen.getByRole('button', { name: 'JSON' }));
    const json = JSON.parse((screen.getByRole('textbox', { name: 'Whole template (JSON)' }) as HTMLTextAreaElement).value);
    expect(json.operations.embed.limits.one_input_per_call).toBe(true);
    expect(json.operations.embed.response.result).toEqual({ type: 'vectors', path: '$.embeddings' });
  });

  it('makes a Reranking section whose index and score paths come from an example item', async () => {
    await openNew();
    await userEvent.click(screen.getByRole('checkbox', { name: 'Goes in: Documents' }));
    await userEvent.click(screen.getByRole('checkbox', { name: 'Comes out: Score' }));
    expect(screen.getByRole('heading', { name: 'Reranking: how to call the engine' })).toBeTruthy();
    expect(bodyField().value).toContain('"documents": "{{documents}}"');
    const types = within(screen.getByRole('combobox', { name: 'The result is' })).getAllByRole('option');
    expect(types.map((o) => o.textContent)).toEqual(['A list of scores']);
    expect(screen.getByRole('textbox', { name: 'Where each index is' })).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Paste an example answer' }));
    fireEvent.change(screen.getByRole('textbox', { name: 'Example answer (JSON)' }), {
      target: { value: '{"ranking": [{"doc": 2, "s": 0.9}]}' },
    });
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Tapping a value fills' }), 'response.result.path');
    await userEvent.click(within(screen.getByTestId('ce-answer-tree')).getByRole('button', { name: 'Use $.ranking' }));
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Tapping a value fills' }), 'response.result.index');
    await userEvent.click(within(screen.getByTestId('ce-answer-tree')).getByRole('button', { name: 'Use $.ranking[0].doc' }));
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Tapping a value fills' }), 'response.result.score');
    await userEvent.click(within(screen.getByTestId('ce-answer-tree')).getByRole('button', { name: 'Use $.ranking[0].s' }));
    expect((screen.getByRole('textbox', { name: 'Where the scores are' }) as HTMLInputElement).value).toBe('$.ranking');
    expect((screen.getByRole('textbox', { name: 'Where each index is' }) as HTMLInputElement).value).toBe('$.doc');
    expect((screen.getByRole('textbox', { name: 'Where each score is' }) as HTMLInputElement).value).toBe('$.s');
  });

  it('tests speech, embeddings and reranking with their own inputs and reports', async () => {
    const dataModel: CustomEngineModel = {
      ...saved,
      id: 'cm-9',
      name: 'data',
      template: { modalities: { in: ['text', 'documents'], out: ['audio', 'embedding', 'score'] }, operations: {} },
      operations: ['speech', 'embed', 'rerank'],
      warnings: null,
    };
    mocked.get.mockImplementation((path: string) =>
      path === `${base}/models` ? Promise.resolve({ models: [dataModel] }) : Promise.resolve([]),
    );
    const sent = { method: 'POST', path: '/', content_type: 'application/json', headers: null, body: {} };
    const reportOf = (operation: string, extra: Partial<TestReport>): TestReport => ({
      operation,
      request: sent,
      status: 200,
      raw_content_type: 'application/json',
      raw_response: '{}',
      duration_ms: 100,
      errors: null,
      ...extra,
    });
    renderPage();
    const row = (await screen.findByText('data')).closest('tr') as HTMLElement;
    await userEvent.click(within(row).getByRole('button', { name: 'Test' }));
    expect(screen.queryByRole('textbox', { name: 'Prompt' })).toBeNull();

    // Speech: the text to speak, then an audio preview.
    mocked.post.mockResolvedValueOnce(
      reportOf('speech', {
        normalized: {
          kind: 'audio',
          media: [{ content_type: 'audio/mpeg', bytes: 1200, preview_data_url: 'data:audio/mpeg;base64,AAAA' }],
          usage: { characters: 5 },
        },
      }),
    );
    await userEvent.type(screen.getByRole('textbox', { name: 'Text to speak' }), 'Hi there');
    await userEvent.click(screen.getByRole('button', { name: 'Run test' }));
    expect(mocked.post).toHaveBeenLastCalledWith(`${base}/models/cm-9/test`, {
      operation: 'speech',
      inputs: { input: 'Hi there' },
    });
    const audio = (await screen.findByTestId('ce-test-report')).querySelector('audio');
    expect(audio?.getAttribute('src')).toBe('data:audio/mpeg;base64,AAAA');
    expect(screen.getByText('Usage reported: characters: 5')).toBeTruthy();

    // Embeddings: one text per line, then the vector summary and the call count.
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Kind of work' }), 'embed');
    mocked.post.mockResolvedValueOnce(
      reportOf('embed', { calls: 2, normalized: { kind: 'vectors', count: 2, dims: 384, first: [0.1, -0.25, 0.5] } }),
    );
    fireEvent.change(screen.getByRole('textbox', { name: 'Texts, one per line' }), { target: { value: 'hello\n\nworld\n' } });
    await userEvent.click(screen.getByRole('button', { name: 'Test again' }));
    expect(mocked.post).toHaveBeenLastCalledWith(`${base}/models/cm-9/test`, {
      operation: 'embed',
      inputs: { texts: ['hello', 'world'] },
    });
    const vectors = await screen.findByTestId('ce-test-vectors');
    expect(within(vectors).getByText('384')).toBeTruthy();
    expect(within(vectors).getByText('0.1, -0.25, 0.5')).toBeTruthy();
    expect(screen.getByText('Janus made 2 calls to the engine, one per text.')).toBeTruthy();

    // Reranking: query and documents, then scores best first.
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Kind of work' }), 'rerank');
    mocked.post.mockResolvedValueOnce(
      reportOf('rerank', {
        normalized: {
          kind: 'scores',
          scores: [
            { index: 0, score: 0.2 },
            { index: 2, score: 0.9 },
          ],
        },
      }),
    );
    await userEvent.type(screen.getByRole('textbox', { name: 'Query' }), 'red fruit');
    fireEvent.change(screen.getByRole('textbox', { name: 'Documents, one per line' }), {
      target: { value: 'apple\nbanana\ncherry' },
    });
    await userEvent.click(screen.getByRole('button', { name: 'Test again' }));
    expect(mocked.post).toHaveBeenLastCalledWith(`${base}/models/cm-9/test`, {
      operation: 'rerank',
      inputs: { query: 'red fruit', documents: ['apple', 'banana', 'cherry'] },
    });
    const table = await screen.findByTestId('ce-test-scores');
    const rows = within(table)
      .getAllByRole('row')
      .slice(1)
      .map((r) => Array.from(r.querySelectorAll('td')).map((c) => c.textContent));
    expect(rows).toEqual([
      ['2', '0.9'],
      ['0', '0.2'],
    ]);
  });

  it('reports a transcript as text', async () => {
    const stt: CustomEngineModel = {
      ...saved,
      id: 'cm-8',
      name: 'stt',
      template: { modalities: { in: ['audio'], out: ['text'] }, operations: {} },
      operations: ['transcribe'],
      warnings: null,
    };
    mocked.get.mockImplementation((path: string) =>
      path === `${base}/models` ? Promise.resolve({ models: [stt] }) : Promise.resolve([]),
    );
    mocked.post.mockResolvedValueOnce({
      operation: 'transcribe',
      request: { method: 'POST', path: '/api/stt', content_type: 'multipart/form-data', headers: null, body: null },
      status: 200,
      raw_content_type: 'application/json',
      raw_response: '{"result": {"transcript": "hello"}}',
      duration_ms: 300,
      normalized: { kind: 'text', text: 'hello world' },
      errors: null,
    } satisfies TestReport);
    renderPage();
    const row = (await screen.findByText('stt')).closest('tr') as HTMLElement;
    await userEvent.click(within(row).getByRole('button', { name: 'Test' }));
    expect(screen.getByText('Optional. Leave empty to send a one-second test tone.')).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Run test' }));
    expect(mocked.post).toHaveBeenLastCalledWith(`${base}/models/cm-8/test`, { operation: 'transcribe', inputs: {} });
    expect((await screen.findByTestId('ce-test-text')).textContent).toBe('hello world');
  });

  it('makes a Chat section from Text in and Text out, with images only when Image goes in', async () => {
    await openNew();
    await userEvent.click(screen.getByRole('checkbox', { name: 'Comes out: Text' }));
    expect(screen.getByRole('heading', { name: 'Chat: how to call the engine' })).toBeTruthy();
    expect(bodyField().value).toContain('"prompt": "{{prompt_text}}"');
    expect(bodyField().value).toContain('"max_tokens": "{{max_tokens}}"');
    expect((screen.getByRole('textbox', { name: 'Where the reply is' }) as HTMLInputElement).value).toBe('$.text');
    expect(screen.queryByRole('radio', { name: 'Starts a job' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Insert prompt_text (already placed)' }).textContent).toContain('†');
    expect(screen.getByRole('button', { name: 'Insert messages' }).textContent).toContain('†');
    expect(screen.getByText(/One of messages and prompt_text is required\. messages/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Insert images' })).toBeNull();
    expect(screen.getByRole('textbox', { name: 'Where the prompt token count is' })).toBeTruthy();
    expect(screen.getByRole('textbox', { name: 'Where the reply token count is' })).toBeTruthy();
    // prompt_text is placed, so the conversation format shows.
    const format = screen.getByRole('combobox', { name: 'Conversation format' }) as HTMLSelectElement;
    expect(format.value).toBe('plain');
    fireEvent.change(bodyField(), { target: { value: '{"messages": "{{messages}}"}' } });
    expect(screen.queryByRole('combobox', { name: 'Conversation format' })).toBeNull();
    await userEvent.click(screen.getByRole('checkbox', { name: 'Goes in: Image' }));
    expect(screen.getByRole('button', { name: 'Insert images' })).toBeTruthy();
  });

  it('writes the finish map and the streaming settings into the template', async () => {
    await openNew();
    await userEvent.click(screen.getByRole('checkbox', { name: 'Comes out: Text' }));
    fireEvent.change(screen.getByRole('textbox', { name: 'Where the finish reason is' }), { target: { value: '$.output.stop' } });
    await userEvent.click(screen.getByRole('button', { name: 'Add value' }));
    fireEvent.change(screen.getByRole('textbox', { name: 'Engine value' }), { target: { value: 'max_len' } });
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'max_len means' }), 'Too long');
    const stream = screen.getByTestId('ce-stream');
    expect(within(stream).queryByRole('textbox', { name: 'Where each new piece of text is' })).toBeNull();
    await userEvent.selectOptions(within(stream).getByRole('combobox', { name: 'How it streams' }), 'One JSON object per line');
    fireEvent.change(within(stream).getByRole('textbox', { name: 'Where each new piece of text is' }), {
      target: { value: '$.piece' },
    });
    fireEvent.change(within(stream).getByRole('textbox', { name: 'Where the last-event flag is' }), {
      target: { value: '$.done' },
    });
    fireEvent.change(within(stream).getByRole('textbox', { name: 'Extra body fields when streaming' }), {
      target: { value: '{"stream": true}' },
    });
    fireEvent.change(within(stream).getByRole('textbox', { name: 'Where the reply token count is in an event' }), {
      target: { value: '$.counts.out' },
    });
    await userEvent.click(within(stream).getByRole('checkbox', { name: 'The engine only streams' }));
    await userEvent.click(screen.getByRole('button', { name: 'JSON' }));
    const json = JSON.parse((screen.getByRole('textbox', { name: 'Whole template (JSON)' }) as HTMLTextAreaElement).value);
    expect(json.operations.chat.response.finish).toBe('$.output.stop');
    expect(json.operations.chat.response.finish_map).toEqual({ max_len: 'length' });
    expect(json.operations.chat.stream).toEqual({
      format: 'ndjson',
      delta: '$.piece',
      done_path: '$.done',
      body: { stream: true },
      usage: { completion_tokens: '$.counts.out' },
      always: true,
    });
  });

  it('fills a stream path from one pasted event line', async () => {
    await openNew();
    await userEvent.click(screen.getByRole('checkbox', { name: 'Comes out: Text' }));
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'How it streams' }), 'Server-sent events');
    await userEvent.click(screen.getByRole('button', { name: 'Paste an example answer' }));
    fireEvent.change(screen.getByRole('textbox', { name: 'Example answer (JSON)' }), {
      target: { value: 'data: {"token": {"text": "Hi"}}' },
    });
    await userEvent.selectOptions(
      screen.getByRole('combobox', { name: 'Tapping a value fills' }),
      'Where each new piece of text is',
    );
    await userEvent.click(screen.getByRole('button', { name: 'Use $.token.text' }));
    expect((screen.getByRole('textbox', { name: 'Where each new piece of text is' }) as HTMLInputElement).value).toBe(
      '$.token.text',
    );
  });

  it('tests chat and reports the reply, finish, usage and the stream', async () => {
    const chat: CustomEngineModel = {
      ...saved,
      id: 'cm-7',
      name: 'tiny-chat',
      template: { modalities: { in: ['text'], out: ['text'] }, operations: {} },
      operations: ['chat'],
      warnings: null,
    };
    mocked.get.mockImplementation((path: string) =>
      path === `${base}/models` ? Promise.resolve({ models: [chat] }) : Promise.resolve([]),
    );
    mocked.post.mockResolvedValueOnce({
      operation: 'chat',
      request: { method: 'POST', path: '/api/complete', content_type: 'application/json', headers: null, body: { prompt: 'x' } },
      status: 200,
      raw_content_type: 'application/json',
      raw_response: '{"output": {"text": "Hello there", "stop": "eos"}}',
      duration_ms: 120,
      normalized: {
        kind: 'chat',
        text: 'Hello there',
        finish: 'stop',
        finish_raw: 'eos',
        usage: { prompt_tokens: 7, completion_tokens: 2 },
        stream: {
          status: 200,
          content_type: 'application/x-ndjson',
          text: 'Hello there',
          finish: 'length',
          finish_raw: 'max_len',
          events: 3,
          first_events: ['{"piece": "Hello"}', '{"piece": " there"}', '{"done": true, "stop": "max_len"}'],
          done: true,
        },
      },
      errors: null,
    } satisfies TestReport);
    renderPage();
    const row = (await screen.findByText('tiny-chat')).closest('tr') as HTMLElement;
    await userEvent.click(within(row).getByRole('button', { name: 'Test' }));
    await userEvent.type(screen.getByRole('textbox', { name: 'Message' }), 'Hi there');
    await userEvent.click(screen.getByRole('button', { name: 'Run test' }));
    expect(mocked.post).toHaveBeenLastCalledWith(`${base}/models/cm-7/test`, {
      operation: 'chat',
      inputs: { prompt: 'Hi there' },
    });
    const report = await screen.findByTestId('ce-test-chat');
    expect(within(report).getByTestId('ce-test-text').textContent).toBe('Hello there');
    expect(within(report).getByText('stop (the engine said eos)')).toBeTruthy();
    expect(within(report).getByText('prompt 7, reply 2')).toBeTruthy();
    const stream = within(report).getByTestId('ce-test-stream');
    expect(within(stream).getByText('3')).toBeTruthy();
    expect(within(stream).getByText('length (the engine said max_len)')).toBeTruthy();
    expect(within(stream).getByText('Yes')).toBeTruthy();
    expect(within(stream).getByText('Not reported: Janus will estimate them')).toBeTruthy();
    expect(within(report).getByTestId('ce-test-stream-text').textContent).toBe('Hello there');
    expect(within(report).getByTestId('ce-test-events').textContent).toContain('{"done": true, "stop": "max_len"}');
  });
});
