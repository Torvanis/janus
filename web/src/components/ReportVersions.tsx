import { useState, type ReactNode } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api } from '../lib/api';
import { formatDateTime } from '../lib/format';
import type { Catalog, ReportDefinition } from '../lib/reports';
import {
  describeChanges,
  listReportVersions,
  restoreReportVersion,
  type Labels,
  type ReportVersion,
} from '../lib/reportVersions';
import { ConfirmDialog, Drawer } from './ui';
import './report-versions.css';

/** The saved report the panel belongs to (a library row). */
export interface VersionedReport {
  id: string;
  revision: number;
  definition: ReportDefinition;
}

function useCatalogLabels(enabled: boolean): Labels {
  const catalog = useQuery({
    queryKey: ['reports', 'catalog-labels'],
    queryFn: () => api.get<Catalog>('/api/v1/reports/catalog'),
    enabled,
    staleTime: 5 * 60_000,
  });
  const labels: Labels = {};
  for (const d of catalog.data?.dimensions ?? []) labels[d.id] = d.label;
  for (const m of catalog.data?.metrics ?? []) labels[m.id] = m.label;
  return labels;
}

function VersionRow({
  version,
  previous,
  labels,
  canRestore,
  onRestore,
}: {
  version: ReportVersion;
  previous?: ReportVersion;
  labels: Labels;
  canRestore: boolean;
  onRestore: (v: ReportVersion) => void;
}) {
  const [open, setOpen] = useState(false);
  const changes = previous ? describeChanges(previous.definition, version.definition, labels) : [];
  return (
    <li className="report-version">
      <div className="report-version-head">
        <div className="report-version-title">
          <strong>Version {version.revision}</strong>
          {version.current ? <span className="badge badge-success">Current</span> : null}
        </div>
        <div className="secondary small">
          {version.author_name || 'Someone no longer on file'} · {formatDateTime(version.created_at)}
          {version.restored_from ? ` · restored from version ${version.restored_from}` : ''}
        </div>
      </div>
      <div className="report-version-actions">
        {previous ? (
          <button
            type="button"
            className="btn btn-sm btn-ghost"
            aria-expanded={open}
            aria-label={`What changed in version ${version.revision}`}
            onClick={() => setOpen(!open)}
          >
            What changed
          </button>
        ) : (
          <span className="small secondary">First version</span>
        )}
        {canRestore && !version.current ? (
          <button
            type="button"
            className="btn btn-sm"
            aria-label={`Restore version ${version.revision}`}
            onClick={() => onRestore(version)}
          >
            Restore this version
          </button>
        ) : null}
      </div>
      {open && previous ? (
        changes.length ? (
          <ul className="report-version-changes" aria-label={`Changes in version ${version.revision}`}>
            {changes.map((c) => (
              <li key={c}>{c}</li>
            ))}
          </ul>
        ) : (
          <p className="small secondary">No report settings changed in this version (only who can see it).</p>
        )
      ) : null}
    </li>
  );
}

/**
 * "Versions" button and panel for a saved report: who changed it and when,
 * what changed between versions, and restoring an older version (saved as a
 * new version, so nothing is lost).
 */
export function ReportVersions({
  report,
  canRestore,
  open: openProp,
  onClose,
}: {
  report: VersionedReport;
  canRestore: boolean;
  /** Controlled: the caller opens the panel from its own control and no Versions button is drawn. */
  open?: boolean;
  onClose?: () => void;
}): ReactNode {
  const [ownOpen, setOwnOpen] = useState(false);
  const controlled = openProp !== undefined;
  const open = controlled ? openProp : ownOpen;
  const setOpen = (next: boolean) => {
    if (controlled) {
      if (!next) onClose?.();
    } else setOwnOpen(next);
  };
  const [confirm, setConfirm] = useState<ReportVersion | null>(null);
  const client = useQueryClient();
  const key = ['reports', 'versions', report.id];
  const versions = useQuery({ queryKey: key, queryFn: () => listReportVersions(report.id), enabled: open });
  const labels = useCatalogLabels(open);
  const restore = useMutation({
    mutationFn: (v: ReportVersion) =>
      restoreReportVersion(report.id, v.revision, versions.data?.current_revision ?? report.revision),
    onSuccess: () => {
      setConfirm(null);
      void client.invalidateQueries({ queryKey: key });
      void client.invalidateQueries({ queryKey: ['reports', 'library'] });
    },
  });
  const name = report.definition.name || 'this report';
  const list = versions.data?.revisions ?? [];
  return (
    <>
      {!controlled && (
        <button type="button" className="btn btn-ghost" aria-label={`Versions of ${name}`} onClick={() => setOpen(true)}>
          Versions
        </button>
      )}
      <Drawer
        open={open}
        onClose={() => setOpen(false)}
        title={`Versions of ${name}`}
        description="Every save is kept. Restoring an older version saves it again as the newest one."
      >
        {versions.isLoading ? <p className="secondary">Loading versions…</p> : null}
        {versions.error ? (
          <div className="banner banner-danger" role="alert">
            Versions could not be loaded.{' '}
            <button type="button" className="btn btn-sm" onClick={() => void versions.refetch()}>
              Try again
            </button>
          </div>
        ) : null}
        {restore.isSuccess ? (
          <p className="small secondary" role="status">
            Restored. The report now uses those settings.
          </p>
        ) : null}
        {list.length ? (
          <ol className="report-versions">
            {list.map((v, i) => (
              <VersionRow
                key={v.revision}
                version={v}
                previous={list[i + 1]}
                labels={labels}
                canRestore={canRestore}
                onRestore={setConfirm}
              />
            ))}
          </ol>
        ) : null}
      </Drawer>
      <ConfirmDialog
        open={confirm !== null}
        onClose={() => {
          setConfirm(null);
          restore.reset();
        }}
        onConfirm={() => confirm && restore.mutate(confirm)}
        title={`Restore version ${confirm?.revision ?? ''}?`}
        consequence={`The report’s settings go back to version ${confirm?.revision ?? ''}. This is saved as a new version, so the current settings stay in the list.`}
        confirmLabel="Restore"
        danger={false}
        busy={restore.isPending}
      >
        {restore.error ? (
          <div className="banner banner-danger" role="alert">
            {restore.error instanceof Error ? restore.error.message : 'The version could not be restored.'}
          </div>
        ) : null}
      </ConfirmDialog>
    </>
  );
}
