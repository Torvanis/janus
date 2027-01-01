import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import { SessionContext } from '../../app/session';
import { ToastProvider } from '../../components/ui';
import { ChatAdminPage, type ChatAdminDoc } from './ChatAdmin';
import { GrantsPage } from './Grants';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

const baseDoc: ChatAdminDoc = {
  enabled: true,
  access: { mode: 'everyone', groups: [], teams: [], users: [], message: '' },
  default_model: '',
  temporary_ttl_hours: 24,
  shares_enabled: true,
  export_enabled: true,
  personal_plans: true,
  org_instructions: '',
  starter_prompts: [],
  models: {},
  access_licensed: false,
};

const grant = {
  id: 'g1',
  model_id: 'm1',
  model_kind: 'model',
  model_name: 'qwen-27b',
  upstream_name: 'local',
  grantee_type: 'all_users',
  grantee_id: '',
  grantee_name: 'All users',
  created_at: '2026-10-20T00:00:00Z',
  chat_name: '',
  chat_description: '',
};

function mockGets(doc: ChatAdminDoc) {
  mocked.get.mockImplementation(async (path: string) => {
    if (path === '/api/v1/admin/chat') return doc as never;
    if (path === '/api/v1/admin/models')
      return {
        models: [
          { id: 'm1', name: 'qwen-27b', display_name: '', status: 'enabled', modalities: ['chat'], upstream_name: 'local' },
        ],
      } as never;
    if (path === '/api/v1/admin/managed-models') return { managed_models: [] } as never;
    if (path.startsWith('/api/v1/admin/grants')) return { grants: [grant] } as never;
    if (path.startsWith('/api/v1/admin/groups')) return { groups: [] } as never;
    throw new Error(`unexpected GET ${path}`);
  });
}

function renderAt(path: string, edition = 'community') {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const me = { id: 'a', role: 'admin', teams: [], license: { edition, features: [], restricted: false } } as never;
  return render(
    <QueryClientProvider client={qc}>
      <SessionContext.Provider value={{ me, config: null, loading: false, error: null, refresh: () => {} }}>
        <ToastProvider>
          <MemoryRouter initialEntries={[path]}>
            <Routes>
              <Route path="/admin/chat" element={<ChatAdminPage />} />
              <Route path="/admin/chat/:tab" element={<ChatAdminPage />} />
              <Route path="/admin/grants" element={<GrantsPage />} />
            </Routes>
          </MemoryRouter>
        </ToastProvider>
      </SessionContext.Provider>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('Administration → Chat', () => {
  it('saves general settings: off switch, instructions and suggestions', async () => {
    mockGets(baseDoc);
    mocked.put.mockImplementation(async (_p: string, body: unknown) => ({ ...(body as object) }) as never);
    const user = userEvent.setup();
    renderAt('/admin/chat');
    const save = await screen.findByRole('button', { name: 'Save' });
    expect((save as HTMLButtonElement).disabled).toBe(true);
    await user.click(screen.getByLabelText('Janus Chat is on'));
    await user.type(screen.getByLabelText('Instructions for every chat'), 'Be brief.');
    await user.type(screen.getByLabelText('Suggestion 1'), 'Summarize a document');
    await user.click(screen.getByLabelText('Export'));
    await user.click(save);
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const body = mocked.put.mock.calls[0]?.[1] as ChatAdminDoc;
    expect(body.enabled).toBe(false);
    expect(body.org_instructions).toBe('Be brief.');
    expect(body.starter_prompts).toEqual(['Summarize a document']);
    expect(body.export_enabled).toBe(false);
  });

  it('every feature people can use is on by default and can be turned off for everyone', async () => {
    mockGets(baseDoc);
    mocked.put.mockImplementation(async (_p: string, body: unknown) => ({ ...(body as object) }) as never);
    const user = userEvent.setup();
    renderAt('/admin/chat');
    await screen.findByRole('heading', { name: 'What people can use' });
    const labels = [
      'Attach files',
      'Deep research',
      'Compare',
      'Their own instructions',
      'Choose thinking effort',
      'Temporary chats',
    ];
    for (const l of labels) {
      const box = screen.getByLabelText(l) as HTMLInputElement;
      expect(box.checked).toBe(true);
      await user.click(box);
    }
    // The temporary-chat lifetime has nothing to apply to once they are off.
    expect((screen.getByLabelText('Keep temporary chats for') as HTMLSelectElement).disabled).toBe(true);
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const body = mocked.put.mock.calls[0]?.[1] as ChatAdminDoc;
    expect(body).toMatchObject({
      attachments_enabled: false,
      research_enabled: false,
      compare_enabled: false,
      instructions_enabled: false,
      effort_enabled: false,
      temporary_enabled: false,
    });
  });

  it('voice calls: on or off, which models, and the usual voice', async () => {
    const live = { name: 'gpt-live', label: 'gpt-live', kind: 'openai_live' };
    const realtime = { name: 'gpt-realtime', label: 'gpt-realtime', kind: 'openai_realtime' };
    mockGets({
      ...baseDoc,
      voice_enabled: true,
      voice_models: [],
      voice_model: '',
      voice_name: '',
      voice_choices: {
        models: [live, realtime],
        voices: { openai_live: [{ id: 'halo', label: 'Halo' }], openai_realtime: [{ id: 'cedar', label: 'Cedar' }] },
      },
    });
    mocked.put.mockImplementation(async (_p: string, body: unknown) => ({ ...(body as object) }) as never);
    const user = userEvent.setup();
    renderAt('/admin/chat');
    await user.click(await screen.findByLabelText('gpt-realtime'));
    // The last one stays: turning voice off is the switch above.
    expect((screen.getByLabelText('gpt-live') as HTMLInputElement).disabled).toBe(true);
    await user.selectOptions(screen.getByLabelText('Default voice model'), 'gpt-live');
    await user.selectOptions(screen.getByLabelText('Default voice'), 'halo');
    // Before it is saved.
    expect((screen.getByRole('button', { name: 'Play a sample of Halo' }) as HTMLButtonElement).disabled).toBe(false);
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    expect(mocked.put.mock.calls[0]?.[1]).toMatchObject({
      voice_models: ['gpt-live'],
      voice_model: 'gpt-live',
      voice_name: 'halo',
    });
    await user.click(screen.getByRole('checkbox', { name: 'Voice calls' }));
    expect((screen.getByLabelText('Default voice') as HTMLSelectElement).disabled).toBe(true);
    expect((screen.getByRole('button', { name: 'Play a sample of Halo' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('voices from two speech models: added, made the default, and removed', async () => {
    mockGets({
      ...baseDoc,
      voice_enabled: true,
      voice_models: [],
      voice_model: '',
      voice_name: '',
      voice_steps: [],
      voice_choices: {
        models: [],
        voices: {},
        listen: [
          { name: 'whisper', live: false },
          { name: 'voxtral', live: true },
        ],
        speak: [{ name: 'kokoro', live: false }],
      },
    });
    mocked.put.mockImplementation(async (_p: string, body: unknown) => ({ ...(body as object) }) as never);
    const user = userEvent.setup();
    renderAt('/admin/chat');
    expect(await screen.findByText(/No voice model is enabled yet/)).toBeTruthy();
    expect(screen.queryByLabelText('Default voice model')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Add a voice' }));
    await user.type(screen.getByLabelText(/^Name/), 'Our voice');
    await user.selectOptions(screen.getByLabelText(/^Speech to text/), 'voxtral');
    expect(screen.getByText('Words appear while people speak.')).toBeTruthy();
    await user.click(screen.getByLabelText('This model can listen live'));
    expect(screen.getByText('Words appear after each pause.')).toBeTruthy();
    expect((screen.getByLabelText(/^Text to speech/) as HTMLSelectElement).value).toBe('kokoro');
    await user.selectOptions(screen.getByLabelText('Default voice model'), 'Our voice');
    expect(screen.queryByLabelText('Default voice')).toBeNull(); // it is chosen above
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const saved = mocked.put.mock.calls[0]?.[1] as { voice_model: string; voice_steps: { id: string }[] };
    expect(saved.voice_steps).toMatchObject([{ name: 'Our voice', listen: 'voxtral', speak: 'kokoro', live: 'off' }]);
    expect(saved.voice_model).toBe(`steps:${saved.voice_steps[0]!.id}`);
    await user.click(screen.getByRole('button', { name: 'Remove Our voice' }));
    expect(screen.queryByLabelText('Default voice model')).toBeNull();
  });

  it('web pages: edits the rules, shows a field a variable set as locked, and saves the proxy write-only', async () => {
    const policy = {
      default: false,
      allow_private: false,
      allow_networks: [],
      deny_networks: ['10.9.0.0/16'],
      allow_domains: [],
      deny_domains: [],
      ports: ['80', '443', '8080', '8443'],
      https_only: false,
      proxy: '',
      tls_trust: 'system' as const,
    };
    mockGets({
      ...baseDoc,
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
      web_page_policy: policy,
      web_page_locks: { deny_networks: 'JANUS_WEB_DENY_NETWORKS' },
      web_page_proxy: '',
    });
    mocked.put.mockImplementation(async (_p: string, body: unknown) => body as never);
    const user = userEvent.setup();
    renderAt('/admin/chat/web');
    const nets = (await screen.findByLabelText('Only these networks')) as HTMLTextAreaElement;
    await user.type(nets, '10.20.0.0/16{Enter}192.168.5.7');
    const deny = screen.getByLabelText('Never these networks') as HTMLTextAreaElement;
    expect(deny.disabled).toBe(true);
    expect(deny.value).toBe('10.9.0.0/16');
    expect(screen.getByText(/Set by JANUS_WEB_DENY_NETWORKS when Janus started/)).toBeTruthy();
    await user.click(screen.getByLabelText('Private networks and internal names'));
    await user.type(screen.getByLabelText('Ports'), '443, 9443');
    await user.type(screen.getByLabelText('Web proxy'), 'http://u:pw@proxy.corp:3128');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const body = mocked.put.mock.calls[0]?.[1] as ChatAdminDoc;
    expect(body.web_pages).toMatchObject({
      allow_private: true,
      allow_networks: ['10.20.0.0/16', '192.168.5.7'],
      ports: ['443', '9443'],
    });
    expect(body.web_proxy).toBe('http://u:pw@proxy.corp:3128');
  });

  it('tools are on by default; turning one off saves it in tools_off', async () => {
    mockGets(baseDoc);
    mocked.put.mockImplementation(async (_p: string, body: unknown) => body as never);
    const user = userEvent.setup();
    renderAt('/admin/chat/tools');
    const web = (await screen.findByLabelText('Web search')) as HTMLInputElement;
    expect(web.checked).toBe(true);
    expect((screen.getByLabelText('Let chat models make images') as HTMLInputElement).checked).toBe(true);
    await user.click(screen.getByLabelText('X search'));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    expect((mocked.put.mock.calls[0]?.[1] as ChatAdminDoc).tools_off).toEqual(['x_search']);
  });

  it('Search past chats is on by default and can be turned off for everyone', async () => {
    mockGets(baseDoc);
    mocked.put.mockImplementation(async (_p: string, body: unknown) => body as never);
    const user = userEvent.setup();
    renderAt('/admin/chat/tools');
    const history = (await screen.findByLabelText('Search past chats')) as HTMLInputElement;
    expect(history.checked).toBe(true);
    await user.click(history);
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    expect((mocked.put.mock.calls[0]?.[1] as ChatAdminDoc).tools_off).toEqual(['chat_history']);
  });

  it('chat names: own model by default; one model for every chat explains what it sees, and saves', async () => {
    mockGets({ ...baseDoc, naming: 'same_model' });
    mocked.put.mockImplementation(async (_p: string, body: unknown) => body as never);
    const user = userEvent.setup();
    renderAt('/admin/chat/tools');
    const mode = (await screen.findByLabelText('Name chats with')) as HTMLSelectElement;
    expect(mode.value).toBe('same_model');
    expect(screen.getByText(/nothing goes anywhere/)).toBeTruthy();
    await user.selectOptions(mode, 'model');
    expect(screen.getByText(/never replies, files or/)).toBeTruthy();
    expect(screen.getByText(/Security Gateway had any finding/)).toBeTruthy();
    await user.selectOptions(screen.getByLabelText('Naming model'), 'qwen-27b');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const sent = mocked.put.mock.calls[0]?.[1] as ChatAdminDoc;
    expect([sent.naming, sent.naming_model]).toEqual(['model', 'qwen-27b']);
  });

  it('one switch covers web search, X search and the page reader at the provider', async () => {
    mockGets({ ...baseDoc, provider_search: true, tools_off: ['web_search'] });
    mocked.put.mockImplementation(async (_p: string, body: unknown) => body as never);
    const user = userEvent.setup();
    renderAt('/admin/chat/tools');
    const all = (await screen.findByLabelText("Let a model's provider search the web and X, and open pages")) as HTMLInputElement;
    const x = screen.getByLabelText('X search') as HTMLInputElement;
    // It is about more than web search, so it works with that one off.
    expect([all.checked, all.disabled, x.checked, x.disabled]).toEqual([true, false, true, false]);
    await user.click(all);
    expect([all.checked, x.checked, x.disabled]).toEqual([false, false, true]);
    expect(screen.getByText(/^Off, because models' providers may not search X/)).toBeTruthy();
    // X search keeps its own setting for when the switch is on again.
    await user.click(screen.getByRole('button', { name: /^Save/ }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const sent = mocked.put.mock.calls[0]![1] as Record<string, unknown>;
    expect(sent.provider_search).toBe(false);
    expect(sent.tools_off).toBeUndefined();
    await user.click(all);
    expect([x.checked, x.disabled]).toEqual([true, false]);
  });

  it('web search for other models: off by default, key links, key never shown, test first', async () => {
    mockGets({
      ...baseDoc,
      search: { enabled: false, provider: '', url: '', max_results: 5 },
      search_keys_set: { brave: false },
    });
    mocked.put.mockImplementation(async (_p: string, body: unknown) => body as never);
    mocked.post.mockResolvedValue({
      ok: true,
      ms: 312,
      results: [{ title: 'Talks resume', url: 'https://apnews.com/a', snippet: 's' }],
    } as never);
    const user = userEvent.setup();
    renderAt('/admin/chat/tools');
    expect(await screen.findByText('Choose a service to see how to set it up.')).toBeTruthy();
    await user.click(screen.getByLabelText(/Brave Search/));
    const useIt = screen.getByLabelText('Use this search for models without their own') as HTMLInputElement;
    expect(useIt.checked).toBe(false);
    const link = screen.getByRole('link', { name: /Get a Brave Search key/ });
    expect(link.getAttribute('href')).toBe('https://api-dashboard.search.brave.com/app/keys');
    expect(link.getAttribute('rel')).toContain('noopener');
    expect((screen.getByRole('button', { name: 'Test search' }) as HTMLButtonElement).disabled).toBe(true);
    const keyInput = screen.getByLabelText('API key') as HTMLInputElement;
    expect(keyInput.type).toBe('password');
    await user.type(keyInput, 'BSA-123');
    await user.click(screen.getByRole('button', { name: 'Test search' }));
    expect(await screen.findByText(/Works — 1 results in 312 ms/)).toBeTruthy();
    expect(mocked.post).toHaveBeenCalledWith(
      '/api/v1/admin/chat/search-test',
      expect.objectContaining({ provider: 'brave', key: 'BSA-123' }),
    );
    await user.click(useIt);
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const sent = mocked.put.mock.calls[0]?.[1] as ChatAdminDoc;
    expect(sent.search).toMatchObject({ enabled: true, provider: 'brave' });
    expect(sent.search_key).toBe('BSA-123');
  });

  it('curates models: hide, category, recommended', async () => {
    mockGets(baseDoc);
    mocked.put.mockImplementation(async (_p: string, body: unknown) => body as never);
    const user = userEvent.setup();
    renderAt('/admin/chat/models');
    const table = await screen.findByRole('table', { name: 'Chat models' });
    await within(table).findByText('qwen-27b');
    await user.selectOptions(within(table).getByLabelText('Category for qwen-27b'), 'local');
    await user.click(within(table).getByLabelText('Recommend qwen-27b'));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    expect((mocked.put.mock.calls[0]?.[1] as ChatAdminDoc).models).toEqual({
      'qwen-27b': { category: 'local', recommended: true },
    });
  });

  it('has no per-model media columns: images, sound and video are model capabilities', async () => {
    mockGets(baseDoc);
    renderAt('/admin/chat/models');
    const table = await screen.findByRole('table', { name: 'Chat models' });
    await within(table).findByText('qwen-27b');
    const headers = within(table)
      .getAllByRole('columnheader')
      .map((h) => h.textContent);
    expect(headers).toEqual(['Model', 'Chat name (from grants)', 'In Chat', 'Category', 'Order', 'Recommended']);
    expect(within(table).queryByLabelText(/^(Images|Sound|Video) for /)).toBeNull();
    expect(screen.queryByText(/Sees images|Hears sound|Sees video/)).toBeNull();
    expect(screen.getByRole('link', { name: 'Models' }).getAttribute('href')).toBe('/admin/models');
    expect(screen.getByText(/use Change on its Capabilities/)).toBeTruthy();
  });

  it('shows "who can use Chat" as Business on Community, disabled, with no save', async () => {
    mockGets(baseDoc);
    renderAt('/admin/chat/access');
    expect(await screen.findByText(/part of Janus Business/)).toBeTruthy();
    const restricted = screen.getByRole('radio', { name: /Only these groups/ });
    expect(restricted.closest('fieldset')?.disabled).toBe(true);
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
  });

  it('after a downgrade, a saved restriction is shown as still applying and can be lifted', async () => {
    mockGets({ ...baseDoc, access: { mode: 'restricted', groups: ['g1'], teams: [], users: [], message: '' } });
    mocked.put.mockResolvedValue(baseDoc as never);
    const user = userEvent.setup();
    renderAt('/admin/chat/access');
    expect(await screen.findByText(/still applies/)).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Let everyone use Chat' }));
    await waitFor(() =>
      expect(mocked.put).toHaveBeenCalledWith(
        '/api/v1/admin/chat',
        expect.objectContaining({ access: expect.objectContaining({ mode: 'everyone' }) }),
      ),
    );
  });

  it('on Business, a restriction needs someone before it can be saved', async () => {
    mockGets({ ...baseDoc, access_licensed: true });
    const user = userEvent.setup();
    renderAt('/admin/chat/access', 'business');
    await user.click(await screen.findByRole('radio', { name: /Only these groups/ }));
    expect(screen.getByText('Choose at least one group, team or person.')).toBeTruthy();
    expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(true);
  });
});

describe('grant chat label', () => {
  it('edits a grant’s chat name and description from Grants', async () => {
    mockGets(baseDoc);
    mocked.patch.mockResolvedValue({ grant: { ...grant, chat_name: 'Fast & private' } } as never);
    const user = userEvent.setup();
    renderAt('/admin/grants');
    const group = await screen.findByRole('button', { name: /qwen-27b/ });
    if (group.getAttribute('aria-expanded') === 'false') await user.click(group);
    await user.click((await screen.findAllByRole('button', { name: 'Chat name and description' }))[0]!);
    await user.type(screen.getByLabelText('Chat name'), 'Fast & private');
    await user.type(screen.getByLabelText('Description'), 'Runs on our own servers.');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() =>
      expect(mocked.patch).toHaveBeenCalledWith('/api/v1/admin/grants/g1/chat', {
        chat_name: 'Fast & private',
        chat_description: 'Runs on our own servers.',
      }),
    );
  });
});
