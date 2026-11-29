import { act, cleanup, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ReactNode } from 'react';
import { SessionContext } from './session';
import { InstallOffer, OfflineScreen } from './InstallOffer';
import { ToastProvider } from '../components/ui';
import { OFFER_STORAGE_KEY } from '../lib/installOffer';
import { captureInstallPrompt, consumeInstallPrompt } from '../lib/pwa';

const ANDROID =
  'Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36';
const IPHONE =
  'Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1';

let media: Record<string, boolean> = {};

function setUserAgent(ua: string, touchPoints = 5): void {
  Object.defineProperty(window.navigator, 'userAgent', { value: ua, configurable: true });
  Object.defineProperty(window.navigator, 'maxTouchPoints', { value: touchPoints, configurable: true });
}

function renderOffer(flags: Record<string, boolean> = {}, path = '/dashboard'): void {
  const me = { id: 'u1', role: 'user', feature_flags: flags } as never;
  const tree: ReactNode = (
    <SessionContext.Provider value={{ me, config: null, loading: false, error: null, refresh: () => {} }}>
      <ToastProvider>
        <MemoryRouter initialEntries={[path]}>
          <InstallOffer />
        </MemoryRouter>
      </ToastProvider>
    </SessionContext.Provider>
  );
  render(tree);
}

/** A synthetic beforeinstallprompt, the way Chrome on Android fires it. */
function firePrompt(outcome: 'accepted' | 'dismissed') {
  const event = new Event('beforeinstallprompt', { cancelable: true }) as Event & {
    prompt: () => Promise<void>;
    userChoice: Promise<{ outcome: string }>;
  };
  event.prompt = vi.fn().mockResolvedValue(undefined);
  event.userChoice = Promise.resolve({ outcome });
  act(() => {
    window.dispatchEvent(event);
  });
  return event;
}

beforeAll(() => captureInstallPrompt(window));

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  media = { '(pointer: coarse)': true };
  window.matchMedia = vi.fn((q: string) => ({
    matches: media[q] === true,
    addEventListener() {},
    removeEventListener() {},
  })) as never;
  // The second visit: one earlier browser session already counted.
  localStorage.setItem(OFFER_STORAGE_KEY, JSON.stringify({ visits: 1 }));
  setUserAgent(ANDROID);
});

afterEach(() => {
  cleanup();
  consumeInstallPrompt();
});

describe('InstallOffer', () => {
  it('Android: shows Install on the second visit and opens the browser prompt', async () => {
    renderOffer();
    expect(screen.queryByRole('heading', { name: 'Install Janus' })).toBeNull(); // no prompt yet
    const event = firePrompt('accepted');
    expect(event.defaultPrevented).toBe(true); // the browser's own mini-infobar is held back
    expect(await screen.findByRole('heading', { name: 'Install Janus' })).toBeTruthy();
    expect(screen.getByText('Open Janus from your home screen, full screen, like an app.')).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Install' }));
    expect(event.prompt).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole('heading', { name: 'Install Janus' })).toBeNull();
    expect(JSON.parse(localStorage.getItem(OFFER_STORAGE_KEY) ?? '{}')).toMatchObject({ visits: 2, installed: true });
  });

  it('Android: cancelling the browser dialog counts as Not now', async () => {
    renderOffer();
    firePrompt('dismissed');
    await userEvent.click(await screen.findByRole('button', { name: 'Install' }));
    const state = JSON.parse(localStorage.getItem(OFFER_STORAGE_KEY) ?? '{}');
    expect(state.installed).toBeUndefined();
    expect(typeof state.dismissedAt).toBe('number');
  });

  it('is not offered on the first visit', () => {
    localStorage.removeItem(OFFER_STORAGE_KEY);
    renderOffer();
    firePrompt('accepted');
    expect(screen.queryByRole('heading', { name: 'Install Janus' })).toBeNull();
    expect(JSON.parse(localStorage.getItem(OFFER_STORAGE_KEY) ?? '{}')).toEqual({ visits: 1 });
  });

  it('Not now hides it and remembers when', async () => {
    renderOffer();
    firePrompt('accepted');
    await userEvent.click(await screen.findByRole('button', { name: 'Not now' }));
    expect(screen.queryByRole('heading', { name: 'Install Janus' })).toBeNull();
    expect(typeof JSON.parse(localStorage.getItem(OFFER_STORAGE_KEY) ?? '{}').dismissedAt).toBe('number');
  });

  it('iPhone Safari: shows the Share → Add to Home Screen steps', () => {
    setUserAgent(IPHONE);
    renderOffer();
    expect(screen.getByRole('heading', { name: 'Add Janus to your Home Screen' })).toBeTruthy();
    expect(screen.getByRole('img', { name: '(the Share icon)' })).toBeTruthy();
    expect(screen.getByText('Add to Home Screen')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Install' })).toBeNull();
  });

  it('nothing when the administrator turned it off, when installed, on a desktop or on Chat', () => {
    setUserAgent(IPHONE);
    renderOffer({ offer_install_app: false });
    expect(screen.queryByRole('region')).toBeNull();
    expect(document.querySelector('.install-offer')).toBeNull();
    cleanup();

    media['(display-mode: standalone)'] = true;
    renderOffer();
    expect(document.querySelector('.install-offer')).toBeNull();
    cleanup();

    media = {};
    renderOffer();
    expect(document.querySelector('.install-offer')).toBeNull();
    cleanup();

    media = { '(pointer: coarse)': true };
    renderOffer({}, '/chat/abc');
    expect(document.querySelector('.install-offer')).toBeNull();
    cleanup();

    renderOffer({ offer_install_app: true });
    expect(document.querySelector('.install-offer')).not.toBeNull();
  });
});

describe('OfflineScreen', () => {
  it('says so calmly and retries', async () => {
    const retry = vi.fn();
    render(<OfflineScreen onRetry={retry} />);
    expect(screen.getByRole('heading', { name: "You're offline." })).toBeTruthy();
    expect(screen.getByText('Janus needs a connection.')).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(retry).toHaveBeenCalled();
  });
});
