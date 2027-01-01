import type { ReactNode } from 'react';
import { useSignOut } from '../app/useSignOut';
import { t } from '../lib/i18n';
import { SecurityCard } from './SecurityCard';

/**
 * All a person sees after signing in with a temporary or expired password
 * (me.password_change_required): the server refuses everything else until
 * they choose a new one.
 */
export function PasswordChangePage(): ReactNode {
  const signOut = useSignOut();
  return (
    <div className="auth-page">
      <main className="stack" style={{ width: 'min(100%, 460px)', minWidth: 0 }}>
        <h1 className="sr-only">{t('security.changePassword')}</h1>
        <SecurityCard passwordOnly />
        <div className="row" style={{ justifyContent: 'center' }}>
          <button type="button" className="btn btn-ghost" onClick={() => void signOut()}>
            {t('shell.signOut')}
          </button>
        </div>
      </main>
    </div>
  );
}
