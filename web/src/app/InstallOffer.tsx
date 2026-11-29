import { useEffect, useState, useSyncExternalStore, type ReactNode } from 'react';
import { useLocation } from 'react-router-dom';
import { useSession } from './session';
import { useToast } from '../components/ui';
import {
  countVisit,
  decideOffer,
  detectPlatform,
  dismissOffer,
  isStandalone,
  isTouchDevice,
  markInstalled,
  readOfferState,
  type OfferState,
} from '../lib/installOffer';
import { applyUpdate, consumeInstallPrompt, installPrompt, installedThisSession, subscribePwa, updateWaiting } from '../lib/pwa';
import './install-offer.css';

function safeStorage(kind: 'localStorage' | 'sessionStorage'): Storage | null {
  try {
    return window[kind];
  } catch {
    return null;
  }
}

const memory = new Map<string, string>();
const memoryStorage = {
  getItem: (key: string) => memory.get(key) ?? null,
  setItem: (key: string, value: string) => void memory.set(key, value),
};

/**
 * The install offer: a small card at the top of the page content, so it
 * never covers the bottom tab bar or a composer. Android browsers get an
 * Install button that opens the browser's own install dialog; iPhone and
 * iPad Safari get the two steps. Not shown on Chat, whose composer fills
 * the screen.
 */
export function InstallOffer(): ReactNode {
  const { me } = useSession();
  const { pathname } = useLocation();
  const local = safeStorage('localStorage') ?? memoryStorage;
  const [state, setState] = useState<OfferState>(() => readOfferState(local));
  const prompt = useSyncExternalStore(subscribePwa, installPrompt, () => null);
  const installedNow = useSyncExternalStore(subscribePwa, installedThisSession, () => false);
  const signedIn = me !== null;

  useEffect(() => {
    if (!signedIn) return;
    setState(countVisit(local, safeStorage('sessionStorage') ?? memoryStorage));
  }, [signedIn, local]);

  useEffect(() => {
    if (installedNow) setState(markInstalled(local));
  }, [installedNow, local]);

  const kind = decideOffer({
    enabled: me?.feature_flags?.offer_install_app !== false,
    signedIn,
    platform: detectPlatform({ userAgent: navigator.userAgent, maxTouchPoints: navigator.maxTouchPoints ?? 0 }),
    standalone: isStandalone(window as unknown as Parameters<typeof isStandalone>[0]),
    touchDevice: isTouchDevice(window),
    hasPrompt: prompt !== null,
    busyPage: pathname === '/chat' || pathname.startsWith('/chat/'),
    state,
    now: Date.now(),
  });
  if (kind === 'none') return null;

  const notNow = () => setState(dismissOffer(local, Date.now()));
  const install = async () => {
    const event = installPrompt();
    if (!event) return;
    consumeInstallPrompt();
    try {
      await event.prompt();
      const choice = await event.userChoice;
      setState(choice.outcome === 'accepted' ? markInstalled(local) : dismissOffer(local, Date.now()));
    } catch {
      setState(dismissOffer(local, Date.now()));
    }
  };

  return (
    <section className="install-offer" aria-labelledby="install-offer-title" data-kind={kind}>
      <img className="install-offer-icon" src="/icons/icon-192.png" alt="" width={40} height={40} />
      <div className="install-offer-text">
        {kind === 'prompt' ? (
          <>
            <h2 id="install-offer-title">Install Janus</h2>
            <p>Open Janus from your home screen, full screen, like an app.</p>
          </>
        ) : (
          <>
            <h2 id="install-offer-title">Add Janus to your Home Screen</h2>
            <p>
              Tap Share <ShareGlyph />, then <strong>Add to Home Screen</strong>.
            </p>
          </>
        )}
      </div>
      <div className="install-offer-actions">
        {kind === 'prompt' ? (
          <button type="button" className="btn btn-primary" onClick={() => void install()}>
            Install
          </button>
        ) : null}
        <button type="button" className="btn btn-ghost" onClick={notNow}>
          Not now
        </button>
      </div>
    </section>
  );
}

/** The iOS Share icon: a box with an arrow pointing up out of it. */
function ShareGlyph(): ReactNode {
  return (
    <svg className="install-offer-share" viewBox="0 0 20 20" width="18" height="18" role="img" aria-label="(the Share icon)">
      <path
        d="M10 2.5v10M6.5 6 10 2.5 13.5 6M6.5 9H5a1 1 0 0 0-1 1v6.5a1 1 0 0 0 1 1h10a1 1 0 0 0 1-1V10a1 1 0 0 0-1-1h-1.5"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.6"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/**
 * Says once when a new version of Janus is installed and waiting. Nothing
 * changes under the open page until the person chooses Reload (or closes
 * every Janus window), so a running chat stream is never cut off.
 */
export function AppUpdateNotice(): ReactNode {
  const toast = useToast();
  const waiting = useSyncExternalStore(subscribePwa, updateWaiting, () => false);
  useEffect(() => {
    if (waiting) toast('A new version of Janus is ready.', 'success', { label: 'Reload', onClick: applyUpdate });
  }, [waiting, toast]);
  return null;
}

/** No connection: shown instead of the app when the session cannot be checked. */
export function OfflineScreen({ onRetry }: { onRetry: () => void }): ReactNode {
  return (
    <div className="state offline-screen" role="alert">
      <h1 className="state-title">You're offline.</h1>
      <p className="state-body">Janus needs a connection.</p>
      <button type="button" className="btn btn-primary" onClick={onRetry}>
        Try again
      </button>
    </div>
  );
}
