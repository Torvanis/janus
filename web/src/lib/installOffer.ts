/**
 * When Janus offers to be installed as an app (home-screen web app), as pure
 * functions over plain inputs so every rule is tested without a browser.
 *
 * The rules (owner decisions):
 *   - only signed in, and only from the person's second visit;
 *   - only on a phone or tablet (a touch screen is the main pointer);
 *   - never when Janus already runs as the installed app;
 *   - "Not now" hides it for 30 days; installing hides it for good;
 *   - an administrator can turn the offer off (feature flag offer_install_app).
 *
 * Chrome, Edge and Samsung Internet (Android) hand the page an install
 * prompt; iPhone and iPad Safari have none, so there the offer is a short
 * how-to (Share, then Add to Home Screen). Other iOS browsers and in-app
 * browsers get nothing: the steps differ or cannot work there.
 */

export const OFFER_STORAGE_KEY = 'janus.installOffer';
const VISIT_SESSION_KEY = 'janus.installOffer.visit';

/** How long "Not now" keeps the offer away. */
export const DISMISS_DAYS = 30;
const DAY_MS = 24 * 60 * 60 * 1000;

export type InstallPlatform = 'android' | 'ios-safari' | 'ios-other' | 'other';

export type OfferKind = 'none' | 'prompt' | 'ios-hint';

export interface OfferState {
  /** Signed-in visits counted so far (one per browser session). */
  visits: number;
  /** When "Not now" was last chosen (ms since epoch). */
  dismissedAt?: number;
  /** The person installed the app (accepted the prompt, or the browser said so). */
  installed?: boolean;
}

export interface OfferInputs {
  /** The administrator's switch (true unless turned off). */
  enabled: boolean;
  signedIn: boolean;
  platform: InstallPlatform;
  /** Already running as the installed app. */
  standalone: boolean;
  /** A phone or tablet: the main pointer is a finger. */
  touchDevice: boolean;
  /** The browser handed the page an install prompt (beforeinstallprompt). */
  hasPrompt: boolean;
  /** The page is one where a card would get in the way (Chat's composer). */
  busyPage: boolean;
  state: OfferState;
  now: number;
}

/** Which install offer to show, if any. */
export function decideOffer(i: OfferInputs): OfferKind {
  if (!i.enabled || !i.signedIn || i.standalone || !i.touchDevice || i.busyPage) return 'none';
  if (i.state.installed) return 'none';
  if (i.state.visits < 2) return 'none';
  if (i.state.dismissedAt !== undefined && i.now - i.state.dismissedAt < DISMISS_DAYS * DAY_MS) return 'none';
  if (i.hasPrompt) return 'prompt';
  if (i.platform === 'ios-safari') return 'ios-hint';
  return 'none';
}

export interface PlatformFacts {
  userAgent: string;
  /** navigator.maxTouchPoints: iPadOS Safari reports a Mac user agent. */
  maxTouchPoints: number;
}

// iOS browsers other than Safari name themselves; in-app browsers (social,
// chat and mail apps) either name the app or omit "Safari/" entirely.
const IOS_OTHER_BROWSER = /CriOS|FxiOS|EdgiOS|OPiOS|OPT\/|YaBrowser|DuckDuckGo|Brave|GSA\//;
const IN_APP = /FBAN|FBAV|FB_IAB|Instagram|LinkedInApp|Twitter|Snapchat|MicroMessenger|Line\/|Slack|Teams\/|Pinterest|WhatsApp/;

export function detectPlatform(f: PlatformFacts): InstallPlatform {
  const ua = f.userAgent;
  const ios = /iPhone|iPad|iPod/.test(ua) || (/Macintosh/.test(ua) && f.maxTouchPoints > 1);
  if (ios) {
    if (IOS_OTHER_BROWSER.test(ua) || IN_APP.test(ua) || !/Safari\//.test(ua)) return 'ios-other';
    return 'ios-safari';
  }
  if (/Android/.test(ua)) return 'android';
  return 'other';
}

interface MediaWindow {
  matchMedia(query: string): { matches: boolean };
  navigator: { standalone?: boolean };
}

/** Running as the installed app (Android/desktop display mode, or iOS home screen). */
export function isStandalone(win: MediaWindow): boolean {
  return (
    win.matchMedia('(display-mode: standalone)').matches ||
    win.matchMedia('(display-mode: fullscreen)').matches ||
    win.matchMedia('(display-mode: minimal-ui)').matches ||
    win.navigator.standalone === true
  );
}

/** A phone or tablet: the main pointer is coarse (a finger). */
export function isTouchDevice(win: Pick<MediaWindow, 'matchMedia'>): boolean {
  return win.matchMedia('(pointer: coarse)').matches;
}

interface StorageLike {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
}

export function readOfferState(storage: StorageLike): OfferState {
  try {
    const raw = storage.getItem(OFFER_STORAGE_KEY);
    if (!raw) return { visits: 0 };
    const parsed = JSON.parse(raw) as Partial<OfferState>;
    return {
      visits: typeof parsed.visits === 'number' && parsed.visits >= 0 ? parsed.visits : 0,
      dismissedAt: typeof parsed.dismissedAt === 'number' ? parsed.dismissedAt : undefined,
      installed: parsed.installed === true ? true : undefined,
    };
  } catch {
    return { visits: 0 };
  }
}

export function writeOfferState(storage: StorageLike, state: OfferState): void {
  try {
    storage.setItem(OFFER_STORAGE_KEY, JSON.stringify(state));
  } catch {
    // Private mode or full storage: the offer just isn't remembered.
  }
}

/**
 * Counts this signed-in visit once per browser session (a reload or a second
 * page in the same tab is the same visit) and returns the updated state.
 */
export function countVisit(local: StorageLike, session: StorageLike): OfferState {
  const state = readOfferState(local);
  try {
    if (session.getItem(VISIT_SESSION_KEY)) return state;
    session.setItem(VISIT_SESSION_KEY, '1');
  } catch {
    return state;
  }
  const next = { ...state, visits: state.visits + 1 };
  writeOfferState(local, next);
  return next;
}

/** "Not now": away for DISMISS_DAYS. */
export function dismissOffer(storage: StorageLike, now: number): OfferState {
  const next = { ...readOfferState(storage), dismissedAt: now };
  writeOfferState(storage, next);
  return next;
}

/** Installed: never offered again on this device. */
export function markInstalled(storage: StorageLike): OfferState {
  const next = { ...readOfferState(storage), installed: true };
  writeOfferState(storage, next);
  return next;
}
