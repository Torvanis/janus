import type { ReactNode } from 'react';
import { userLookup } from '../lib/lookups';
import { t } from '../lib/i18n';
import { LookupInput } from './LookupInput';

/**
 * Choose one person by typing part of a name or email. It searches on the
 * server, so everyone can be found however large the directory is. The wrapper
 * is a div, not Field's label: clicking a label presses the first button in it,
 * which here is the one that removes the chosen person.
 */
export function PersonPicker({
  label,
  value,
  onChange,
}: {
  label: string;
  /** User id; '' for nobody chosen. */
  value: string;
  onChange: (id: string) => void;
}): ReactNode {
  return (
    <div className="field">
      <span className="field-label">
        {label}
        <span aria-hidden="true" style={{ color: 'var(--janus-color-danger-fg)' }}>
          {' '}
          *
        </span>
      </span>
      <LookupInput
        label={label}
        value={value ? [value] : []}
        onChange={(ids) => onChange(ids.at(-1) ?? '')}
        placeholder={t('lookup.personPlaceholder')}
        chosenPlaceholder={t('lookup.changePlaceholder')}
        {...userLookup}
      />
    </div>
  );
}
