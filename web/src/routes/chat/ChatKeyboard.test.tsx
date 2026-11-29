import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, render, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../../lib/api';
import { SessionContext } from '../../app/session';
import type { Me } from '../../lib/types';
import ChatPage from './ChatPage';
import { composerMaxHeight, pinToBottomOnResize, wasAtBottom } from './chatViewport';

vi.mock('../../lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../lib/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn(), patch: vi.fn(), put: vi.fn(), del: vi.fn() } };
});

/** ResizeObserver stand-in the test triggers by hand. */
let observers: { cb: ResizeObserverCallback; targets: Element[]; disconnected: boolean }[] = [];
class FakeResizeObserver {
  entry: (typeof observers)[number];
  constructor(cb: ResizeObserverCallback) {
    this.entry = { cb, targets: [], disconnected: false };
    observers.push(this.entry);
  }
  observe(el: Element) {
    this.entry.targets.push(el);
  }
  unobserve() {}
  disconnect() {
    this.entry.disconnected = true;
  }
}
function resized(el: Element) {
  for (const o of observers) if (!o.disconnected && o.targets.includes(el)) o.cb([], o as unknown as ResizeObserver);
}

/** A scroller with a settable height over 2,000px of content. */
function scroller(clientHeight: number, scrollTop: number) {
  const el = document.createElement('div');
  let h = clientHeight;
  let top = scrollTop;
  Object.defineProperty(el, 'clientHeight', { configurable: true, get: () => h });
  Object.defineProperty(el, 'scrollHeight', { configurable: true, get: () => 2000 });
  Object.defineProperty(el, 'scrollTop', {
    configurable: true,
    get: () => top,
    set: (v: number) => {
      top = Math.max(0, Math.min(v, 2000 - h));
    },
  });
  return {
    el,
    setHeight: (v: number) => {
      h = v;
    },
  };
}

afterEach(() => {
  cleanup();
  observers = [];
  vi.unstubAllGlobals();
  vi.clearAllMocks();
  document.documentElement.removeAttribute('data-keyboard');
});

describe('stick to the newest message on resize', () => {
  it('judges the end against the height before the resize', () => {
    expect(wasAtBottom(2000, 1300, 700, 48)).toBe(true);
    expect(wasAtBottom(2000, 1300, 400, 48)).toBe(false);
    expect(wasAtBottom(2000, 1260, 700, 48)).toBe(true);
  });

  it('keeps the end in view when the keyboard shortens the thread', () => {
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);
    const { el, setHeight } = scroller(700, 1300); // at the end
    const stop = pinToBottomOnResize(el, () => false, 48);
    setHeight(400);
    resized(el);
    expect(el.scrollTop).toBe(1600);
    expect(el.scrollTop + el.clientHeight).toBe(el.scrollHeight);
    // Keyboard closes: still at the end.
    setHeight(700);
    resized(el);
    expect(el.scrollTop + el.clientHeight).toBe(el.scrollHeight);
    stop();
  });

  it('leaves a reader who scrolled up where they are', () => {
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);
    const { el, setHeight } = scroller(700, 200);
    const stop = pinToBottomOnResize(el, () => false, 48);
    setHeight(400);
    resized(el);
    expect(el.scrollTop).toBe(200);
    stop();
  });

  it('pins while following a reply even from a little above the end', () => {
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);
    const { el, setHeight } = scroller(700, 1000);
    const stop = pinToBottomOnResize(el, () => true, 48);
    setHeight(400);
    resized(el);
    expect(el.scrollTop).toBe(1600);
    stop();
  });

  it('stops observing on cleanup', () => {
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);
    const { el, setHeight } = scroller(700, 1300);
    const stop = pinToBottomOnResize(el, () => false, 48);
    stop();
    setHeight(400);
    resized(el);
    expect(el.scrollTop).toBe(1300);
  });
});

it('caps the composer at 40% of what is on screen', () => {
  const win = (height: number) => ({ visualViewport: { height }, innerHeight: 844 }) as unknown as Window;
  expect(composerMaxHeight(win(844))).toBe(338);
  expect(composerMaxHeight(win(508))).toBe(203);
  // A short landscape screen with the keyboard up: never more than half of it.
  expect(composerMaxHeight(win(200))).toBe(100);
  expect(composerMaxHeight({ visualViewport: null, innerHeight: 1000 } as unknown as Window)).toBe(400);
});

describe('chat page with the phone keyboard', () => {
  function renderChat() {
    vi.mocked(api).get.mockImplementation(async (path: string) => {
      if (path === '/api/v1/models') return { models: [], managed_models: [] } as never;
      return { conversations: [], results: [] } as never;
    });
    const me = {
      id: 'u1',
      active_team_id: '',
      teams: [],
      feature_flags: {},
      chat_enabled: true,
      chat_available: true,
    } as unknown as Me;
    return render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <SessionContext.Provider value={{ me, config: null, loading: false, error: null, refresh: () => {} }}>
          <MemoryRouter initialEntries={['/chat']}>
            <Routes>
              <Route path="/chat" element={<ChatPage />} />
            </Routes>
          </MemoryRouter>
        </SessionContext.Provider>
      </QueryClientProvider>,
    );
  }

  it('pins the thread to its end when the thread is resized', async () => {
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);
    const { container } = renderChat();
    const thread = container.querySelector('.chat-thread') as HTMLElement;
    await waitFor(() => expect(observers.some((o) => o.targets.includes(thread))).toBe(true));
    let top = 1300;
    let h = 700;
    Object.defineProperty(thread, 'clientHeight', { configurable: true, get: () => h });
    Object.defineProperty(thread, 'scrollHeight', { configurable: true, get: () => 2000 });
    Object.defineProperty(thread, 'scrollTop', {
      configurable: true,
      get: () => top,
      set: (v: number) => {
        top = v;
      },
    });
    // The observer recorded the jsdom height (0) at mount: one resize to 700
    // first, then the keyboard takes 300px.
    act(() => resized(thread));
    top = 1300;
    h = 400;
    act(() => resized(thread));
    expect(top).toBe(2000);
  });

  it('undoes the iOS page pan only while the keyboard is up', () => {
    const vv = Object.assign(new EventTarget(), { height: 844, offsetTop: 0, scale: 1 });
    Object.defineProperty(window, 'visualViewport', { configurable: true, value: vv });
    const scrollTo = vi.fn();
    vi.stubGlobal('scrollTo', scrollTo);
    renderChat();

    // Pinch-zoom panning with no keyboard is the reader's own: left alone.
    vv.offsetTop = 120;
    vv.dispatchEvent(new Event('scroll'));
    expect(scrollTo).not.toHaveBeenCalled();

    document.documentElement.setAttribute('data-keyboard', 'open');
    vv.height = 508;
    vv.dispatchEvent(new Event('resize'));
    expect(scrollTo).toHaveBeenCalledWith(0, 0);
    Object.defineProperty(window, 'visualViewport', { configurable: true, value: undefined });
  });
});

describe('keyboard-aware styles', () => {
  const read = (p: string) => readFileSync(join(__dirname, p), 'utf8');
  const chatCSS = read('chat.css');
  const shellCSS = read('../../app/shell.css');

  it('lets Android shrink the layout for the keyboard', () => {
    expect(read('../../../index.html')).toMatch(/<meta name="viewport" content="[^"]*interactive-widget=resizes-content[^"]*"/);
  });

  it('sizes the chat to what is on screen, not the full window', () => {
    expect(chatCSS).toMatch(/\.chat-layout \{[^}]*height: calc\(var\(--janus-vvh\) - var\(--chat-top/);
    const phone = chatCSS.slice(chatCSS.indexOf('@media (max-width: 767px)'));
    expect(phone).toMatch(/\.chat-layout \{[^}]*var\(--janus-vvh\)[^}]*--janus-bottom-nav-height/);
  });

  it('gives the nav room back while the keyboard is up', () => {
    expect(shellCSS).toMatch(/\[data-keyboard='open'\] \.bottom-nav \{\s*display: none;/);
    const open = chatCSS.match(/\[data-keyboard='open'\] \.chat-layout \{([^}]*)\}/g) ?? [];
    expect(open.join('\n')).toMatch(/height: calc\(var\(--janus-vvh\) - var\(--chat-top, var\(--janus-topbar-height\)\)\);/);
    expect(open.join('\n')).not.toMatch(/bottom-nav-height|safe-area-inset-bottom/);
    expect(open.join('\n')).toMatch(/min-height: 0/);
  });

  it('caps the composer by the visible height', () => {
    expect(chatCSS).toMatch(/\.chat-input \{[^}]*max-height: min\(40dvh, calc\(var\(--janus-vvh\) \* 0\.4\)\)/);
  });
});
