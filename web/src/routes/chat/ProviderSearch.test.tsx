import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { SearchActivity, SearchSuggestions } from './ChatTools';
import { ChatTray } from './ChatTray';
import { ChatMarkdown } from './Markdown';

vi.mock('./highlight', () => ({ highlight: vi.fn(async () => null) }));

function tray(over: Partial<Parameters<typeof ChatTray>[0]> = {}) {
  const props: Parameters<typeof ChatTray>[0] = {
    open: true,
    onClose: vi.fn(),
    busy: false,
    model: 'grok',
    chatOptions: [{ value: 'grok', label: 'Grok' }],
    research: false,
    onResearch: vi.fn(),
    compare: [],
    onCompare: vi.fn(),
    tools: [{ id: 'web_search', label: 'Web search', description: 'Searches the web.' }],
    available: ['web_search'],
    off: [],
    onToolsOff: vi.fn(),
    imageModels: [],
    videoModels: [],
    musicModels: [],
    billedTo: 'Household',
    onOpenSettings: vi.fn(),
    searchBy: ['Grok'],
    providerSearch: true,
    onProviderSearch: vi.fn(),
    features: { janus_search: true },
    ...over,
  };
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <ChatTray {...props} />
    </QueryClientProvider>,
  );
  return props;
}

describe('who searches the web', () => {
  it('has a switch under Web search, and saves it', () => {
    const props = tray();
    const own = screen.getByRole('switch', { name: 'Let Grok search by itself' }) as HTMLInputElement;
    expect(own.checked).toBe(true);
    expect(screen.getByText(/Off: Janus searches\./)).toBeTruthy();
    fireEvent.click(own);
    expect(props.onProviderSearch).toHaveBeenCalledWith(false);
    expect(props.onToolsOff).not.toHaveBeenCalled();
  });

  it('names every provider a router could use, and says when Janus cannot search', () => {
    tray({ searchBy: ['Grok', 'OpenAI'], providerSearch: false, features: { janus_search: false } });
    const own = screen.getByRole('switch', { name: 'Let Grok or OpenAI search by itself' }) as HTMLInputElement;
    expect(own.checked).toBe(false);
    expect(screen.getByText(/Off: this model cannot search/)).toBeTruthy();
  });

  it.each([
    ['the model’s provider has none, or it is not allowed', { searchBy: [] }],
    ['the person turned web search off', { off: ['web_search'] }],
    ['the administrator turned web search off', { adminOff: ['web_search'] }],
  ])('has no switch when %s', (_why, over) => {
    tray(over);
    expect(screen.getByRole('switch', { name: 'Web search' })).toBeTruthy();
    expect(screen.queryByRole('switch', { name: /by itself/ })).toBeNull();
  });

  it('says who searched, while it runs and afterwards', () => {
    const { rerender } = render(
      <SearchActivity streaming activity={[{ type: 'web_search', status: 'searching', by: 'Grok' }]} />,
    );
    expect(screen.getByRole('status').textContent).toBe('Searching the web with Grok…');
    rerender(
      <SearchActivity
        streaming={false}
        activity={[
          { type: 'web_search', status: 'done', query: 'a', by: 'Janus' },
          { type: 'web_search', status: 'done', query: 'b', by: 'Janus' },
        ]}
      />,
    );
    expect(screen.getByText('Searched the web with Janus')).toBeTruthy();
    rerender(
      <SearchActivity
        streaming={false}
        activity={[{ type: 'web_search', status: 'failed', by: 'Claude', error: 'too many searches' }]}
      />,
    );
    expect(screen.getByText('Couldn’t search the web with Claude')).toBeTruthy();
    rerender(
      <SearchActivity
        streaming={false}
        activity={[
          { type: 'web_search', status: 'done', query: 'a', by: 'Janus', instead_of: 'Grok' },
          { type: 'web_search', status: 'done', query: 'b', by: 'Janus', instead_of: 'Grok' },
        ]}
      />,
    );
    expect(screen.getByText('Searched the web with Janus, because Grok would not search for this model')).toBeTruthy();
    // Replies from before this was recorded.
    rerender(<SearchActivity streaming={false} activity={[{ type: 'web_search', status: 'done', query: 'a' }]} />);
    expect(screen.getByText('Searched the web')).toBeTruthy();
  });
});

describe('numbered sources', () => {
  it('are links in the text, only to https', () => {
    const { container } = render(
      <ChatMarkdown
        text={
          'Go 1.27.5. [[1]](https://go.dev/dl/)[[2]](https://a.example/%28x%29) [[3]](javascript:alert(1)) [docs](https://b.example/)'
        }
      />,
    );
    const cites = [...container.querySelectorAll<HTMLAnchorElement>('a.chat-cite')];
    expect(cites.map((a) => [a.textContent, a.getAttribute('href'), a.getAttribute('aria-label')])).toEqual([
      ['[1]', 'https://go.dev/dl/', 'Source 1'],
      ['[2]', 'https://a.example/%28x%29', 'Source 2'],
    ]);
    expect(cites[0]!.rel).toBe('noopener noreferrer nofollow');
    expect(container.querySelector('a[href^="javascript"]')).toBeNull();
    expect(screen.getByText('docs').className).not.toContain('chat-cite');
  });

  it('Google’s suggestions stay in a frame that runs nothing', () => {
    render(
      <SearchSuggestions
        html={'<style>a{}</style><script>alert(1)</script><a class="chip" href="https://www.google.com/search?q=go">go</a>'}
      />,
    );
    const frame = screen.getByTitle('Google Search Suggestions') as HTMLIFrameElement;
    expect(frame.getAttribute('sandbox')).toBe('allow-popups allow-popups-to-escape-sandbox');
    expect(frame.getAttribute('srcdoc')).toContain('<a target="_blank" rel="noopener noreferrer" class="chip"');
    expect(document.querySelector('a.chip')).toBeNull();
  });
});
