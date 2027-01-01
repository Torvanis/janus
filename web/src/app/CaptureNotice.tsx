import { type ReactNode } from 'react';
import { useSession } from './session';
import { formatDateTime } from '../lib/format';
import { t } from '../lib/i18n';

/** Shown on every page while an administrator records prompts or answers that may include this person's. */
export function CaptureNotice(): ReactNode {
  const { me } = useSession();
  const capture = me?.content_capture;
  if (!capture) return null;
  return (
    <div className="banner banner-warning" role="status">
      <span>{capture.until ? t('captureNotice.until', { time: formatDateTime(capture.until) }) : t('captureNotice.noEnd')}</span>
    </div>
  );
}
