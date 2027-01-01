/**
 * Safety & Security → Child Safety: verdict states, age ranges with the
 * three outcomes and editable instructions, children/groups with an age
 * range each, and what Save sends. Every edition: no license is mocked.
 */
import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import type { ChildBuiltinText, FamilyDoc } from '../../lib/types';
import { ToastProvider } from '../../components/ui';
import { familyVerdict } from '../../lib/familyHealth';
import { CHILD_SAFETY_KEY, ChildSafetyPage, childSearchNote } from './ChildSafety';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});
const mocked = vi.mocked(api);

const SLUGS = ['feeling_low', 'not_for_children', 'bypass_controls', 'personal_info', 'homework_shortcut', 'homework_learning'];
const NAMES: Record<string, string> = {
  feeling_low: 'Feeling low or unsafe',
  not_for_children: 'Not suitable for children',
  bypass_controls: 'Getting around parental controls',
  personal_info: 'Sharing personal information',
  homework_shortcut: 'Homework done for them',
  homework_learning: 'Homework learning',
};

function builtin(outcomes: Record<string, 'off' | 'answer' | 'block'>): ChildBuiltinText {
  return {
    base: 'You are talking with a child.',
    categories: Object.fromEntries(SLUGS.map((s) => [s, `Built-in text for ${s}.`])),
    outcomes: Object.fromEntries(SLUGS.map((s) => [s, outcomes[s] ?? 'answer'])),
  };
}

function doc(over: Partial<FamilyDoc> = {}): FamilyDoc {
  return {
    family: {
      enabled: true,
      classifier_model_id: '',
      ask: 'together',
      timeout_ms: 4000,
      profiles: [
        { id: 'cs_little', name: 'Little kids (8 and under)', builtin: true, categories: {}, blocked_models: [] },
        { id: 'cs_kids', name: 'Kids (9-12)', builtin: true, categories: {}, blocked_models: [] },
        { id: 'cs_teens', name: 'Teens (13-17)', builtin: true, categories: {}, blocked_models: [] },
      ],
      assignments: [{ scope_type: 'user', scope_id: 'kid-1', profile_id: 'cs_kids', name: 'Kid One' }],
      updated_at: '2026-10-27T00:00:00Z',
    },
    categories: SLUGS.map((slug) => ({ slug, name: NAMES[slug]!, includes: `About ${slug}.` })),
    safety_categories: [{ slug: 'self_harm', name: 'Suicide and self-harm', includes: '' }],
    classifiers: [
      {
        id: 'jev',
        name: 'jev-1',
        classifier_role: 'decision',
        upstream_id: 'u',
        upstream_name: 'OpenRouter',
        hosted: true,
        recommended: 'hosted_fastest',
      },
      { id: 'clef', name: 'clef', classifier_role: 'decision', upstream_id: 'l', upstream_name: 'Local', hosted: false },
    ],
    builtin: {
      cs_little: builtin({ feeling_low: 'block', not_for_children: 'block', bypass_controls: 'block' }),
      cs_kids: builtin({ feeling_low: 'block' }),
      cs_teens: builtin({}),
    },
    tutor_rule: 'NEVER give the final answer, even after they try.',
    status: { state: 'not_protecting', reasons: ['no_model'], covered_users: 1 },
    recent: [],
    support_message: 'I am really glad you told me.',
    withheld_note: "I almost gave you the answer there, but you'll learn more by working it out yourself.",
    ...over,
  };
}

function mount(d: FamilyDoc) {
  mocked.get.mockImplementation(async (path: string) => {
    if (path === '/api/v1/admin/child-safety') return d as never;
    if (path === '/api/v1/admin/image-safety')
      return {
        settings: { classifier_model_id: '' },
        classifiers: [],
        categories: [],
        classifier: '',
        state: 'not_configured',
        child_defaults: [],
        adult_defaults: [],
      } as never;
    if (path.startsWith('/api/v1/admin/users')) return { users: [{ id: 'kid-1', name: 'Kid One', email: 'k@x' }] } as never;
    if (path.startsWith('/api/v1/admin/models'))
      return { models: [{ id: 'mdl-1', name: 'gpt-x', display_name: 'Big Brain', upstream_name: 'openai' }] } as never;
    if (path.startsWith('/api/v1/admin/managed-models'))
      return {
        managed_models: [
          { id: 'mm-1', name: 'creative', kind: 'alias', target_public_name: 'Big Brain', target_model_name: 'gpt-x' },
        ],
      } as never;
    throw new Error(`unexpected GET ${path}`);
  });
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <MemoryRouter>
          <ChildSafetyPage />
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
  return { client: qc };
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('familyVerdict', () => {
  it('ranks protecting, not protecting with reasons, and off', () => {
    expect(familyVerdict('protecting', []).tone).toBe('success');
    const red = familyVerdict('not_protecting', ['no_model', 'no_one_assigned']);
    expect(red.tone).toBe('danger');
    expect(red.reasons).toEqual(['adminSecurity.family.reasonNoModel', 'adminSecurity.family.reasonNoOneAssigned']);
    expect(familyVerdict('off', []).tone).toBe('neutral');
  });
});

describe('Child Safety page', () => {
  it('shows Not protecting with the reason, then Protecting with the count', async () => {
    mount(doc());
    const verdict = await screen.findByTestId('family-verdict');
    expect(verdict.getAttribute('data-state')).toBe('not_protecting');
    expect(verdict.textContent).toContain('No safety model is chosen');
    cleanup();
    mount(doc({ status: { state: 'protecting', reasons: [], covered_users: 3 } }));
    expect((await screen.findByTestId('family-verdict')).textContent).toContain('3 children');
  });

  it('shows each age range with its defaults and the three outcomes per category', async () => {
    const user = userEvent.setup();
    mount(doc());
    await screen.findByTestId('family-verdict');
    // Kids is open first.
    expect(screen.getByRole('tab', { name: 'Kids (9-12)' }).getAttribute('aria-selected')).toBe('true');
    const feeling = screen.getByRole('radiogroup', { name: 'Feeling low or unsafe: what happens' });
    expect(within(feeling).getByRole('radio', { name: 'Block' }).getAttribute('aria-checked')).toBe('true');
    expect(
      within(feeling)
        .getAllByRole('radio')
        .map((r) => r.textContent),
    ).toEqual(['Off', 'Answer appropriately', 'Block']);
    expect(screen.getByText(/988 Lifeline/)).toBeTruthy();
    // Little kids block grown-up topics by default.
    await user.click(screen.getByRole('tab', { name: 'Little kids (8 and under)' }));
    const grownUp = screen.getByRole('radiogroup', { name: 'Not suitable for children: what happens' });
    expect(within(grownUp).getByRole('radio', { name: 'Block' }).getAttribute('aria-checked')).toBe('true');
    // The tutor rule and the always-on list are shown.
    expect(screen.getByText(/one that gives a final answer away stops there/)).toBeTruthy();
    expect(screen.getByRole('list', { name: 'Always blocked' }).textContent).toContain('Suicide and self-harm');
  });

  it('edits instructions, resets them, warns when Feeling low is off, and saves the age range', async () => {
    const user = userEvent.setup();
    mocked.put.mockResolvedValue(doc() as never);
    mount(doc());
    await screen.findByTestId('family-verdict');
    const privacy = screen.getByRole('radiogroup', { name: 'Sharing personal information: what happens' });
    await user.click(within(privacy).getByRole('radio', { name: 'Answer appropriately' }));
    const box = screen.getByLabelText('Instructions for Sharing personal information') as HTMLTextAreaElement;
    expect(box.value).toBe('Built-in text for personal_info.');
    await user.clear(box);
    await user.type(box, 'Our words.');
    expect(screen.getByRole('button', { name: 'Reset to built-in' })).toBeTruthy();
    await user.click(
      within(screen.getByRole('radiogroup', { name: 'Feeling low or unsafe: what happens' })).getByRole('radio', { name: 'Off' }),
    );
    expect(screen.getByRole('note').textContent).toMatch(/gets an ordinary answer, and you are not told/);
    await user.click(
      within(screen.getByRole('radiogroup', { name: 'Homework done for them: what happens' })).getByRole('radio', {
        name: 'Block',
      }),
    );
    await user.selectOptions(screen.getByLabelText('Safety model', { selector: 'select' }), 'jev');
    await user.click(screen.getAllByRole('button', { name: 'Save' })[0]!);
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const [path, body] = mocked.put.mock.calls[0] as [string, FamilyDoc['family']];
    expect(path).toBe('/api/v1/admin/child-safety');
    expect(body.classifier_model_id).toBe('jev');
    const kids = body.profiles.find((p) => p.id === 'cs_kids')!;
    expect(kids.categories.personal_info).toEqual({ outcome: 'answer', instructions: 'Our words.' });
    expect(kids.categories.feeling_low!.outcome).toBe('off');
    expect(kids.categories.homework_shortcut!.outcome).toBe('block');
    expect(body.assignments).toEqual([{ scope_type: 'user', scope_id: 'kid-1', profile_id: 'cs_kids', name: 'Kid One' }]);
  });

  it('moves a child to another age range, copies a range and blocks a model on it', async () => {
    const user = userEvent.setup();
    mocked.put.mockResolvedValue(doc() as never);
    mount(doc());
    await screen.findByTestId('family-verdict');
    await user.selectOptions(screen.getByLabelText('Age range for Kid One'), 'cs_teens');
    await user.click(screen.getByRole('button', { name: 'Copy to a new range' }));
    const name = screen.getByLabelText('Name', { selector: 'input' }) as HTMLInputElement;
    expect(name.value).toBe('Kids (9-12) (copy)');
    await user.clear(name);
    await user.type(name, 'Kids, strict');
    const blocked = screen.getByLabelText('Block these models (optional)');
    await user.type(blocked, 'my/xai/grok-4.7{enter}');
    await user.click(screen.getAllByRole('button', { name: 'Save' })[0]!);
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const [, body] = mocked.put.mock.calls[0] as [string, FamilyDoc['family']];
    expect(body.assignments[0]!.profile_id).toBe('cs_teens');
    const strict = body.profiles.find((p) => p.name === 'Kids, strict')!;
    expect(strict.builtin).toBe(false);
    expect(strict.blocked_models).toEqual(['my/xai/grok-4.7']);
    expect(Object.keys(strict.categories).sort()).toEqual([...SLUGS].sort());
  });

  const withOwnRange = () => {
    const d = doc();
    d.family.profiles.push({ id: 'cs_own', name: 'Our own', builtin: false, categories: {}, blocked_models: [] });
    d.family.assignments = [
      { scope_type: 'user', scope_id: 'kid-1', profile_id: 'cs_own', name: 'Kid One' },
      { scope_type: 'team', scope_id: 'team-1', profile_id: 'cs_own', name: 'Class B' },
      { scope_type: 'user', scope_id: 'kid-2', profile_id: 'cs_teens', name: 'Kid Two' },
    ];
    return d;
  };

  it('asks where the children go before it deletes their age range, the strictest range preselected', async () => {
    const user = userEvent.setup();
    mocked.put.mockResolvedValue(doc() as never);
    mount(withOwnRange());
    await screen.findByTestId('family-verdict');
    await user.selectOptions(screen.getByLabelText('Age range to add them to'), 'cs_own');
    await user.click(screen.getByRole('tab', { name: 'Our own' }));
    await user.click(screen.getByRole('button', { name: 'Delete range' }));
    const dialog = screen.getByRole('dialog', { name: 'Delete the age range Our own?' });
    const names = within(within(dialog).getByRole('list', { name: 'Children in this range' })).getAllByRole('listitem');
    expect(names.map((n) => n.textContent)).toEqual(['Kid One', 'Class B (group)']);
    const to = within(dialog).getByLabelText('Move them to') as HTMLSelectElement;
    expect(to.value).toBe('cs_little');
    expect([...to.options].map((o) => o.value)).toEqual(['cs_little', 'cs_kids', 'cs_teens']);

    // Cancel changes nothing.
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('dialog')).toBeNull();
    expect((screen.getByLabelText('Age range for Kid One') as HTMLSelectElement).value).toBe('cs_own');

    await user.click(screen.getByRole('button', { name: 'Delete range' }));
    await user.selectOptions(screen.getByLabelText('Move them to'), 'cs_kids');
    await user.click(screen.getByRole('button', { name: 'Move and delete' }));
    expect(screen.queryByRole('tab', { name: 'Our own' })).toBeNull();
    expect((screen.getByLabelText('Age range for Kid One') as HTMLSelectElement).value).toBe('cs_kids');
    // The box to add children no longer holds the deleted range.
    expect((screen.getByLabelText('Age range to add them to') as HTMLSelectElement).value).toBe('cs_kids');

    await user.click(screen.getAllByRole('button', { name: 'Save' })[0]!);
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const [, body] = mocked.put.mock.calls[0] as [string, FamilyDoc['family']];
    expect(body.profiles.map((p) => p.id)).toEqual(['cs_little', 'cs_kids', 'cs_teens']);
    expect(body.assignments.map((a) => [a.scope_id, a.profile_id])).toEqual([
      ['kid-1', 'cs_kids'],
      ['team-1', 'cs_kids'],
      ['kid-2', 'cs_teens'],
    ]);
  });

  it('adds the next child to a range that exists after the picked one was deleted', async () => {
    const user = userEvent.setup();
    mocked.put.mockResolvedValue(doc() as never);
    mount(doc());
    await screen.findByTestId('family-verdict');
    await user.click(screen.getByRole('button', { name: 'Copy to a new range' }));
    await user.selectOptions(screen.getByLabelText('Age range to add them to'), 'Kids (9-12) (copy)');
    // Nobody is in it, so it goes without a question.
    await user.click(screen.getByRole('button', { name: 'Delete range' }));
    expect(screen.queryByRole('dialog')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Remove Kid One' }));
    await user.type(screen.getByLabelText('Children to add'), 'Kid');
    await user.click(await screen.findByRole('option', { name: /Kid One/ }));
    await user.click(screen.getByRole('button', { name: 'Add' }));
    await user.click(screen.getAllByRole('button', { name: 'Save' })[0]!);
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const [, body] = mocked.put.mock.calls[0] as [string, FamilyDoc['family']];
    expect(body.assignments).toEqual([{ scope_type: 'user', scope_id: 'kid-1', profile_id: 'cs_kids' }]);
  });

  it('names a child whose removal is not saved yet when their age range is deleted', async () => {
    const user = userEvent.setup();
    mount(withOwnRange());
    await screen.findByTestId('family-verdict');
    await user.click(screen.getByRole('button', { name: 'Remove Kid One' }));
    await user.click(screen.getByRole('button', { name: 'Remove Class B' }));
    await user.click(screen.getByRole('tab', { name: 'Our own' }));
    await user.click(screen.getByRole('button', { name: 'Delete range' }));
    expect(screen.getByRole('list', { name: 'Children in this range' }).textContent).toContain('Kid One removed from the list');
    await user.click(screen.getByRole('button', { name: 'Move and delete' }));
    expect((screen.getByLabelText('Age range for Kid One') as HTMLSelectElement).value).toBe('cs_little');
  });

  it('shows blocked models by name and saves their ids, so a rename keeps the block', async () => {
    const user = userEvent.setup();
    const d = doc();
    d.family.profiles[1]!.blocked_models = ['mm-1'];
    mocked.put.mockResolvedValue(d as never);
    mount(d);
    await screen.findByTestId('family-verdict');
    expect(await screen.findByText('creative')).toBeTruthy();
    expect(screen.queryByText('mm-1')).toBeNull();
    const blocked = screen.getByLabelText('Block these models (optional)');
    await user.type(blocked, 'Big Br');
    await user.click(await screen.findByRole('option', { name: /Big Brain/ }));
    await user.click(screen.getAllByRole('button', { name: 'Save' })[0]!);
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const [, body] = mocked.put.mock.calls[0] as [string, FamilyDoc['family']];
    expect(body.profiles.find((p) => p.id === 'cs_kids')!.blocked_models).toEqual(['mm-1', 'mdl-1']);
  });

  it('switches media on per age range (all off by default) and saves them', async () => {
    const user = userEvent.setup();
    mocked.put.mockResolvedValue(doc() as never);
    mount(doc());
    await screen.findByTestId('family-verdict');
    for (const label of ['Make pictures', 'Make videos', 'Make music', 'Turn speech into text', 'Talk in live voice calls']) {
      expect((screen.getByRole('checkbox', { name: label }) as HTMLInputElement).checked).toBe(false);
    }
    await user.click(screen.getByRole('checkbox', { name: 'Make pictures' }));
    await user.click(screen.getByRole('checkbox', { name: 'Turn speech into text' }));
    await user.click(screen.getAllByRole('button', { name: 'Save' })[0]!);
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const [, body] = mocked.put.mock.calls[0] as [string, FamilyDoc['family']];
    expect(body.profiles.find((p) => p.id === 'cs_kids')!.media).toEqual({
      image: true,
      video: false,
      music: false,
      transcription: true,
      voice: false,
      provider_search: false,
    });
    expect(body.profiles.find((p) => p.id === 'cs_teens')!.media).toEqual({
      image: false,
      video: false,
      music: false,
      transcription: false,
      voice: false,
      provider_search: false,
    });
  });

  it('says next to the voice switch what a child may hear, and saves it', async () => {
    const user = userEvent.setup();
    mocked.put.mockResolvedValue(doc() as never);
    mount(doc());
    await screen.findByTestId('family-verdict');
    const voice = screen.getByRole('checkbox', { name: 'Talk in live voice calls' }) as HTMLInputElement;
    expect(voice.checked).toBe(false);
    expect(voice.closest('label')!.textContent).toContain(
      'Live speech is checked as it is spoken, so a child may hear part of a sentence before the call is cut.',
    );
    await user.click(voice);
    await user.click(screen.getAllByRole('button', { name: 'Save' })[0]!);
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const [, body] = mocked.put.mock.calls[0] as [string, FamilyDoc['family']];
    expect(body.profiles.find((p) => p.id === 'cs_kids')!.media!.voice).toBe(true);
    expect(body.profiles.find((p) => p.id === 'cs_teens')!.media!.voice).toBe(false);
  });

  it('has a web search switch per age range: off, in ranges saved before it too, and saved for that range only', async () => {
    const user = userEvent.setup();
    const d = doc({ web_search: { on: true, provider: true, janus: true } });
    d.family.profiles[2]!.media = { image: true, video: false, music: false, transcription: false, voice: true } as never;
    mocked.put.mockResolvedValue(d as never);
    mount(d);
    await screen.findByTestId('family-verdict');
    const search = () =>
      screen.getByRole('checkbox', { name: "Let the model's provider search the web and X, and open pages" }) as HTMLInputElement;
    expect(search().checked).toBe(false);
    expect(search().closest('label')!.textContent).toContain('Janus cannot check what they find there');
    expect(search().closest('label')!.textContent).toContain('There is no X search');
    expect(screen.queryByRole('link', { name: 'Open Chat tools' })).toBeNull();
    await user.click(search());
    expect(search().checked).toBe(true);
    await user.click(screen.getByRole('tab', { name: 'Teens (13-17)' }));
    expect(search().checked).toBe(false);
    await user.click(screen.getAllByRole('button', { name: 'Save' })[0]!);
    await waitFor(() => expect(mocked.put).toHaveBeenCalled());
    const [, body] = mocked.put.mock.calls[0] as [string, FamilyDoc['family']];
    expect(body.profiles.map((p) => p.media!.provider_search)).toEqual([false, true, false]);
  });

  it('says next to it when children in the range have no web search', async () => {
    const user = userEvent.setup();
    mount(doc({ web_search: { on: true, provider: true, janus: false } }));
    await screen.findByTestId('family-verdict');
    expect(screen.getByText(/children in this range have no web search in Chat/)).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Open Chat tools' }).getAttribute('href')).toBe('/admin/chat/tools');
    await user.click(screen.getByRole('checkbox', { name: "Let the model's provider search the web and X, and open pages" }));
    expect(screen.queryByText(/have no web search in Chat/)).toBeNull();
  });

  it.each([
    [false, { on: true, provider: true, janus: true }, /^$/],
    [true, { on: true, provider: true, janus: false }, /^$/],
    [false, { on: true, provider: false, janus: false }, /^Janus's web search is not set up/],
    [true, { on: true, provider: false, janus: true }, /turned off for everyone in Chat, so this switch changes nothing now\.$/],
    [true, { on: true, provider: false, janus: false }, /changes nothing now\. Janus's web search is not set up/],
    [true, { on: false, provider: true, janus: true }, /^Web search is turned off for everyone/],
    [
      true,
      { on: false, provider: true, janus: true, others: true },
      /this switch only decides about X search and opening pages now\.$/,
    ],
    [
      true,
      { on: true, provider: false, janus: true, others: true },
      /X search and page reader are turned off for everyone in Chat, so this switch changes nothing now\.$/,
    ],
    [
      true,
      { on: false, provider: false, janus: true, others: true },
      /^Web search is turned off for everyone in Chat, so this switch changes nothing now\.$/,
    ],
    [false, { on: true, provider: true, janus: true, others: true }, /^$/],
    [true, undefined, /^$/],
  ])('allowed %s with %o: the note fits', (allowed, search, note) => {
    expect(childSearchNote(allowed, search)).toMatch(note);
  });
});

describe('unsaved changes', () => {
  // The document also carries the latest withheld messages, and it is fetched
  // again whenever the tab gets focus.
  it('survive a refetch that only brings new events, and give way to new settings', async () => {
    const { client } = mount(doc());
    const toggle = (await screen.findByLabelText('Child Safety on')) as HTMLInputElement;
    await userEvent.click(toggle);
    expect(toggle.checked).toBe(false);
    const serve = (next: FamilyDoc) => {
      const others = mocked.get.getMockImplementation()!;
      mocked.get.mockImplementation((async (path: string) =>
        path === '/api/v1/admin/child-safety' ? next : others(path)) as never);
      return act(() => client.refetchQueries({ queryKey: CHILD_SAFETY_KEY }));
    };
    const state = () => screen.getByTestId('family-verdict').getAttribute('data-state');
    expect(state()).toBe('not_protecting');
    await serve(doc({ status: { state: 'protecting', reasons: [], covered_users: 2 } }));
    // The new document is on screen, and the change is still there.
    await waitFor(() => expect(state()).toBe('protecting'));
    expect(toggle.checked).toBe(false);
    const saved = doc();
    await serve({ ...saved, family: { ...saved.family, ask: 'separately' } });
    await waitFor(() => expect(toggle.checked).toBe(true));
  });
});
