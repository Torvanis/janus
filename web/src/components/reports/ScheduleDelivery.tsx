import { useCallback, useMemo, useRef, useState, type ReactNode } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { LookupInput, type LookupOption } from '../LookupInput';
import { Badge } from '../ui';
import {
  channelLabel,
  deliveryStatusLabel,
  deliveryStatusTone,
  formatWithArticle,
  getScheduleHistory,
  resendDelivery,
  resumeSchedule,
  runDeliveryLabel,
  searchRecipients,
  type DeliveryOptions,
  type EmailFormat,
  type RecipientType,
  type ReportRecipient,
  type ReportScheduleDelivery,
} from '../../lib/reportDelivery';
import './delivery.css';

function problem(error: unknown): string {
  return error instanceof Error ? error.message : 'Something went wrong. Try again.';
}

const when = (iso: string | null | undefined) =>
  iso ? new Date(iso).toLocaleString('en-US', { dateStyle: 'medium', timeStyle: 'short' }) : '';

const typeLabel: Record<RecipientType, string> = { user: 'People', team: 'Teams', group: 'Groups' };
const typeSingular: Record<RecipientType, string> = { user: 'Person', team: 'Team', group: 'Group' };

/**
 * Recipients and channels of a schedule: people, teams and groups (members
 * are read when the report is sent, and each person's access is checked
 * then), in the app, by email (a link or a file) and approved webhooks.
 */
export function DeliveryFields({
  value,
  onChange,
  options,
  disabled,
}: {
  value: ReportScheduleDelivery;
  onChange: (next: ReportScheduleDelivery) => void;
  options: DeliveryOptions;
  disabled?: boolean;
}): ReactNode {
  const [kind, setKind] = useState<RecipientType>('user');
  const [labels, setLabels] = useState<Record<string, string>>({});
  const ids = value.recipients.filter((r) => r.type === kind).map((r) => r.id);
  // Names from the latest searches, so a pick carries its name at once.
  const seen = useRef<Record<string, string>>({});
  const search = useCallback(
    async (q: string): Promise<LookupOption[]> =>
      (await searchRecipients(kind, q)).map((c) => {
        seen.current[c.id] = c.name;
        return { id: c.id, label: c.name, detail: c.detail };
      }),
    [kind],
  );
  const pickIDs = (next: string[]) => {
    const others = value.recipients.filter((r) => r.type !== kind);
    const mine: ReportRecipient[] = next.map((id) => ({
      type: kind,
      id,
      name: labels[id] ?? seen.current[id] ?? value.recipients.find((r) => r.id === id)?.name,
    }));
    onChange({ ...value, recipients: [...others, ...mine] });
  };
  const onLabels = useCallback((l: Record<string, string>) => setLabels((prev) => ({ ...prev, ...l })), []);
  const resolve = useCallback(
    async (want: string[]) => want.map((id) => ({ id, label: value.recipients.find((r) => r.id === id)?.name ?? id })),
    [value.recipients],
  );
  const hasPeople = value.recipients.length > 0;
  return (
    <fieldset className="delivery-fields" disabled={disabled}>
      <legend>Who gets it</legend>
      <p className="secondary small">
        Each person is checked when the report is sent. Anyone who can no longer see all of its data gets a short notice instead
        of the report.
      </p>
      <div className="delivery-kind" role="group" aria-label="Recipient type">
        {(['user', 'team', 'group'] as RecipientType[]).map((k) => (
          <button
            key={k}
            type="button"
            className={`btn btn-sm ${kind === k ? 'btn-primary' : 'btn-ghost'}`}
            aria-pressed={kind === k}
            onClick={() => setKind(k)}
          >
            {typeLabel[k]}
          </button>
        ))}
      </div>
      <LookupInput
        key={kind}
        label={`Add ${typeLabel[kind].toLowerCase()}`}
        value={ids}
        onChange={pickIDs}
        search={search}
        resolve={resolve}
        onLabels={onLabels}
        placeholder={`Type a name to add ${typeLabel[kind].toLowerCase()}`}
      />
      {hasPeople && (
        <ul className="delivery-recipients" aria-label="Chosen recipients">
          {value.recipients.map((r) => (
            <li key={`${r.type}:${r.id}`}>
              <span className="secondary small">{typeSingular[r.type]}</span> {r.name || labels[r.id] || 'Unnamed'}
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                aria-label={`Remove ${r.name || labels[r.id] || 'recipient'}`}
                onClick={() => onChange({ ...value, recipients: value.recipients.filter((x) => x !== r) })}
              >
                Remove
              </button>
            </li>
          ))}
        </ul>
      )}
      <div className="delivery-channels">
        <label className="row">
          <input type="checkbox" checked={value.in_app} onChange={(e) => onChange({ ...value, in_app: e.target.checked })} />
          Tell them in the app
        </label>
        <label className="row">
          <input
            type="checkbox"
            checked={value.email}
            disabled={!options.email_enabled && !value.email}
            onChange={(e) => onChange({ ...value, email: e.target.checked })}
          />
          Send an email
        </label>
        {!options.email_enabled && (
          <p className="secondary small">Email is not set up on this server. An administrator can set it up.</p>
        )}
        {value.email && (
          <label className="field">
            <span className="field-label">Email contents</span>
            <select
              className="input"
              aria-label="Email contents"
              value={value.email_format}
              onChange={(e) => onChange({ ...value, email_format: e.target.value as EmailFormat })}
            >
              {options.email_formats.map((f) => (
                <option key={f} value={f}>
                  {f === 'link' ? 'A link to the report' : `A link and ${formatWithArticle(f)}`}
                </option>
              ))}
            </select>
            <span className="field-hint">Files larger than {options.attachment_max_mb} MB are sent as a link instead.</span>
          </label>
        )}
        {(value.in_app || value.email) && !hasPeople && (
          <p className="secondary small" role="note">
            Add at least one person, team or group to tell.
          </p>
        )}
      </div>
      <div className="delivery-webhooks">
        <span className="field-label">Post a summary to</span>
        {options.webhooks.length === 0 ? (
          <p className="secondary small">No webhook destinations yet. An administrator can add Slack or Teams channels.</p>
        ) : (
          options.webhooks.map((h) => (
            <label key={h.id} className="row">
              <input
                type="checkbox"
                checked={value.webhooks.includes(h.id)}
                onChange={(e) =>
                  onChange({
                    ...value,
                    webhooks: e.target.checked ? [...value.webhooks, h.id] : value.webhooks.filter((x) => x !== h.id),
                  })
                }
              />
              {h.name}
            </label>
          ))
        )}
      </div>
    </fieldset>
  );
}

/** Pause reason with Resume, and the delivery history of a schedule. */
export function ScheduleDeliveryPanel({
  scheduleID,
  name,
  pausedReason,
  paused,
  onOpenRun,
}: {
  scheduleID: string;
  name: string;
  paused: boolean;
  pausedReason?: string;
  onOpenRun?: (id: string) => void;
}): ReactNode {
  const client = useQueryClient();
  const [open, setOpen] = useState(false);
  const history = useQuery({
    queryKey: ['reports', 'schedule-history', scheduleID],
    queryFn: () => getScheduleHistory(scheduleID),
    enabled: open,
  });
  const refresh = () => {
    void client.invalidateQueries({ queryKey: ['reports', 'schedules'] });
    void client.invalidateQueries({ queryKey: ['reports', 'schedule-history', scheduleID] });
  };
  const resume = useMutation({ mutationFn: () => resumeSchedule(scheduleID), onSuccess: refresh });
  const resend = useMutation({ mutationFn: (id: string) => resendDelivery(id), onSuccess: refresh });
  const runs = useMemo(() => history.data?.runs ?? [], [history.data]);
  return (
    <div className="delivery-panel">
      {paused && (
        <div className="banner banner-warning delivery-paused" role="status">
          <p>{pausedReason || 'This schedule paused itself after repeated failures.'}</p>
          <button
            type="button"
            className="btn btn-sm"
            disabled={resume.isPending}
            aria-label={`Resume ${name}`}
            onClick={() => resume.mutate()}
          >
            Resume
          </button>
          {resume.error ? (
            <p role="alert" className="small">
              {problem(resume.error)}
            </p>
          ) : null}
        </div>
      )}
      <button
        type="button"
        className="btn btn-ghost btn-sm"
        aria-expanded={open}
        aria-label={`${open ? 'Hide' : 'Show'} delivery history of ${name}`}
        onClick={() => setOpen(!open)}
      >
        {open ? 'Hide delivery history' : 'Delivery history'}
      </button>
      {open && (
        <div className="delivery-history" aria-label={`Delivery history of ${name}`}>
          {history.isLoading && <p className="secondary small">Loading…</p>}
          {history.error ? (
            <p role="alert" className="small">
              {problem(history.error)}{' '}
              <button type="button" className="btn btn-sm" onClick={() => void history.refetch()}>
                Try again
              </button>
            </p>
          ) : null}
          {history.data && (
            <p className="secondary small">
              {history.data.next_run_at ? `Next run ${when(history.data.next_run_at)}` : 'No run is planned until you resume it.'}
            </p>
          )}
          {history.data && runs.length === 0 && <p className="secondary small">No runs yet.</p>}
          {runs.map((run) => (
            <section key={run.run_id} className="delivery-run">
              <header className="delivery-run-head">
                <strong>{when(run.created_at)}</strong>
                <span className="secondary small">
                  {run.status === 'complete' ? runDeliveryLabel[run.delivery_status] : run.error || 'The report did not finish.'}
                </span>
                {onOpenRun && run.status === 'complete' && (
                  <button type="button" className="btn btn-ghost btn-sm" onClick={() => onOpenRun(run.run_id)}>
                    Open report
                  </button>
                )}
              </header>
              {run.deliveries.length > 0 && (
                <ul className="delivery-rows">
                  {run.deliveries.map((d) => (
                    <li key={d.id} className="delivery-row">
                      <span className="delivery-row-who">
                        {channelLabel[d.channel]} · {d.recipient_label}
                      </span>
                      <Badge tone={deliveryStatusTone(d.status)}>{deliveryStatusLabel(d)}</Badge>
                      {(d.error || d.detail) && (
                        <span className="secondary small delivery-row-note">
                          {d.status === 'pending' && d.next_attempt_at && d.attempts > 0
                            ? `${d.error} Next try ${when(d.next_attempt_at)}.`
                            : d.error || d.detail}
                        </span>
                      )}
                      {d.status === 'failed' && (
                        <button
                          type="button"
                          className="btn btn-sm"
                          disabled={resend.isPending}
                          aria-label={`Send again to ${d.recipient_label}`}
                          onClick={() => resend.mutate(d.id)}
                        >
                          Send again
                        </button>
                      )}
                    </li>
                  ))}
                </ul>
              )}
            </section>
          ))}
          {resend.error ? (
            <p role="alert" className="small">
              {problem(resend.error)}
            </p>
          ) : null}
        </div>
      )}
    </div>
  );
}
