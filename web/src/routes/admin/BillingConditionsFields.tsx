import type { ReactNode } from 'react';
import { t } from '../../lib/i18n';

/**
 * Billing conditions an administrator sets on an upstream (or a model):
 * how that account is billed when the provider's responses cannot say so.
 * Price lines and catalog modifiers that name the tier or region then
 * apply. The server validates the same grammar (usage.CleanBillingConditions).
 */
export interface ConditionDraft {
  tier: string;
  geo: string;
}

const CONDITION_VALUE = /^[a-z0-9][a-z0-9._-]{0,31}$/;

export function conditionDraft(conditions?: Record<string, string>): ConditionDraft {
  return { tier: conditions?.tier ?? '', geo: conditions?.geo ?? '' };
}

/** The request body form: only the set conditions ({} clears them all). */
export function conditionsPatch(draft: ConditionDraft): Record<string, string> {
  const out: Record<string, string> = {};
  const tier = draft.tier.trim().toLowerCase();
  const geo = draft.geo.trim().toLowerCase();
  if (tier) out.tier = tier;
  if (geo) out.geo = geo;
  return out;
}

export function conditionErrors(draft: ConditionDraft): { tier?: string; geo?: string } {
  const errors: { tier?: string; geo?: string } = {};
  const tier = draft.tier.trim().toLowerCase();
  const geo = draft.geo.trim().toLowerCase();
  if (tier && !CONDITION_VALUE.test(tier)) errors.tier = t('billingConditions.invalid');
  if (geo && !CONDITION_VALUE.test(geo)) errors.geo = t('billingConditions.invalid');
  return errors;
}

export function sameConditions(draft: ConditionDraft, saved?: Record<string, string>): boolean {
  const next = conditionsPatch(draft);
  const before = saved ?? {};
  return (next.tier ?? '') === (before.tier ?? '') && (next.geo ?? '') === (before.geo ?? '');
}

export function BillingConditionsFields({
  value,
  onChange,
  hint,
  disabled,
  showErrors,
}: {
  value: ConditionDraft;
  onChange: (next: ConditionDraft) => void;
  hint: string;
  disabled?: boolean;
  showErrors?: boolean;
}): ReactNode {
  const errors = showErrors ? conditionErrors(value) : {};
  const tierLabel = t('billingConditions.tier');
  const geoLabel = t('billingConditions.geo');
  return (
    <fieldset className="billing-conditions stack" style={{ gap: 'var(--janus-space-2)', border: 0, padding: 0, margin: 0 }}>
      <legend className="field-label" style={{ fontWeight: 600, marginBottom: 'var(--janus-space-1)' }}>
        {t('billingConditions.title')}
      </legend>
      <span className="small muted">{hint}</span>
      <div className="row wrap" style={{ gap: 'var(--janus-space-3)', alignItems: 'flex-start' }}>
        <label className="field" style={{ flex: '1 1 12rem' }}>
          <span className="field-label">{tierLabel}</span>
          <input
            className="input mono"
            aria-label={tierLabel}
            value={value.tier}
            placeholder={t('billingConditions.tierPlaceholder')}
            disabled={disabled}
            aria-invalid={Boolean(errors.tier)}
            onChange={(event) => onChange({ ...value, tier: event.target.value })}
          />
          {errors.tier ? (
            <span className="field-error" role="alert">
              {errors.tier}
            </span>
          ) : null}
        </label>
        <label className="field" style={{ flex: '1 1 12rem' }}>
          <span className="field-label">{geoLabel}</span>
          <input
            className="input mono"
            aria-label={geoLabel}
            value={value.geo}
            placeholder={t('billingConditions.geoPlaceholder')}
            disabled={disabled}
            aria-invalid={Boolean(errors.geo)}
            onChange={(event) => onChange({ ...value, geo: event.target.value })}
          />
          {errors.geo ? (
            <span className="field-error" role="alert">
              {errors.geo}
            </span>
          ) : null}
        </label>
      </div>
    </fieldset>
  );
}
