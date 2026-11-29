import { useState, type ReactNode } from 'react';
import { useMediaQuery } from '../../lib/hooks';
import { ConfirmAction } from '../ConfirmAction';
import { ReportVersions, type VersionedReport } from '../ReportVersions';
import { ConfirmDialog } from '../ui';
import { ActionSheet } from './DrillActions';
import './drill.css';

/** The width at which the saved-report actions fold into a More sheet (the action sheet's phone breakpoint). */
const SAVED_ACTIONS_NARROW = '(max-width: 600px)';

/**
 * The actions on one saved report in the Library. Wide screens show every
 * action inline. Phones show only the two primary actions (Open latest, Run
 * now) and a More button that opens a bottom action sheet with the rest;
 * Delete sits apart at the bottom of the sheet and still asks to confirm.
 */
export function SavedReportActions({
  report,
  canRestore,
  running,
  runDisabled,
  onOpenLatest,
  onRun,
  editLabel,
  onEdit,
  onDuplicate,
  onPublish,
  onSchedule,
  onDelete,
  deleting = false,
}: {
  report: VersionedReport;
  canRestore: boolean;
  running: boolean;
  runDisabled: boolean;
  /** Present when the latest run is complete. */
  onOpenLatest?: () => void;
  onRun: () => void;
  editLabel: 'Edit' | 'Use';
  onEdit: () => void;
  onDuplicate: () => void;
  /** Administrators: publish as an organization template. */
  onPublish?: () => void;
  /** Owners: schedule. */
  onSchedule?: () => void;
  /** Owners: delete, after confirmation. */
  onDelete?: () => void;
  deleting?: boolean;
}): ReactNode {
  const narrow = useMediaQuery(SAVED_ACTIONS_NARROW);
  const [sheet, setSheet] = useState(false);
  const [versions, setVersions] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const name = report.definition.name;
  const primary = (
    <>
      {onOpenLatest && (
        <button type="button" className="btn btn-primary" aria-label={`Open latest ${name}`} onClick={onOpenLatest}>
          Open latest
        </button>
      )}
      <button
        type="button"
        className={`btn ${onOpenLatest ? '' : 'btn-primary'}`}
        aria-label={`Run ${name} now`}
        disabled={runDisabled}
        onClick={onRun}
      >
        {running ? 'Running…' : 'Run now'}
      </button>
    </>
  );
  const deleteConsequence = `Delete ${name}? This removes the saved definition and may stop its schedules.`;

  if (!narrow) {
    return (
      <div className="row wrap report-library-actions">
        {primary}
        <button type="button" className="btn btn-ghost" aria-label={`${editLabel} ${name}`} onClick={onEdit}>
          {editLabel}
        </button>
        <button type="button" className="btn btn-ghost" aria-label={`Duplicate ${name}`} onClick={onDuplicate}>
          Duplicate
        </button>
        <ReportVersions report={report} canRestore={canRestore} />
        {onPublish && (
          <button
            type="button"
            className="btn btn-ghost"
            aria-label={`Publish ${name} as an organization template`}
            onClick={onPublish}
          >
            Publish
          </button>
        )}
        {onSchedule && (
          <button type="button" className="btn btn-ghost" aria-label={`Schedule ${name}`} onClick={onSchedule}>
            Schedule
          </button>
        )}
        {onDelete && (
          <ConfirmAction label={`Delete ${name}`} consequence={deleteConsequence} busy={deleting} onConfirm={onDelete}>
            Delete
          </ConfirmAction>
        )}
      </div>
    );
  }

  // Each sheet action closes the sheet first, so a panel or dialog it opens
  // is never stacked under it.
  const then = (action: () => void) => () => {
    setSheet(false);
    action();
  };
  return (
    <div className="row report-library-actions report-library-actions-narrow">
      {primary}
      <button
        type="button"
        className="btn btn-ghost"
        aria-label={`More actions for ${name}`}
        aria-haspopup="dialog"
        aria-expanded={sheet}
        onClick={() => setSheet(true)}
      >
        More
      </button>
      {sheet && (
        <ActionSheet kicker="Saved report" title={name} className="report-library-sheet" onClose={() => setSheet(false)}>
          <div className="report-library-sheet-actions">
            <button type="button" aria-label={`${editLabel} ${name}`} onClick={then(onEdit)}>
              {editLabel}
            </button>
            <button type="button" aria-label={`Duplicate ${name}`} onClick={then(onDuplicate)}>
              Duplicate
            </button>
            <button type="button" aria-label={`Versions of ${name}`} onClick={then(() => setVersions(true))}>
              Versions
            </button>
            {onPublish && (
              <button type="button" aria-label={`Publish ${name} as an organization template`} onClick={then(onPublish)}>
                Publish
              </button>
            )}
            {onSchedule && (
              <button type="button" aria-label={`Schedule ${name}`} onClick={then(onSchedule)}>
                Schedule
              </button>
            )}
          </div>
          {onDelete && (
            <div className="report-library-sheet-danger">
              <button
                type="button"
                aria-label={`Delete ${name}`}
                disabled={deleting}
                onClick={then(() => setConfirmDelete(true))}
              >
                Delete
              </button>
            </div>
          )}
        </ActionSheet>
      )}
      <ReportVersions report={report} canRestore={canRestore} open={versions} onClose={() => setVersions(false)} />
      {onDelete && (
        <ConfirmDialog
          open={confirmDelete}
          onClose={() => setConfirmDelete(false)}
          title={`Delete ${name}`}
          consequence={deleteConsequence}
          busy={deleting}
          confirmLabel="Confirm"
          onConfirm={() => {
            onDelete();
            setConfirmDelete(false);
          }}
        />
      )}
    </div>
  );
}
