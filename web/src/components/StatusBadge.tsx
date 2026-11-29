import type { ReactNode } from 'react';
import { Badge } from './ui';
import { STOPPED_STATUS, statusTone } from '../lib/format';
import { t } from '../lib/i18n';

/**
 * A request's HTTP status as a badge. A request the caller stopped (499) is
 * a normal outcome, not an error: it reads "Stopped" in a calm neutral tone
 * with a short explanation on hover.
 */
export function StatusBadge({ status, streaming }: { status: number; streaming?: boolean }): ReactNode {
  const suffix = streaming ? ` · ${t('requests.stream')}` : '';
  if (status === STOPPED_STATUS) {
    return (
      <Badge tone="neutral" title={t('requests.stoppedHint')}>
        {t('requests.stopped')}
        {suffix}
      </Badge>
    );
  }
  return (
    <Badge tone={statusTone(status)}>
      {status}
      {suffix}
    </Badge>
  );
}
