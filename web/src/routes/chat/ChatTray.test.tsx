import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ChatTray, ModeChips, TrayButton, childMediaNote } from './ChatTray';

function wrap(ui: ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(<QueryClientProvider client={qc}>{ui}</QueryClientProvider>);
}

afterEach(() => vi.restoreAllMocks());

const tools = [
  { id: 'web_search', label: 'Web search', description: 'Search the web' },
  { id: 'create_file', label: 'Create files', description: 'Hand over whole files' },
  { id: 'x_search', label: 'X search', description: 'Search X' },
];

function tray(over: Partial<Parameters<typeof ChatTray>[0]> = {}) {
  const props: Parameters<typeof ChatTray>[0] = {
    open: true,
    onClose: vi.fn(),
    busy: false,
    model: 'a',
    chatOptions: [
      { value: 'a', label: 'Model A' },
      { value: 'b', label: 'Model B' },
      { value: 'c', label: 'Model C' },
      { value: 'd', label: 'Model D' },
    ],
    research: false,
    onResearch: vi.fn(),
    compare: [],
    onCompare: vi.fn(),
    tools,
    available: ['web_search', 'create_file'],
    off: [],
    onToolsOff: vi.fn(),
    imageModels: ['gpt-image-2', 'my/xai/grok-imagine-image'],
    videoModels: ['grok-imagine-video'],
    musicModels: [],
    billedTo: 'Household',
    onOpenSettings: vi.fn(),
    ...over,
  };
  return { props, ...wrap(<ChatTray {...props} />) };
}

const voice = {
  available: true,
  models: [
    { name: 'gpt-live', label: 'GPT-Live', kind: 'openai_live' },
    { name: 'gpt-realtime', label: 'Realtime', kind: 'openai_realtime' },
    { name: 'my/xai/grok-voice-latest', label: 'grok-voice-latest (your plan)', kind: 'xai_realtime', plan: true },
  ],
  default_model: 'gpt-live',
  default_voice: 'halo',
  voices: {
    openai_live: [
      { id: 'marin', label: 'Marin' },
      { id: 'halo', label: 'Halo (English, British)' },
    ],
    openai_realtime: [{ id: 'cedar', label: 'Cedar' }],
    xai_realtime: [{ id: 'eve', label: 'Eve' }],
  },
};

describe('deep research in the tray', () => {
  it.each([
    ['search_off', /your administrator turned web search off/],
    ['no_search', /Janus’s web search is not set up/],
  ])('is switched off and says why when nothing may search (%s)', (reason, text) => {
    mockSettings({});
    const { props } = tray({ unavailable: { research: reason }, researchNeedsOther: true });
    const box = screen.getByRole('switch', { name: 'Deep research' }) as HTMLInputElement;
    expect(box.disabled).toBe(true);
    expect(screen.getByText(text)).toBeTruthy();
    fireEvent.click(box);
    expect(props.onResearch).not.toHaveBeenCalled();
  });

  it('does not depend on the person’s own search switches', () => {
    mockSettings({});
    const { props } = tray({ off: ['web_search'], providerSearch: false });
    fireEvent.click(screen.getByRole('switch', { name: 'Deep research' }));
    expect(props.onResearch).toHaveBeenCalledWith(true);
  });
});

describe('voice calls in the tray', () => {
  it('offers the voice model and the voices of that model, and saves the choice', async () => {
    const puts = mockSettings({ voice_model: '', voice_name: '' });
    tray({ voice });
    const model = (await screen.findByLabelText('Your voice call model')) as HTMLSelectElement;
    await waitFor(() => expect(model.disabled).toBe(false));
    const names = () => [...(screen.getByLabelText('Your voice') as HTMLSelectElement).options].map((o) => o.text);
    expect(names()).toEqual(['Default (Halo (English, British))', 'Marin', 'Halo (English, British)']);
    expect([...model.options].map((o) => o.text)).toEqual([
      'Organization default',
      'GPT-Live',
      'Realtime',
      'grok-voice-latest (your plan)',
    ]);
    fireEvent.change(model, { target: { value: 'gpt-realtime' } });
    await waitFor(() => expect(names()).toEqual(['Default (Cedar)', 'Cedar']));
    fireEvent.change(screen.getByLabelText('Your voice'), { target: { value: 'cedar' } });
    await waitFor(() => expect(puts).toEqual([{ voice_model: 'gpt-realtime' }, { voice_name: 'cedar' }]));
  });

  it('says which voice reads replies aloud, and why it is not a live one', async () => {
    mockSettings({ voice_model: '', voice_name: '' });
    const { unmount } = tray({ voice, reader: { available: true, name: 'Kokoro', voice: 'Heart' } });
    const note = await screen.findByTestId('reader');
    expect(note.textContent).toContain('reads it with Kokoro (Heart).');
    expect(note.textContent).toContain('GPT-Live, your voice for calls, is a live voice');
    expect(note.textContent).not.toContain('To choose how it sounds');
    unmount();
    const own = {
      ...voice,
      models: [...voice.models, { name: 'steps:1', label: 'Ours', kind: 'steps' }],
      default_model: 'steps:1',
    };
    const other = tray({ voice: { ...own, default_model: 'gpt-live' }, reader: { available: true, name: 'Ours' } });
    expect((await screen.findByTestId('reader')).textContent).toContain(
      'To choose how it sounds, pick Ours as your voice under Voice calls.',
    );
    other.unmount();
    const second = tray({ voice: own, reader: { available: true, name: 'Ours', chosen: true } });
    await waitFor(() =>
      expect(screen.getByTestId('reader').textContent).toBe('The speaker button under a reply reads it with Ours.'),
    );
    second.unmount();
    tray({ voice, reader: { available: false, reason: 'no_model' } });
    expect(screen.queryByTestId('reader')).toBeNull();
  });

  it('keeps showing the voice of a plan that is not available', async () => {
    mockSettings({ voice_model: 'my/xai/grok-voice-latest', voice_name: '' });
    tray({ voice: { ...voice, models: voice.models.slice(0, 2) } });
    const model = (await screen.findByLabelText('Your voice call model')) as HTMLSelectElement;
    await waitFor(() => expect(model.selectedOptions[0]?.text).toBe('my/xai/grok-voice-latest (not available now)'));
  });

  it('plays the voice that is chosen, or the usual one', async () => {
    mockSettings({ voice_model: '', voice_name: '' });
    tray({ voice });
    expect(await screen.findByRole('button', { name: 'Play a sample of Halo (English, British)' })).toBeTruthy();
    const pick = screen.getByLabelText('Your voice') as HTMLSelectElement;
    await waitFor(() => expect(pick.disabled).toBe(false));
    fireEvent.change(pick, { target: { value: 'marin' } });
    await screen.findByRole('button', { name: 'Play a sample of Marin' });
    fireEvent.change(screen.getByLabelText('Your voice call model'), { target: { value: 'gpt-realtime' } });
    await screen.findByRole('button', { name: 'Play a sample of Cedar' });
  });

  it('offers a voice made of two speech models with its own voices and the pause', async () => {
    const puts = mockSettings({ voice_model: '', voice_name: '' });
    const own = {
      name: 'steps:1',
      label: 'Our voice',
      kind: 'steps',
      voices: [
        { id: 'anna', label: 'Anna' },
        { id: 'ben', label: 'Ben' },
      ],
    };
    tray({ voice: { ...voice, models: [...voice.models, own] } });
    expect(await screen.findByRole('option', { name: 'Our voice' })).toBeTruthy();
    expect(screen.queryByLabelText(/How long the voice waits/)).toBeNull();
    fireEvent.change(screen.getByLabelText('Your voice call model'), { target: { value: 'steps:1' } });
    const pause = await screen.findByLabelText(/How long the voice waits/);
    expect([...(screen.getByLabelText('Your voice') as HTMLSelectElement).options].map((o) => o.text)).toEqual([
      'Default (Anna)',
      'Anna',
      'Ben',
    ]);
    fireEvent.change(pause, { target: { value: 'long' } });
    await waitFor(() => expect(puts).toEqual([{ voice_model: 'steps:1' }, { voice_pause: 'long' }]));
  });

  it('says that one’s own ChatGPT plan is an experiment once it is picked', async () => {
    mockSettings({ voice_model: '', voice_name: '' });
    const plan = {
      name: 'my/openai/gpt-live-1.1-codex',
      label: 'Your ChatGPT plan (experimental)',
      kind: 'chatgpt_live',
      plan: true,
    };
    tray({
      voice: {
        ...voice,
        models: [...voice.models, plan],
        voices: { ...voice.voices, chatgpt_live: [{ id: 'cove', label: 'Cove' }] },
      },
    });
    const model = (await screen.findByLabelText('Your voice call model')) as HTMLSelectElement;
    await waitFor(() => expect(model.disabled).toBe(false));
    expect([...model.options].map((o) => o.text)).toContain('Your ChatGPT plan (experimental)');
    expect(screen.queryByText(/can stop working at any time/)).toBeNull();
    fireEvent.change(model, { target: { value: plan.name } });
    expect(await screen.findByText(/can stop working at any time/)).toBeTruthy();
    expect([...(screen.getByLabelText('Your voice') as HTMLSelectElement).options].map((o) => o.text)).toEqual([
      'Default (Cove)',
      'Cove',
    ]);
  });

  it('says when an administrator turned it off, and says nothing where there is no voice', () => {
    mockSettings({});
    const { unmount } = tray({ voice: { ...voice, available: false, reason: 'off' } });
    expect(screen.getByRole('region', { name: 'Voice calls' }).textContent).toContain('Turned off by your administrator');
    unmount();
    tray({ voice: { ...voice, available: false, reason: 'no_model' } });
    expect(screen.queryByRole('region', { name: 'Voice calls' })).toBeNull();
  });
});

function mockSettings(initial: Record<string, string>) {
  let doc = { instructions: '', default_model: '', image_model: '', video_model: '', music_model: '', ...initial };
  const puts: unknown[] = [];
  vi.spyOn(globalThis, 'fetch').mockImplementation(async (_input, init) => {
    if (init?.method === 'PUT') {
      const body = JSON.parse(String(init.body)) as Record<string, string>;
      puts.push(body);
      doc = { ...doc, ...body };
    }
    return new Response(JSON.stringify(doc), { status: 200, headers: { 'Content-Type': 'application/json' } });
  });
  return puts;
}

describe('ChatTray', () => {
  it('saves the person’s own models as their defaults', async () => {
    const puts = mockSettings({ video_model: 'grok-imagine-video' });
    const onImageDefault = vi.fn();
    tray({ onImageDefault });
    const video = (await screen.findByLabelText('Your video model')) as HTMLSelectElement;
    await waitFor(() => expect(video.value).toBe('grok-imagine-video'));
    // No music models: no music picker.
    expect(screen.queryByLabelText('Your music model')).toBeNull();
    const image = screen.getByLabelText('Your images model') as HTMLSelectElement;
    expect(within(image).getByRole('option', { name: 'grok-imagine-image · your plan' })).toBeTruthy();
    fireEvent.change(image, { target: { value: 'my/xai/grok-imagine-image' } });
    await waitFor(() => expect(puts).toContainEqual({ image_model: 'my/xai/grok-imagine-image' }));
    expect(onImageDefault).toHaveBeenCalledWith('my/xai/grok-imagine-image');
    expect(await screen.findByText('Saved')).toBeTruthy();
    fireEvent.change(screen.getByLabelText('Your chat model'), { target: { value: 'b' } });
    await waitFor(() => expect(puts).toContainEqual({ default_model: 'b' }));
  });

  it('lists only this model’s tools (switches for every chat) and the modes for the next message', async () => {
    mockSettings({});
    const { props } = tray({ off: ['create_file'] });
    const group = screen.getByRole('group', { name: 'Tools' });
    expect(within(group).queryByRole('switch', { name: 'X search' })).toBeNull();
    fireEvent.click(within(group).getByRole('switch', { name: 'Create files' }));
    expect(props.onToolsOff).toHaveBeenCalledWith([]);
    fireEvent.click(screen.getByRole('switch', { name: 'Deep research' }));
    expect(props.onResearch).toHaveBeenCalledWith(true);
    expect(props.onCompare).toHaveBeenCalledWith([]);
    // The bar model is in the list too; the first pick brings it along as
    // the preferred answer (it can be unchecked).
    expect(screen.getByRole('checkbox', { name: 'Compare with Model A' })).toBeTruthy();
    fireEvent.click(screen.getByRole('checkbox', { name: 'Compare with Model B' }));
    expect(props.onCompare).toHaveBeenLastCalledWith(['a', 'b']);
    expect(props.onResearch).toHaveBeenLastCalledWith(false);
    expect(screen.getByLabelText('Billed to').textContent).toContain('Household');
  });

  it('allows three models at most, and marks the first as preferred', () => {
    mockSettings({});
    const { props } = tray({ compare: ['c', 'b', 'd'] });
    expect((screen.getByRole('checkbox', { name: 'Compare with Model A' }) as HTMLInputElement).disabled).toBe(true);
    expect((screen.getByRole('checkbox', { name: 'Compare with Model B' }) as HTMLInputElement).disabled).toBe(false);
    const preferred = screen.getByText('Preferred').closest('label')!;
    expect(preferred.textContent).toContain('Model C');
    expect(screen.getByText('3 of 3 picked.')).toBeTruthy();
    // Unchecking the bar model leaves only the picked ones.
    fireEvent.click(screen.getByRole('checkbox', { name: 'Compare with Model C' }));
    expect(props.onCompare).toHaveBeenLastCalledWith(['b', 'd']);
  });
  it('locks the modes while a reply runs', () => {
    mockSettings({});
    tray({ busy: true });
    expect((screen.getByRole('switch', { name: 'Deep research' }) as HTMLInputElement).disabled).toBe(true);
    expect(screen.getByText('Wait for the reply to finish to change these.')).toBeTruthy();
  });

  it('shows what the administrator turned off as off and disabled, with the reason', () => {
    mockSettings({});
    const { props } = tray({
      adminOff: ['create_file'],
      features: { research: false, compare: false },
    });
    const files = screen.getByRole('switch', { name: 'Create files' }) as HTMLInputElement;
    expect(files.checked).toBe(false);
    expect(files.disabled).toBe(true);
    const research = screen.getByRole('switch', { name: 'Deep research' }) as HTMLInputElement;
    expect(research.disabled).toBe(true);
    // Compare offers no models to pick.
    expect(screen.queryByRole('checkbox', { name: 'Compare with Model B' })).toBeNull();
    expect(screen.getAllByText('Turned off by your administrator')).toHaveLength(3);
    fireEvent.click(files);
    expect(props.onToolsOff).not.toHaveBeenCalled();
  });
});

describe('composer bar', () => {
  it('one Tools button names what is on and counts modes', () => {
    const open = vi.fn();
    render(<TrayButton onOpen={open} toolsOn={['Web search', 'Create files']} modes={1} />);
    const b = screen.getByRole('button', { name: 'Tools: Web search, Create files' });
    expect(b.textContent).toContain('3');
    fireEvent.click(b);
    expect(open).toHaveBeenCalled();
  });
  it('chips show the modes that are on and turn them off', () => {
    const r = vi.fn();
    const c = vi.fn();
    render(
      <ModeChips
        research
        compare={['b']}
        effortLabel="High"
        labelFor={(v) => (v === 'b' ? 'Model B' : v)}
        onResearchOff={r}
        onCompareOff={c}
        onEffort={() => undefined}
      />,
    );
    expect(screen.getByText(/pick one more besides Model B/)).toBeTruthy();
    expect(screen.getByRole('button', { name: /Thinking: High/ })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Turn off deep research' }));
    fireEvent.click(screen.getByRole('button', { name: 'Stop comparing' }));
    expect(r).toHaveBeenCalled();
    expect(c).toHaveBeenCalled();
  });
});

describe('Child Safety media note', () => {
  it('says which media Child Safety keeps from a child, and nothing for others', () => {
    mockSettings({});
    tray({ childMediaOff: ['image', 'transcription'] });
    expect(screen.getByRole('note').textContent).toBe(
      'Child Safety is on for your account, so making pictures and sound and video files are not available here.',
    );
    expect(childMediaNote(['music'])).toBe('Child Safety is on for your account, so making music is not available here.');
    expect(childMediaNote([])).toBe('');
  });
});
