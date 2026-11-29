import { useEffect, useState, type FormEvent, type ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AsyncSection, Badge } from '../../components/ui';
import { ConfirmAction } from '../../components/ConfirmAction';
import { formatDateTime, formatNumber } from '../../lib/format';
import {
  cancelReportRun,
  causeLabel,
  formatSeconds,
  getReportOperations,
  laneLabel,
  phaseLabel,
  reportOpsAttention,
  retryReportRunForOwner,
  saveReportRetention,
  summariesGuardNotes,
  summariesThrough,
  type ReportOpsSnapshot,
  type ReportRetention,
} from '../../lib/reportOps';
import './report-operations.css';

const OPS_KEY = ['admin', 'report-operations'];

function errorText(error: unknown): string {
  return error instanceof Error ? error.message : 'Something went wrong. Try again.';
}

function Stat({ label, value, detail }: { label: string; value: ReactNode; detail?: ReactNode }) {
  return (
    <div className="card report-ops-stat">
      <span className="secondary small">{label}</span>
      <strong className="report-ops-stat-value">{value}</strong>
      {detail ? <span className="secondary small">{detail}</span> : null}
    </div>
  );
}

function RunActions({ id, name, owner, onDone }: { id: string; name: string; owner: string; onDone: () => void }) {
  const cancel = useMutation({ mutationFn: () => cancelReportRun(id), onSuccess: onDone });
  return (
    <div className="report-ops-actions">
      <ConfirmAction
        label={`Cancel ${name} for ${owner || 'its owner'}`}
        consequence={`Cancel “${name}”? ${owner || 'The owner'} will see it as canceled and can run it again.`}
        busy={cancel.isPending}
        onConfirm={() => cancel.mutate()}
      >
        Cancel
      </ConfirmAction>
      {cancel.error ? (
        <span className="small report-ops-error" role="alert">
          {errorText(cancel.error)}
        </span>
      ) : null}
    </div>
  );
}

function RetryAction({ id, owner, onDone }: { id: string; owner: string; onDone: () => void }) {
  const retry = useMutation({ mutationFn: () => retryReportRunForOwner(id), onSuccess: onDone });
  return (
    <div className="report-ops-actions">
      <button
        type="button"
        className="btn btn-sm"
        disabled={retry.isPending || retry.isSuccess}
        aria-label={`Run again for ${owner || 'the owner'}`}
        onClick={() => retry.mutate()}
      >
        {retry.isSuccess ? 'Queued again' : 'Run again'}
      </button>
      {retry.error ? (
        <span className="small report-ops-error" role="alert">
          {errorText(retry.error)}
        </span>
      ) : null}
    </div>
  );
}

function RetentionForm({ value, onSaved }: { value: ReportRetention; onSaved: () => void }) {
  const [draft, setDraft] = useState(value);
  useEffect(() => setDraft(value), [value]);
  const save = useMutation({ mutationFn: (v: ReportRetention) => saveReportRetention(v), onSuccess: onSaved });
  const dirty = JSON.stringify(draft) !== JSON.stringify(value);
  const submit = (e: FormEvent) => {
    e.preventDefault();
    save.mutate(draft);
  };
  const num = (key: 'result_days' | 'run_days') => (e: { target: { value: string } }) =>
    setDraft({ ...draft, [key]: Number(e.target.value) });
  return (
    <form className="stack report-ops-retention" onSubmit={submit} aria-label="Report retention">
      <div className="report-ops-fields">
        <label className="field">
          <span className="field-label">Keep results for (days)</span>
          <input
            className="input"
            type="number"
            min={1}
            max={3650}
            aria-label="Keep results for (days)"
            value={draft.result_days}
            onChange={num('result_days')}
          />
          <span className="field-hint">After this, the result is cleared. The run keeps its status and any failure reason.</span>
        </label>
        <label className="field">
          <span className="field-label">Keep run history for (days)</span>
          <input
            className="input"
            type="number"
            min={1}
            max={3650}
            aria-label="Keep run history for (days)"
            value={draft.run_days}
            onChange={num('run_days')}
          />
          <span className="field-hint">
            After this, the run disappears from the history. Must be at least as long as results.
          </span>
        </label>
        <label className="field">
          <span className="field-label">When a person is deleted, their saved reports</span>
          <select
            className="select"
            aria-label="When a person is deleted, their saved reports"
            value={draft.deleted_user_reports}
            onChange={(e) =>
              setDraft({ ...draft, deleted_user_reports: e.target.value as ReportRetention['deleted_user_reports'] })
            }
          >
            <option value="transfer">Move to an administrator (schedules paused)</option>
            <option value="delete">Are deleted</option>
          </select>
          <span className="field-hint">This happens when the person’s content is removed, after the delete hold.</span>
        </label>
      </div>
      <label className="row report-ops-check">
        <input
          type="checkbox"
          checked={draft.audit_all_views}
          onChange={(e) => setDraft({ ...draft, audit_all_views: e.target.checked })}
        />
        <span>Record every report view in the audit log (views of other people’s reports are always recorded)</span>
      </label>
      {save.error ? (
        <div className="banner banner-danger" role="alert">
          {errorText(save.error)}
        </div>
      ) : null}
      {save.isSuccess && !dirty ? (
        <p className="small secondary" role="status">
          Saved.
        </p>
      ) : null}
      <div className="row">
        <button type="submit" className="btn btn-primary" disabled={!dirty || save.isPending}>
          {save.isPending ? 'Saving…' : 'Save retention'}
        </button>
        {dirty ? (
          <button type="button" className="btn btn-ghost" onClick={() => setDraft(value)}>
            Discard changes
          </button>
        ) : null}
      </div>
    </form>
  );
}

function Summaries({ s }: { s: ReportOpsSnapshot['summaries'] }) {
  if (!s.initialized) {
    return (
      <p className="secondary">
        Hourly summaries have not started yet. Reports read the request log directly until they do, which is slower for long
        periods.
      </p>
    );
  }
  const pct = s.hours_total > 0 ? Math.round((s.hours_done * 100) / s.hours_total) : 100;
  return (
    <dl className="report-ops-kv">
      <dt>Complete through</dt>
      <dd>{s.complete_to ? formatDateTime(s.complete_to) : '—'}</dd>
      <dt>Status</dt>
      <dd>
        {s.stale ? (
          <>
            {formatSeconds(s.lag_seconds)} behind <Badge tone="warning">Behind</Badge>
          </>
        ) : (
          <>
            Newer minutes are read live <Badge tone="success">Up to date</Badge>
          </>
        )}
      </dd>
      <dt>History filled</dt>
      <dd>
        {s.backfill_done
          ? 'All history is summarized.'
          : `${formatNumber(s.hours_done)} of ${formatNumber(s.hours_total)} hours (${pct}%). Older periods read raw data until this finishes.`}
      </dd>
    </dl>
  );
}

export function ReportOperationsPage(): ReactNode {
  const client = useQueryClient();
  const ops = useQuery({ queryKey: OPS_KEY, queryFn: getReportOperations, refetchInterval: 10_000 });
  const refresh = () => void client.invalidateQueries({ queryKey: OPS_KEY });
  return (
    <div className="page report-ops">
      <header className="page-header">
        <div>
          <h1 className="page-title">Report operations</h1>
          <p className="page-subtitle">
            Waiting and running reports, failures in the last day, and how fresh the hourly summaries are. Refreshes every 10
            seconds.
          </p>
          <p className="page-subtitle">
            <Link to="/admin/report-delivery">Delivery settings</Link>: email, webhook destinations and sharing limits.
          </p>
        </div>
      </header>
      <AsyncSection query={ops}>
        {(s) => {
          const attention = reportOpsAttention(s);
          return (
            <div className="stack">
              {attention.length ? (
                <div className="banner banner-warning" role="status">
                  <div>
                    <strong>Worth a look</strong>
                    <ul className="report-ops-reasons">
                      {attention.map((a) => (
                        <li key={a}>{a}</li>
                      ))}
                    </ul>
                  </div>
                </div>
              ) : (
                <div className="banner report-ops-ok" role="status">
                  All report work is moving normally.
                </div>
              )}
              <div className="report-ops-stats">
                <Stat
                  label="Report slots in use"
                  value={`${s.slots.running} of ${s.slots.max}`}
                  detail={
                    s.slots.schedule_slots > 0
                      ? `${s.slots.schedule_slots} kept for scheduled reports first`
                      : 'Set with JANUS_REPORT_MAX_CONCURRENT'
                  }
                />
                <Stat
                  label="Waiting"
                  value={formatNumber((s.queue_by_lane.interactive ?? 0) + (s.queue_by_lane.schedule ?? 0))}
                  detail={`${s.queue_by_lane.interactive ?? 0} on demand · ${s.queue_by_lane.schedule ?? 0} scheduled`}
                />
                <Stat label="Failed (24 h)" value={formatNumber(s.failures_total)} />
                {/* Summaries cover whole finished hours; being an hour or so behind is normal. */}
                <Stat
                  label={s.summaries.initialized ? 'Summarized through' : 'Hourly summaries'}
                  value={s.summaries.initialized ? summariesThrough(s.summaries.complete_to) : 'Not started'}
                  detail={
                    !s.summaries.initialized ? undefined : s.summaries.stale ? (
                      <Badge tone="warning">{formatSeconds(s.summaries.lag_seconds)} behind</Badge>
                    ) : (
                      'Newer minutes are read live'
                    )
                  }
                />
              </div>
              {summariesGuardNotes(s.summaries).map((note) => (
                <p key={note} className="secondary small report-ops-guard-note">
                  {note}
                </p>
              ))}

              <section className="card stack" aria-labelledby="ops-running">
                <h2 id="ops-running">Running</h2>
                {!s.running.length ? (
                  <p className="secondary">Nothing is running.</p>
                ) : (
                  <div className="table-wrap">
                    <table className="data">
                      <thead>
                        <tr>
                          <th>Report</th>
                          <th>Step</th>
                          <th>Progress</th>
                          <th>Worker</th>
                          <th>Last update</th>
                          <th aria-label="Actions" />
                        </tr>
                      </thead>
                      <tbody>
                        {s.running.map((r) => (
                          <tr key={r.run_id} className={r.stale ? 'report-ops-stale' : undefined}>
                            <td>
                              <div className="report-ops-name">{r.report_name || 'Untitled report'}</div>
                              <div className="secondary small">
                                {r.owner_name || 'Unknown person'} · {laneLabel(r.lane)} · running{' '}
                                {formatSeconds(r.running_seconds)}
                                {r.attempts > 1 ? ` · try ${r.attempts}` : ''}
                              </div>
                            </td>
                            <td>{phaseLabel(r.phase)}</td>
                            <td>
                              {r.progress.percent}%
                              {r.progress.chunks_total > 1 ? (
                                <div className="secondary small">
                                  part {r.progress.chunks_done} of {r.progress.chunks_total}
                                </div>
                              ) : null}
                            </td>
                            <td className="mono small report-ops-worker">{r.worker || '—'}</td>
                            <td>
                              {r.stale ? <Badge tone="warning">No recent update</Badge> : null}
                              <div className={r.stale ? 'small' : undefined}>
                                Last update {formatSeconds(r.heartbeat_age_seconds)} ago
                              </div>
                              {r.blocker ? <div className="small report-ops-blocker">{r.blocker}</div> : null}
                            </td>
                            <td>
                              <RunActions
                                id={r.run_id}
                                name={r.report_name || 'this report'}
                                owner={r.owner_name}
                                onDone={refresh}
                              />
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                )}
              </section>

              <section className="card stack" aria-labelledby="ops-queue">
                <h2 id="ops-queue">Waiting</h2>
                {s.queue_blocker ? <p className="small secondary">{s.queue_blocker}</p> : null}
                {!s.queue.length ? (
                  <p className="secondary">No reports are waiting.</p>
                ) : (
                  <div className="table-wrap">
                    <table className="data">
                      <thead>
                        <tr>
                          <th>Place</th>
                          <th>Report</th>
                          <th>Type</th>
                          <th>Waiting</th>
                          <th aria-label="Actions" />
                        </tr>
                      </thead>
                      <tbody>
                        {s.queue.map((q) => (
                          <tr key={q.run_id}>
                            <td>{q.resuming ? 'Next' : (q.position ?? '—')}</td>
                            <td>
                              <div className="report-ops-name">{q.report_name || 'Untitled report'}</div>
                              <div className="secondary small">
                                {q.owner_name || 'Unknown person'}
                                {q.resuming ? ' · continues from its last finished part' : ''}
                              </div>
                            </td>
                            <td>{laneLabel(q.lane)}</td>
                            <td>{formatSeconds(q.waiting_seconds)}</td>
                            <td>
                              <RunActions
                                id={q.run_id}
                                name={q.report_name || 'this report'}
                                owner={q.owner_name}
                                onDone={refresh}
                              />
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                )}
              </section>

              <section className="card stack" aria-labelledby="ops-failures">
                <h2 id="ops-failures">Failures in the last 24 hours</h2>
                {!s.failures.length ? (
                  <p className="secondary">No reports failed in the last 24 hours.</p>
                ) : (
                  <div className="table-wrap">
                    <table className="data">
                      <thead>
                        <tr>
                          <th>Reason</th>
                          <th>Count</th>
                          <th>Latest</th>
                          <th aria-label="Actions" />
                        </tr>
                      </thead>
                      <tbody>
                        {s.failures.map((f) => (
                          <tr key={f.cause}>
                            <td>{causeLabel(f.cause)}</td>
                            <td>{formatNumber(f.count)}</td>
                            <td>
                              <div className="small">{f.latest_message || 'No message was recorded.'}</div>
                              <div className="secondary small">
                                {f.latest_owner_name || 'Unknown person'} · {formatDateTime(f.latest_at)}
                              </div>
                            </td>
                            <td>
                              <div className="report-ops-actions">
                                <Link className="btn btn-sm btn-ghost" to={`/reports?run=${encodeURIComponent(f.latest_run_id)}`}>
                                  View
                                </Link>
                                {f.latest_retryable ? (
                                  <RetryAction id={f.latest_run_id} owner={f.latest_owner_name} onDone={refresh} />
                                ) : (
                                  <span className="small secondary">Running it again would fail the same way.</span>
                                )}
                              </div>
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                )}
              </section>

              <section className="card stack" aria-labelledby="ops-summaries">
                <h2 id="ops-summaries">Hourly summaries</h2>
                <p className="secondary small">
                  Reports read whole hours from these summaries and only the most recent minutes from the request log.
                </p>
                <Summaries s={s.summaries} />
              </section>

              <section className="card stack" aria-labelledby="ops-retention">
                <h2 id="ops-retention">Retention</h2>
                <RetentionForm value={s.retention} onSaved={refresh} />
              </section>
            </div>
          );
        }}
      </AsyncSection>
    </div>
  );
}
