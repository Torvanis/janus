/**
 * Administration → Chat with more than one person, tab and window: a save
 * carries only what was changed, and what was typed is never lost in silence.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Link, MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api, ApiError } from '../../lib/api';
import { SessionContext } from '../../app/session';
import { ToastProvider } from '../../components/ui';
import { CHAT_ADMIN_KEY, ChatAdminPage, type ChatAdminDoc } from './ChatAdmin';
import { same } from './chatEdits';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

/** What Janus has stored; a PUT of a test changes it as the server does. */
let stored: ChatAdminDoc;
let clock = 0;
const models = ['alpha', 'beta', 'gone'];
let enabled: string[];

function store(patch: Record<string, unknown>): ChatAdminDoc {
  const next = { ...stored } as Record<string, unknown>;
  for (const [k, v] of Object.entries(patch)) {
    if (k === 'base') continue;
    next[k] = k === 'models' || k === 'web_pages' ? { ...(next[k] as object), ...(v as object) } : v;
  }
  stored = { ...(next as unknown as ChatAdminDoc), updated_at: `2026-12-31T10:00:${String(++clock).padStart(2, '0')}Z` };
  return stored;
}

beforeEach(() => {
  enabled = ['alpha', 'beta'];
  stored = {
    enabled: true,
    access: { mode: 'everyone', groups: [], teams: [], users: [], message: '' },
    default_model: '',
    temporary_ttl_hours: 24,
    shares_enabled: true,
    export_enabled: true,
    personal_plans: true,
    org_instructions: '',
    starter_prompts: [],
    tools_off: [],
    search: { enabled: false, provider: 'brave', url: '', max_results: 5 },
    search_keys_set: { brave: true, exa: false, tavily: false },
    web_pages: {
      allow_private: false,
      allow_networks: [],
      deny_networks: [],
      allow_domains: [],
      deny_domains: [],
      ports: [],
      https_only: false,
      tls_trust: '',
    },
    web_page_proxy: 'http://old.example:3128',
    models: { beta: { hidden: true } },
    updated_at: '2026-12-31T10:00:00Z',
    access_licensed: true,
  };
  mocked.get.mockImplementation(async (path: string) => {
    if (path === '/api/v1/admin/chat') return stored as never;
    if (path === '/api/v1/admin/models')
      return {
        models: models.map((name) => ({
          id: name,
          name,
          display_name: '',
          status: enabled.includes(name) ? 'enabled' : 'disabled',
          modalities: ['chat'],
          upstream_name: 'local',
        })),
      } as never;
    if (path === '/api/v1/admin/managed-models') return { managed_models: [] } as never;
    if (path.startsWith('/api/v1/admin/grants')) return { grants: models.map((m) => ({ id: m, model_id: m })) } as never;
    if (path === '/api/v1/admin/chat/features') return { gaps: [] } as never;
    return {} as never;
  });
  mocked.put.mockImplementation(async (_path: string, body: unknown) => store(body as Record<string, unknown>) as never);
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.clearAllMocks();
});

function open(path: string) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const me = { id: 'a', role: 'admin', teams: [], license: { edition: 'business', features: [], restricted: false } } as never;
  render(
    <QueryClientProvider client={qc}>
      <SessionContext.Provider value={{ me, config: null, loading: false, error: null, refresh: () => {} }}>
        <ToastProvider>
          <MemoryRouter initialEntries={[path]}>
            <Link to="/elsewhere">Leave</Link>
            <Routes>
              <Route path="/admin/chat" element={<ChatAdminPage />} />
              <Route path="/admin/chat/:tab" element={<ChatAdminPage />} />
              <Route path="/elsewhere" element={<p>Another page</p>} />
            </Routes>
          </MemoryRouter>
        </ToastProvider>
      </SessionContext.Provider>
    </QueryClientProvider>,
  );
  /** Another administrator, or another tab, saved this. */
  const elsewhere = async (patch: Partial<ChatAdminDoc>) => {
    store(patch as Record<string, unknown>);
    await act(async () => qc.refetchQueries({ queryKey: CHAT_ADMIN_KEY, exact: true }));
  };
  return { elsewhere };
}
const save = () => fireEvent.click(screen.getByRole('button', { name: 'Save' }));
const sent = (n = 0) => mocked.put.mock.calls[n]?.[1];
const saved = (n = 1) => waitFor(() => expect(mocked.put).toHaveBeenCalledTimes(n));
const instructions = () => screen.getByLabelText('Instructions for every chat') as HTMLTextAreaElement;
const tab = (name: string) => fireEvent.click(screen.getByRole('tab', { name }));

describe('a save carries only what was changed, and what that was before', () => {
  it('General', async () => {
    open('/admin/chat');
    fireEvent.change(await screen.findByLabelText('Instructions for every chat'), { target: { value: 'Be brief.' } });
    save();
    await saved();
    expect(sent()).toEqual({ org_instructions: 'Be brief.', base: { org_instructions: '' } });
    await waitFor(() => expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(true));
    expect(instructions().value).toBe('Be brief.');
  });

  it('Models: one entry per model, and an emptied one is cleared', async () => {
    open('/admin/chat/models');
    fireEvent.click(await screen.findByLabelText('Recommend alpha'));
    fireEvent.click(screen.getByLabelText('Show beta in Chat'));
    save();
    await saved();
    expect(sent()).toEqual({
      models: { alpha: { recommended: true }, beta: {} },
      base: { models: { alpha: null, beta: { hidden: true } } },
    });
  });

  it('Models: a change taken back is no change', async () => {
    open('/admin/chat/models');
    fireEvent.click(await screen.findByLabelText('Recommend alpha'));
    fireEvent.click(screen.getByLabelText('Recommend alpha'));
    expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('Tools: a new key goes with the service it is for', async () => {
    open('/admin/chat/tools');
    fireEvent.click(await screen.findByLabelText('X search'));
    fireEvent.change(screen.getByLabelText('API key'), { target: { value: 'k-1' } });
    save();
    await saved();
    const search = { enabled: false, provider: 'brave', url: '', max_results: 5 };
    expect(sent()).toEqual({ tools_off: ['x_search'], search, search_key: 'k-1', base: { tools_off: [], search } });
    await waitFor(() => expect((screen.getByLabelText('API key') as HTMLInputElement).value).toBe(''));
  });

  it('Web pages: one entry per rule, and the proxy', async () => {
    open('/admin/chat/web');
    fireEvent.click(await screen.findByLabelText('HTTPS only'));
    fireEvent.change(screen.getByLabelText('Web proxy'), { target: { value: 'http://new.example:3128' } });
    save();
    await saved();
    expect(sent()).toEqual({
      web_pages: { https_only: true },
      web_proxy: 'http://new.example:3128',
      base: { web_pages: { https_only: false }, web_page_proxy: 'http://old.example:3128' },
    });
  });

  it('Who can use Chat', async () => {
    const access = { mode: 'restricted' as const, groups: [], teams: [], users: ['u1'], message: '' };
    stored = { ...stored, access };
    open('/admin/chat/access');
    await userEvent.click(await screen.findByRole('radio', { name: /Everyone/ }));
    save();
    await saved();
    expect(sent()).toEqual({ access: { ...access, mode: 'everyone' }, base: { access } });
  });
});

describe('what was typed', () => {
  it('stays when the settings are read again and something else changed', async () => {
    const { elsewhere } = open('/admin/chat');
    fireEvent.change(await screen.findByLabelText('Instructions for every chat'), { target: { value: 'You are kind.' } });
    await elsewhere({
      export_enabled: false,
      voice_choices: { models: [{ name: 'gpt-live', label: 'v', kind: 'k' }], voices: {} },
    });
    // What was not touched here follows.
    await waitFor(() => expect((screen.getByLabelText('Export') as HTMLInputElement).checked).toBe(false));
    expect(instructions().value).toBe('You are kind.');
    expect(screen.getByLabelText('gpt-live')).toBeTruthy();
    save();
    await saved();
    expect(sent()).toEqual({ org_instructions: 'You are kind.', base: { org_instructions: '' } });
  });

  it('stays when another tab is opened, on every tab', async () => {
    open('/admin/chat');
    fireEvent.change(await screen.findByLabelText('Instructions for every chat'), { target: { value: 'You are kind.' } });
    tab('Tools');
    fireEvent.change(await screen.findByLabelText('API key'), { target: { value: 'k-1' } });
    tab('Web pages');
    fireEvent.change(await screen.findByLabelText('Never these sites'), { target: { value: 'a.example' } });
    tab('Models');
    fireEvent.click(await screen.findByLabelText('Recommend alpha'));
    tab('General');
    expect(instructions().value).toBe('You are kind.');
    tab('Tools');
    expect((screen.getByLabelText('API key') as HTMLInputElement).value).toBe('k-1');
    tab('Web pages');
    expect((screen.getByLabelText('Never these sites') as HTMLTextAreaElement).value).toBe('a.example');
    tab('Models');
    expect((screen.getByLabelText('Recommend alpha') as HTMLInputElement).checked).toBe(true);
    // Saving one tab leaves the others as they are.
    save();
    await saved();
    expect(sent()).toEqual({ models: { alpha: { recommended: true } }, base: { models: { alpha: null } } });
    tab('General');
    expect(instructions().value).toBe('You are kind.');
  });

  it('is asked about before a link leaves the page', async () => {
    const ask = vi.spyOn(window, 'confirm').mockReturnValue(false);
    open('/admin/chat');
    await screen.findByLabelText('Instructions for every chat');
    fireEvent.change(instructions(), { target: { value: 'You are kind.' } });
    tab('Models');
    fireEvent.click(screen.getByText('Leave'));
    expect(ask).toHaveBeenCalledTimes(1);
    expect(screen.queryByText('Another page')).toBeNull();
    ask.mockReturnValue(true);
    fireEvent.click(screen.getByText('Leave'));
    expect(screen.getByText('Another page')).toBeTruthy();
  });

  it('while a save is under way is kept as a change of its own', async () => {
    let answer = () => {};
    mocked.put.mockImplementationOnce(
      (_path: string, body: unknown) =>
        new Promise((done) => (answer = () => done(store(body as Record<string, unknown>) as never))) as never,
    );
    open('/admin/chat');
    fireEvent.change(await screen.findByLabelText('Instructions for every chat'), { target: { value: 'One.' } });
    save();
    await saved();
    fireEvent.change(instructions(), { target: { value: 'One. Two.' } });
    await act(async () => answer());
    await waitFor(() => expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(false));
    expect(instructions().value).toBe('One. Two.');
    save();
    await saved(2);
    expect(sent(1)).toEqual({ org_instructions: 'One. Two.', base: { org_instructions: 'One.' } });
  });
});

describe('two administrators on the same setting', () => {
  const refuse = () =>
    mocked.put.mockRejectedValueOnce(
      new ApiError(409, {
        code: 'request.invalid',
        message: 'Somebody else changed these settings.',
        type: '',
        param: 'org_instructions',
      }),
    );

  it('the second one is told, keeps the text, and decides', async () => {
    open('/admin/chat');
    fireEvent.change(await screen.findByLabelText('Instructions for every chat'), { target: { value: 'Mine.' } });
    store({ org_instructions: 'Theirs.' });
    refuse();
    save();
    const note = await screen.findByText(/Somebody else changed one of these settings while you were editing/);
    expect(note.getAttribute('role')).toBe('alert');
    expect(instructions().value).toBe('Mine.');
    save();
    await saved(2);
    expect(sent(1)).toEqual({ org_instructions: 'Mine.', base: { org_instructions: 'Theirs.' } });
    await waitFor(() => expect(screen.queryByText(/while you were editing/)).toBeNull());
  });

  it('discarding shows what the other one saved', async () => {
    open('/admin/chat');
    fireEvent.change(await screen.findByLabelText('Instructions for every chat'), { target: { value: 'Mine.' } });
    store({ org_instructions: 'Theirs.' });
    refuse();
    save();
    await screen.findByText(/while you were editing/);
    fireEvent.click(screen.getByRole('button', { name: 'Discard changes' }));
    expect(instructions().value).toBe('Theirs.');
    expect(screen.queryByText(/while you were editing/)).toBeNull();
  });
});

describe('a stored choice that cannot be used now', () => {
  it('is shown as such, and can be cleared', async () => {
    stored = { ...stored, default_model: 'gone', describe_model: 'gone', naming: 'model', naming_model: 'gone' };
    open('/admin/chat');
    const list = (await screen.findByLabelText('Default model')) as HTMLSelectElement;
    await waitFor(() => expect(list.selectedOptions[0]?.textContent).toBe('gone (not available now)'));
    fireEvent.change(list, { target: { value: '' } });
    save();
    await saved();
    expect(sent()).toEqual({ default_model: '', base: { default_model: 'gone' } });
    await waitFor(() => expect(within(list).queryByText(/not available now/)).toBeNull());
    tab('Tools');
    for (const name of ['Describe videos with', 'Naming model'])
      expect(((await screen.findByLabelText(name)) as HTMLSelectElement).selectedOptions[0]?.textContent).toBe(
        'gone (not available now)',
      );
  });

  it('voice: the default model and the default voice', async () => {
    const live = { name: 'gpt-live', label: 'gpt-live', kind: 'openai_live' };
    const voices = { openai_live: [{ id: 'halo', label: 'Halo' }] };
    stored = { ...stored, voice_model: 'grok-voice', voice_name: 'ara', voice_choices: { models: [live], voices } };
    open('/admin/chat');
    const model = (await screen.findByLabelText('Default voice model')) as HTMLSelectElement;
    expect(model.selectedOptions[0]?.textContent).toBe('grok-voice (not available now)');
    const voice = screen.getByLabelText('Default voice') as HTMLSelectElement;
    expect(voice.selectedOptions[0]?.textContent).toBe('ara (not available now)');
    fireEvent.change(model, { target: { value: '' } });
    fireEvent.change(voice, { target: { value: '' } });
    save();
    await saved();
    expect(sent()).toEqual({ voice_model: '', voice_name: '', base: { voice_model: 'grok-voice', voice_name: 'ara' } });
  });
});

it('compares settings whatever the order of their fields', () => {
  expect(same({ a: 1, b: [1, { c: 2 }] }, { b: [1, { c: 2 }], a: 1, d: undefined })).toBe(true);
  expect(same([1, 2], [1])).toBe(false);
  expect(same({}, undefined)).toBe(false);
  expect(same([], {})).toBe(false);
});
