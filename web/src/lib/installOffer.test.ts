import { describe, expect, it } from 'vitest';
import {
  DISMISS_DAYS,
  OFFER_STORAGE_KEY,
  countVisit,
  decideOffer,
  detectPlatform,
  dismissOffer,
  isStandalone,
  isTouchDevice,
  markInstalled,
  readOfferState,
  type OfferInputs,
} from './installOffer';

const NOW = Date.UTC(2026, 10, 27, 12);
const DAY = 24 * 60 * 60 * 1000;

const UA = {
  androidChrome:
    'Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36',
  samsung:
    'Mozilla/5.0 (Linux; Android 14; SM-S918B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/26.0 Chrome/122.0.0.0 Mobile Safari/537.36',
  iphoneSafari:
    'Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1',
  ipadSafariDesktopUA:
    'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15',
  iphoneChrome:
    'Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/131.0.6778.73 Mobile/15E148 Safari/604.1',
  iphoneFirefox:
    'Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) FxiOS/133.0 Mobile/15E148 Safari/605.1.15',
  iphoneInstagram:
    'Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Instagram 355.0.0.0',
  iphoneWebView: 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148',
  macSafari:
    'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15',
  desktopChrome:
    'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36',
};

function inputs(over: Partial<OfferInputs> = {}): OfferInputs {
  return {
    enabled: true,
    signedIn: true,
    platform: 'android',
    standalone: false,
    touchDevice: true,
    hasPrompt: true,
    busyPage: false,
    state: { visits: 2 },
    now: NOW,
    ...over,
  };
}

function memoryStorage(seed: Record<string, string> = {}) {
  const data = new Map(Object.entries(seed));
  return {
    getItem: (k: string) => data.get(k) ?? null,
    setItem: (k: string, v: string) => void data.set(k, v),
    data,
  };
}

describe('detectPlatform', () => {
  it('tells Android, iPhone/iPad Safari, other iOS browsers and desktops apart', () => {
    expect(detectPlatform({ userAgent: UA.androidChrome, maxTouchPoints: 5 })).toBe('android');
    expect(detectPlatform({ userAgent: UA.samsung, maxTouchPoints: 5 })).toBe('android');
    expect(detectPlatform({ userAgent: UA.iphoneSafari, maxTouchPoints: 5 })).toBe('ios-safari');
    // iPadOS Safari asks for desktop sites with a Mac user agent; touch gives it away.
    expect(detectPlatform({ userAgent: UA.ipadSafariDesktopUA, maxTouchPoints: 5 })).toBe('ios-safari');
    expect(detectPlatform({ userAgent: UA.macSafari, maxTouchPoints: 0 })).toBe('other');
    expect(detectPlatform({ userAgent: UA.iphoneChrome, maxTouchPoints: 5 })).toBe('ios-other');
    expect(detectPlatform({ userAgent: UA.iphoneFirefox, maxTouchPoints: 5 })).toBe('ios-other');
    expect(detectPlatform({ userAgent: UA.iphoneInstagram, maxTouchPoints: 5 })).toBe('ios-other');
    expect(detectPlatform({ userAgent: UA.iphoneWebView, maxTouchPoints: 5 })).toBe('ios-other');
    expect(detectPlatform({ userAgent: UA.desktopChrome, maxTouchPoints: 0 })).toBe('other');
  });
});

describe('decideOffer', () => {
  it('offers the browser prompt on Android from the second signed-in visit', () => {
    expect(decideOffer(inputs())).toBe('prompt');
    expect(decideOffer(inputs({ state: { visits: 1 } }))).toBe('none');
    expect(decideOffer(inputs({ state: { visits: 0 } }))).toBe('none');
    expect(decideOffer(inputs({ state: { visits: 7 } }))).toBe('prompt');
  });

  it('waits for the browser prompt on Android (no prompt, no card)', () => {
    expect(decideOffer(inputs({ hasPrompt: false }))).toBe('none');
  });

  it('shows the Add to Home Screen steps on iPhone/iPad Safari only', () => {
    expect(decideOffer(inputs({ platform: 'ios-safari', hasPrompt: false }))).toBe('ios-hint');
    expect(decideOffer(inputs({ platform: 'ios-other', hasPrompt: false }))).toBe('none');
    expect(decideOffer(inputs({ platform: 'other', hasPrompt: false }))).toBe('none');
  });

  it('never offers when signed out, on a desktop, already installed, or on Chat', () => {
    expect(decideOffer(inputs({ signedIn: false }))).toBe('none');
    expect(decideOffer(inputs({ touchDevice: false }))).toBe('none');
    expect(decideOffer(inputs({ standalone: true }))).toBe('none');
    expect(decideOffer(inputs({ platform: 'ios-safari', hasPrompt: false, standalone: true }))).toBe('none');
    expect(decideOffer(inputs({ state: { visits: 3, installed: true } }))).toBe('none');
    expect(decideOffer(inputs({ busyPage: true }))).toBe('none');
  });

  it('respects the administrator turning the offer off', () => {
    expect(decideOffer(inputs({ enabled: false }))).toBe('none');
    expect(decideOffer(inputs({ enabled: false, platform: 'ios-safari', hasPrompt: false }))).toBe('none');
  });

  it('"Not now" hides it for 30 days, then it may come back', () => {
    expect(DISMISS_DAYS).toBe(30);
    expect(decideOffer(inputs({ state: { visits: 3, dismissedAt: NOW - DAY } }))).toBe('none');
    expect(decideOffer(inputs({ state: { visits: 3, dismissedAt: NOW - 29 * DAY } }))).toBe('none');
    expect(decideOffer(inputs({ state: { visits: 3, dismissedAt: NOW - 30 * DAY } }))).toBe('prompt');
    expect(decideOffer(inputs({ state: { visits: 3, dismissedAt: NOW - 45 * DAY } }))).toBe('prompt');
  });
});

describe('offer state in storage', () => {
  it('counts one visit per browser session', () => {
    const local = memoryStorage();
    const tab1 = memoryStorage();
    expect(countVisit(local, tab1).visits).toBe(1);
    expect(countVisit(local, tab1).visits).toBe(1); // reload / next page in the same session
    const tab2 = memoryStorage();
    expect(countVisit(local, tab2).visits).toBe(2);
    expect(readOfferState(local).visits).toBe(2);
  });

  it('remembers Not now and installed', () => {
    const local = memoryStorage();
    countVisit(local, memoryStorage());
    expect(dismissOffer(local, NOW)).toEqual({ visits: 1, dismissedAt: NOW });
    expect(markInstalled(local)).toEqual({ visits: 1, dismissedAt: NOW, installed: true });
    expect(JSON.parse(local.data.get(OFFER_STORAGE_KEY) ?? '{}')).toEqual({ visits: 1, dismissedAt: NOW, installed: true });
  });

  it('survives garbage and unavailable storage', () => {
    expect(readOfferState(memoryStorage({ [OFFER_STORAGE_KEY]: 'not json' }))).toEqual({ visits: 0 });
    expect(readOfferState(memoryStorage({ [OFFER_STORAGE_KEY]: '{"visits":-4,"installed":"yes"}' }))).toEqual({
      visits: 0,
      dismissedAt: undefined,
      installed: undefined,
    });
    const broken = {
      getItem: () => {
        throw new Error('denied');
      },
      setItem: () => {
        throw new Error('denied');
      },
    };
    expect(countVisit(broken, broken)).toEqual({ visits: 0 });
  });
});

describe('display checks', () => {
  const win = (matching: string[], standalone?: boolean) => ({
    matchMedia: (q: string) => ({ matches: matching.includes(q) }),
    navigator: { standalone },
  });
  it('knows when Janus already runs as the installed app', () => {
    expect(isStandalone(win(['(display-mode: standalone)']))).toBe(true);
    expect(isStandalone(win([], true))).toBe(true); // iOS home screen
    expect(isStandalone(win([]))).toBe(false);
  });
  it('treats a coarse main pointer as a phone or tablet', () => {
    expect(isTouchDevice(win(['(pointer: coarse)']))).toBe(true);
    expect(isTouchDevice(win(['(pointer: fine)']))).toBe(false);
  });
});
