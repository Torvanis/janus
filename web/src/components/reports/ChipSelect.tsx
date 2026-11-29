/**
 * Checkbox chips for picking several items (metrics, report sections) and an
 * ordered grouping picker. Each chip is a native button with the checkbox
 * role, so Tab reaches it and Space or Enter toggles it; chips wrap on a
 * phone instead of scrolling a native multi-select.
 */
import { useId, type ReactNode } from 'react';
import './builder.css';

export interface ChipOption {
  id: string;
  label: string;
}

export function ChipSelect({
  label,
  options,
  values,
  onChange,
  hint,
}: {
  label: string;
  options: ChipOption[];
  values: string[];
  onChange: (next: string[]) => void;
  hint?: ReactNode;
}) {
  const hintId = useId();
  // Saved values the catalog no longer lists stay selected until removed.
  const unknown = values.filter((v) => !options.some((o) => o.id === v));
  const toggle = (id: string) => onChange(values.includes(id) ? values.filter((v) => v !== id) : [...values, id]);
  return (
    <fieldset className="report-chip-field" aria-describedby={hint ? hintId : undefined}>
      <legend>{label}</legend>
      <div className="report-chips">
        {options.map((o) => {
          const on = values.includes(o.id);
          return (
            <button
              key={o.id}
              type="button"
              role="checkbox"
              aria-checked={on}
              className={`report-chip${on ? ' is-on' : ''}`}
              onClick={() => toggle(o.id)}
            >
              <span aria-hidden="true" className="report-chip-mark">
                {on ? '✓' : ''}
              </span>
              {o.label}
            </button>
          );
        })}
        {unknown.map((v) => (
          <button
            key={v}
            type="button"
            role="checkbox"
            aria-checked
            className="report-chip is-on is-unknown"
            onClick={() => toggle(v)}
          >
            <span aria-hidden="true" className="report-chip-mark">
              ✓
            </span>
            No longer available ({v || 'none'})
          </button>
        ))}
      </div>
      {hint && (
        <p className="field-hint" id={hintId}>
          {hint}
        </p>
      )}
    </fieldset>
  );
}

export const MAX_GROUPINGS = 3;

/** Up to three groupings, in order, as removable chips plus an "Add grouping" picker. */
export function GroupingChips({
  options,
  values,
  onChange,
}: {
  options: ChipOption[];
  values: string[];
  onChange: (next: string[]) => void;
}) {
  const label = (id: string) => options.find((o) => o.id === id)?.label ?? `No longer available (${id})`;
  const left = options.filter((o) => !values.includes(o.id));
  return (
    <fieldset className="report-chip-field">
      <legend>Group rows by</legend>
      <div className="report-chips">
        {values.map((id, i) => (
          <span key={id} className="report-chip is-on report-grouping-chip">
            <span className="report-chip-order" aria-hidden="true">
              {i + 1}
            </span>
            {label(id)}
            <button
              type="button"
              className="report-chip-remove"
              aria-label={`Remove grouping ${label(id)}`}
              onClick={() => onChange(values.filter((v) => v !== id))}
            >
              ×
            </button>
          </span>
        ))}
        {!values.length && <span className="secondary">No grouping: one row for the whole period.</span>}
      </div>
      {values.length < MAX_GROUPINGS && left.length > 0 ? (
        <label className="report-inline-field">
          <span className="field-label">Add grouping</span>
          <select
            className="input"
            aria-label="Add grouping"
            value=""
            onChange={(e) => {
              if (e.target.value) onChange([...values, e.target.value]);
            }}
          >
            <option value="">Choose…</option>
            {left.map((o) => (
              <option key={o.id} value={o.id}>
                {o.label}
              </option>
            ))}
          </select>
        </label>
      ) : (
        values.length >= MAX_GROUPINGS && (
          <p className="field-hint">Up to {MAX_GROUPINGS} groupings. Remove one to add another.</p>
        )
      )}
    </fieldset>
  );
}
