import type { LicenseDocument } from './types';
import { formatDateTime, formatNumber } from './format';
import { t } from './i18n';
import { renewalAttention, suppressExpiring } from './licenseNotice';

export type LicenseVerdictLevel = 'ok' | 'attention' | 'unlicensed';

export interface LicenseVerdict {
  level: LicenseVerdictLevel;
  /** One-line headline shown next to the status icon. */
  headline: string;
  /** Short context line under the headline. */
  summary: string;
  /** Every reason the page is not green, most severe first. Empty when ok. */
  reasons: string[];
  /** True when automatic renewal is confirmed and fresh. */
  autoRenewing: boolean;
}

/**
 * Collapses everything the license page knows into one verdict: a green check
 * when nothing needs doing, a yellow "attention" when work continues but an
 * administrator should act, and a red X when creation is paused because the
 * gateway is not properly licensed. The server remains the authority on each
 * input; this only ranks them for display.
 */
export function licenseVerdict(doc: LicenseDocument, now = Date.now()): LicenseVerdict {
  const lic = doc.license;
  const sync = doc.license_sync;
  const autoRenewing = suppressExpiring(lic.status, doc.renewal_notice, now);
  const reasons: string[] = [];
  const add = (reason: string | null | undefined) => {
    if (reason && !reasons.includes(reason)) reasons.push(reason);
  };

  const noKey = lic.status === 'unlicensed';
  const unlicensed = noKey || lic.status === 'expired' || lic.status === 'invalid';
  if (noKey) add(t('adminSystem.license.noKeyNotice'));
  else if (unlicensed) add(t('adminSystem.license.restrictedNotice'));
  if (lic.error) add(lic.error);
  if (lic.status === 'grace' && lic.expires_at) {
    add(t('adminSystem.license.graceNotice', { time: formatDateTime(lic.expires_at) }));
  }
  if (lic.status === 'expiring' && lic.expires_at && !autoRenewing) {
    add(t('adminSystem.license.expiringNotice', { time: formatDateTime(lic.expires_at) }));
  }
  // Renewal and sync problems collapse into one line; the renewal panel
  // below carries the specific cause next to its controls.
  const renewal = renewalAttention(doc.renewal_notice, now);
  const syncTrouble = sync?.enabled && (sync.health === 'error' || sync.health === 'stale');
  if (renewal || syncTrouble || sync?.subscription?.cancel_at_period_end) add(t('adminSystem.license.heroSyncIssue'));
  if (doc.node?.refusing && doc.node.message) add(t('adminSystem.license.nodeRefusing', { error: doc.node.message }));
  else if (doc.node && !doc.node.licensed && doc.node.message)
    add(t('adminSystem.license.nodeSurge', { error: doc.node.message }));
  if (lic.nodes > 0 && doc.nodes_live > lic.nodes) {
    // With no key there is no key to cover anything: the limit is Community's.
    const key = noKey ? 'adminSystem.license.nodesOverNoKey' : 'adminSystem.license.nodesOver';
    add(t(key, { count: formatNumber(doc.nodes_live), limit: formatNumber(lic.nodes) }));
  }
  if (lic.seats > 0 && doc.seats_used > lic.seats) {
    const key = noKey ? 'adminSystem.license.heroSeatsOverNoKey' : 'adminSystem.license.heroSeatsOver';
    add(t(key, { count: formatNumber(doc.seats_used), limit: formatNumber(lic.seats) }));
  }
  if (lic.clock_skew) add(t('adminSystem.license.clockSkew'));
  if (doc.update?.unsupported && doc.update.min_supported) {
    add(t('adminSystem.license.updatesUnsupported', { current: doc.update.current, min: doc.update.min_supported }));
  }

  if (unlicensed) {
    const headline = noKey ? t('adminSystem.license.heroNoKey') : t('adminSystem.license.heroUnlicensed');
    return { level: 'unlicensed', headline, summary: '', reasons, autoRenewing };
  }
  if (reasons.length > 0) {
    return { level: 'attention', headline: t('adminSystem.license.heroAttention'), summary: '', reasons, autoRenewing };
  }

  let summary: string;
  const paidThrough = sync?.subscription?.paid_through;
  if (!lic.installed || lic.edition === 'community') summary = t('adminSystem.license.heroCommunity');
  else if (autoRenewing && paidThrough) summary = t('adminSystem.license.heroAutoRenew', { time: formatDateTime(paidThrough) });
  else if (lic.claims?.term === 'perpetual') summary = t('adminSystem.license.heroPerpetual');
  else if (lic.expires_at) summary = t('adminSystem.license.heroValidUntil', { time: formatDateTime(lic.expires_at) });
  else summary = '';
  return { level: 'ok', headline: t('adminSystem.license.heroOk'), summary, reasons, autoRenewing };
}
