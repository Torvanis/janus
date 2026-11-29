/**
 * The installable web app, page side: registers the service worker
 * (production builds only), keeps the browser's install prompt until the
 * app chooses to offer it, tells the page when a new version is waiting,
 * and drops the worker's caches on sign-out.
 */

/** Same value as CACHE_PREFIX in src/sw/routing.ts (a test keeps them equal). */
export const SW_CACHE_PREFIX = 'janus-shell-';

/** The event Chrome, Edge and Samsung Internet fire when the app can be installed. */
export interface BeforeInstallPromptEvent extends Event {
  prompt(): Promise<void>;
  readonly userChoice: Promise<{ outcome: 'accepted' | 'dismissed'; platform?: string }>;
}

type Listener = () => void;

let deferredPrompt: BeforeInstallPromptEvent | null = null;
let waitingWorker: ServiceWorker | null = null;
let installedNow = false;
const listeners = new Set<Listener>();

function notify(): void {
  for (const listener of listeners) listener();
}

/** Subscribe to prompt / update / installed changes; returns the unsubscribe. */
export function subscribePwa(listener: Listener): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

/** The captured install prompt, if the browser offered one and it is unused. */
export function installPrompt(): BeforeInstallPromptEvent | null {
  return deferredPrompt;
}

/** A prompt can be shown once; after that the browser offers a new one or none. */
export function consumeInstallPrompt(): void {
  deferredPrompt = null;
  notify();
}

/** True once the browser said the app was installed in this page's life. */
export function installedThisSession(): boolean {
  return installedNow;
}

/** Whether a new version is installed and waiting for the page to reload. */
export function updateWaiting(): boolean {
  return waitingWorker !== null;
}

/**
 * Listens for the browser's install prompt. Runs at startup, before React,
 * because the event can fire before the first render. The browser's own
 * mini-infobar is held back (preventDefault) so the app offers installing
 * at a calm moment instead (see InstallOffer).
 */
export function captureInstallPrompt(win: Window = window): void {
  win.addEventListener('beforeinstallprompt', (event) => {
    event.preventDefault();
    deferredPrompt = event as BeforeInstallPromptEvent;
    notify();
  });
  win.addEventListener('appinstalled', () => {
    installedNow = true;
    deferredPrompt = null;
    notify();
  });
}

function trackWaiting(registration: ServiceWorkerRegistration): void {
  const consider = (worker: ServiceWorker | null) => {
    // A waiting worker while another one controls the page is an update;
    // on a first install nothing controls the page and there is nothing to say.
    if (worker && navigator.serviceWorker.controller) {
      waitingWorker = worker;
      notify();
    }
  };
  if (registration.waiting) consider(registration.waiting);
  registration.addEventListener('updatefound', () => {
    const installing = registration.installing;
    installing?.addEventListener('statechange', () => {
      if (installing.state === 'installed') consider(installing);
    });
  });
}

/**
 * Registers /sw.js in a production build. The Vite dev server never
 * registers it: there is no built shell to keep, and a worker would serve
 * stale modules during development.
 */
export function registerServiceWorker(): void {
  if (!import.meta.env.PROD || !('serviceWorker' in navigator)) return;
  const register = () => {
    navigator.serviceWorker
      .register('/sw.js', { scope: '/' })
      .then(trackWaiting)
      .catch(() => {
        // No worker (private mode, policy): the app works the same, online.
      });
  };
  if (document.readyState === 'complete') register();
  else window.addEventListener('load', register, { once: true });
}

/** Moves to the waiting version: the new worker takes over, then the page reloads. */
export function applyUpdate(): void {
  const worker = waitingWorker;
  if (!worker || !('serviceWorker' in navigator)) {
    window.location.reload();
    return;
  }
  navigator.serviceWorker.addEventListener('controllerchange', () => window.location.reload(), { once: true });
  worker.postMessage({ type: 'janus:skip-waiting' });
}

/**
 * Sign-out: drop the worker's caches. They hold the build's own files only,
 * never anything a person did or saw, so this is belt and braces.
 */
export async function clearAppCaches(): Promise<void> {
  try {
    const controller = typeof navigator !== 'undefined' ? navigator.serviceWorker?.controller : null;
    if (controller) {
      controller.postMessage({ type: 'janus:clear-caches' });
      return;
    }
    if (typeof caches === 'undefined') return;
    for (const name of await caches.keys()) {
      if (name.startsWith(SW_CACHE_PREFIX)) await caches.delete(name);
    }
  } catch {
    // Storage unavailable: nothing was cached either.
  }
}
