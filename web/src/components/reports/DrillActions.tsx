import { useEffect, useId, useRef, type ReactNode } from 'react';
import { createPortal } from 'react-dom';
import { Link } from 'react-router-dom';
import {
  DRILL_MAX_DEPTH,
  drillCrumbs,
  listText,
  type DrillChoice,
  type DrillTarget,
  type ReportDrill,
  type RequestLogLink,
} from '../../lib/reportDrill';
import './drill.css';

/** What a report row value offers: drilling, the builder, and (administrators) the request log. */
export interface RowActions {
  /** Dimension ids whose values can be picked. */
  dimensions: string[];
  dimensionLabel: (id: string) => string;
  /** Levels drilled so far (0 for a report that is not a drill-down). */
  depth: number;
  /** False when this run cannot be drilled by the viewer; the reason is shown instead. */
  canDrill: boolean;
  choices: (dimension: string) => { suggested: DrillChoice[]; more: DrillChoice[] };
  onDrill: (target: DrillTarget, next: string) => void;
  onOpenBuilder?: (dimension: string, value: string) => void;
  /** Administrators only: the request log filtered like the row. */
  requestLink?: (target: DrillTarget) => RequestLogLink;
  busy?: boolean;
  error?: string;
}

/**
 * A bottom action sheet on phones and a centered popover on wider screens
 * (drill.css). Escape, the close button or the backdrop closes it; Tab stays
 * inside, and focus returns to whatever opened it.
 *
 * It renders into document.body, above the app's sticky top bar and bottom
 * tab bar: inside the page it would share their stacking context and the tab
 * bar would cover the bottom of the sheet.
 */
export function ActionSheet({
  kicker,
  title,
  onClose,
  className = '',
  children,
}: {
  kicker: string;
  title: string;
  onClose: () => void;
  className?: string;
  children: ReactNode;
}): ReactNode {
  const titleID = useId();
  const sheet = useRef<HTMLDivElement>(null);
  // Callers pass a fresh onClose each render; the open/close effect runs once.
  const close = useRef(onClose);
  useEffect(() => {
    close.current = onClose;
  }, [onClose]);
  useEffect(() => {
    const opener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    sheet.current?.querySelector<HTMLElement>('button, a, select')?.focus();
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        close.current();
        return;
      }
      if (event.key !== 'Tab' || !sheet.current) return;
      const items = Array.from(sheet.current.querySelectorAll<HTMLElement>('button, a[href], select')).filter(
        (el) => !el.hasAttribute('disabled'),
      );
      const first = items[0];
      const last = items.at(-1);
      if (!first || !last) return;
      if (event.shiftKey && document.activeElement === first) {
        event.preventDefault();
        last.focus();
      } else if (!event.shiftKey && document.activeElement === last) {
        event.preventDefault();
        first.focus();
      }
    };
    document.addEventListener('keydown', onKey);
    return () => {
      document.removeEventListener('keydown', onKey);
      if (opener?.isConnected) opener.focus();
    };
  }, []);
  return createPortal(
    <>
      <div className="report-row-sheet-backdrop" aria-hidden="true" onClick={onClose} />
      <div
        ref={sheet}
        className={`report-row-sheet ${className}`.trim()}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleID}
      >
        <div className="report-row-sheet-grip" aria-hidden="true" />
        <div className="report-row-sheet-head">
          <div>
            <p className="report-row-sheet-kicker">{kicker}</p>
            <h3 id={titleID}>{title}</h3>
          </div>
          <button type="button" className="report-row-sheet-close" aria-label="Close" onClick={onClose}>
            ×
          </button>
        </div>
        {children}
      </div>
    </>,
    document.body,
  );
}

/**
 * Actions for one row value: drilling, the builder and the request log, in
 * an ActionSheet opened by a click or tap, never by hovering.
 */
export function RowActionSheet({
  target,
  actions,
  onClose,
}: {
  target: DrillTarget;
  actions: RowActions;
  onClose: () => void;
}): ReactNode {
  const name = actions.dimensionLabel(target.dimension);
  const { suggested, more } = actions.choices(target.dimension);
  const link = actions.requestLink?.(target);
  const deepest = actions.depth >= DRILL_MAX_DEPTH;
  return (
    <ActionSheet kicker={name} title={target.label} onClose={onClose}>
      {!actions.canDrill ? (
        <p className="report-row-sheet-note">Drill-down is available on your own personal reports.</p>
      ) : deepest ? (
        <p className="report-row-sheet-note">
          This is the deepest level ({DRILL_MAX_DEPTH}). Go back a level to drill another way.
        </p>
      ) : (
        <section className="report-row-sheet-drill" aria-label={`Drill into ${target.label}`}>
          <h4>Drill into {target.label}</h4>
          <div className="report-row-sheet-choices">
            {suggested.map((choice) => (
              <button key={choice.id} type="button" disabled={actions.busy} onClick={() => actions.onDrill(target, choice.id)}>
                By {choice.label.toLowerCase()}
              </button>
            ))}
          </div>
          {more.length > 0 && (
            <label className="report-row-sheet-more">
              <span>Or by another field</span>
              <select
                aria-label="Group by another field"
                value=""
                disabled={actions.busy}
                onChange={(event) => {
                  if (event.target.value) actions.onDrill(target, event.target.value);
                }}
              >
                <option value="">Choose a field</option>
                {more.map((choice) => (
                  <option key={choice.id} value={choice.id}>
                    {choice.label}
                  </option>
                ))}
              </select>
            </label>
          )}
          {actions.busy && <p role="status">Starting the report…</p>}
        </section>
      )}
      {actions.error && (
        <p className="report-row-sheet-error" role="alert">
          {actions.error}
        </p>
      )}
      <div className="report-row-sheet-links">
        {actions.onOpenBuilder && (
          <button
            type="button"
            onClick={() => {
              actions.onOpenBuilder?.(target.dimension, target.value);
              onClose();
            }}
          >
            Edit a report filtered to this value
          </button>
        )}
        {link && (
          <>
            <Link to={link.href}>See requests</Link>
            {link.notApplied.length > 0 && (
              <p className="report-row-sheet-note">
                The request log can&apos;t filter by {listText(link.notApplied)}, so it shows requests without{' '}
                {link.notApplied.length === 1 ? 'that filter' : 'those filters'}.
              </p>
            )}
          </>
        )}
      </div>
    </ActionSheet>
  );
}

/** "Executive overview › Team: Engineering › Model: gpt-x"; each earlier crumb opens its run. */
export function DrillCrumbs({
  drill,
  dimensionLabel,
  onOpen,
}: {
  drill?: ReportDrill | null;
  dimensionLabel: (id: string) => string;
  onOpen: (runID: string) => void;
}): ReactNode {
  const crumbs = drillCrumbs(drill, dimensionLabel);
  const last = drill?.path.at(-1);
  if (!crumbs.length || !last) return null;
  return (
    <nav className="report-drill-crumbs" aria-label="Drill-down path">
      <ol>
        {crumbs.map((crumb, i) => (
          <li key={`${crumb.runID}-${i}`}>
            {crumb.current ? (
              <span aria-current="page">{crumb.text}</span>
            ) : (
              <button type="button" onClick={() => onOpen(crumb.runID)}>
                {crumb.text}
              </button>
            )}
          </li>
        ))}
      </ol>
      <p>Grouped by {dimensionLabel(last.next_dimension).toLowerCase()}</p>
    </nav>
  );
}
