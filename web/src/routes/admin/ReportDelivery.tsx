import { useEffect, useState, type FormEvent, type ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AsyncSection, Badge } from '../../components/ui';
import { ConfirmAction } from '../../components/ConfirmAction';
import {
  addWebhook,
  getDeliverySettings,
  listWebhooks,
  removeWebhook,
  saveDeliverySettings,
  sendTestEmail,
  testWebhook,
  webhookKindLabel,
  type DeliverySettings,
  type EmailStatus,
  type WebhookKind,
} from '../../lib/reportDelivery';
import '../../components/reports/delivery.css';

const SETTINGS_KEY = ['admin', 'report-delivery'];
const HOOKS_KEY = ['admin', 'report-webhooks'];

function problem(error: unknown): string {
  return error instanceof Error ? error.message : 'Something went wrong. Try again.';
}
const when = (iso: string | null) =>
  iso ? new Date(iso).toLocaleString('en-US', { dateStyle: 'medium', timeStyle: 'short' }) : '';

function EmailCard({ email }: { email: EmailStatus }): ReactNode {
  const test = useMutation({ mutationFn: sendTestEmail });
  return (
    <section className="card stack" aria-labelledby="delivery-email">
      <h2 id="delivery-email">Email</h2>
      {email.configured ? (
        <p>
          Sending through {email.host}:{email.port} from {email.from} ({email.security}
          {email.auth ? ', signed in' : ''}).
        </p>
      ) : (
        <p>
          Email is not set up. Set JANUS_SMTP_HOST, JANUS_SMTP_PORT, JANUS_SMTP_USER, JANUS_SMTP_PASSWORD and JANUS_SMTP_FROM on
          the server, then restart Janus. Port 465 uses TLS; other ports use STARTTLS when the server offers it.
        </p>
      )}
      <div className="row wrap">
        <button type="button" className="btn" disabled={test.isPending || !email.configured} onClick={() => test.mutate()}>
          Send test email
        </button>
      </div>
      {test.data ? <p role="status">Test email sent to {test.data.sent_to}.</p> : null}
      {test.error ? <p role="alert">{problem(test.error)}</p> : null}
    </section>
  );
}

function LimitsForm({ value, onSaved }: { value: DeliverySettings; onSaved: () => void }): ReactNode {
  const [draft, setDraft] = useState(value);
  useEffect(() => setDraft(value), [value]);
  const save = useMutation({ mutationFn: saveDeliverySettings, onSuccess: onSaved });
  const dirty = JSON.stringify(draft) !== JSON.stringify(value);
  const num = (
    key: Exclude<keyof DeliverySettings, 'webhook_allow_private'>,
    label: string,
    min: number,
    max: number,
    hint: string,
  ) => (
    <label className="field">
      <span className="field-label">{label}</span>
      <input
        className="input"
        type="number"
        min={min}
        max={max}
        aria-label={label}
        value={draft[key]}
        onChange={(e) => setDraft({ ...draft, [key]: Number(e.target.value) })}
      />
      <span className="field-hint">{hint}</span>
    </label>
  );
  const submit = (e: FormEvent) => {
    e.preventDefault();
    save.mutate(draft);
  };
  return (
    <form className="stack" onSubmit={submit} aria-label="Delivery limits">
      <div className="delivery-admin-fields">
        {num(
          'pause_after_failures',
          'Pause a schedule after (failed runs in a row)',
          1,
          20,
          'Its owner sees why and can resume it.',
        )}
        {num('max_attempts', 'Tries per delivery', 1, 10, 'Waits 1, 2, 4… minutes between tries, at most an hour.')}
        {num('attachment_max_mb', 'Largest email attachment (MB)', 1, 25, 'Larger files are sent as a link.')}
        {num('share_default_days', 'Shares last (days, default)', 1, 365, 'What the Share sheet suggests.')}
        {num('share_max_days', 'Longest share (days)', 1, 365, 'Nobody can share for longer.')}
      </div>
      <label className="row delivery-snapshot">
        <input
          type="checkbox"
          checked={draft.webhook_allow_private}
          onChange={(e) => setDraft({ ...draft, webhook_allow_private: e.target.checked })}
        />
        <span>
          Allow webhook destinations on private networks
          <span className="secondary small delivery-snapshot-hint">
            For chat servers inside your network. This server itself and cloud metadata addresses are never allowed.
          </span>
        </span>
      </label>
      {save.error ? <p role="alert">{problem(save.error)}</p> : null}
      {save.isSuccess && !dirty ? <p role="status">Saved.</p> : null}
      <div className="row">
        <button className="btn btn-primary" disabled={!dirty || save.isPending}>
          Save delivery limits
        </button>
      </div>
    </form>
  );
}

function WebhookRow({
  id,
  name,
  kind,
  hint,
  lastTest,
  lastError,
}: {
  id: string;
  name: string;
  kind: WebhookKind;
  hint: string;
  lastTest: string | null;
  lastError: string;
}): ReactNode {
  const client = useQueryClient();
  const refresh = () => void client.invalidateQueries({ queryKey: HOOKS_KEY });
  const test = useMutation({ mutationFn: () => testWebhook(id), onSettled: refresh });
  const remove = useMutation({ mutationFn: () => removeWebhook(id), onSuccess: refresh });
  return (
    <li>
      <span>
        <strong>{name}</strong>{' '}
        <span className="secondary small">
          · {webhookKindLabel[kind]} · {hint}
        </span>
        <br />
        {lastTest ? (
          lastError ? (
            <span className="small">
              <Badge tone="danger">Last test failed</Badge> {lastError}
            </span>
          ) : (
            <span className="small">
              <Badge tone="success">Last test worked</Badge> {when(lastTest)}
            </span>
          )
        ) : (
          <span className="secondary small">Not tested yet.</span>
        )}
        {test.error ? (
          <span role="alert" className="small">
            {' '}
            {problem(test.error)}
          </span>
        ) : null}
      </span>
      <span className="row">
        <button
          type="button"
          className="btn btn-sm"
          disabled={test.isPending}
          aria-label={`Test ${name}`}
          onClick={() => test.mutate()}
        >
          Test
        </button>
        <ConfirmAction
          label={`Remove ${name}`}
          consequence={`Remove “${name}”? Schedules that post to it will show a failed delivery until their owners pick another.`}
          busy={remove.isPending}
          onConfirm={() => remove.mutate()}
        >
          Remove
        </ConfirmAction>
      </span>
    </li>
  );
}

function WebhooksCard(): ReactNode {
  const client = useQueryClient();
  const hooks = useQuery({ queryKey: HOOKS_KEY, queryFn: listWebhooks });
  const [draft, setDraft] = useState({ name: '', kind: 'slack' as WebhookKind, url: '' });
  const add = useMutation({
    mutationFn: () => addWebhook(draft),
    onSuccess: () => {
      setDraft({ name: '', kind: draft.kind, url: '' });
      void client.invalidateQueries({ queryKey: HOOKS_KEY });
    },
  });
  return (
    <section className="card stack" aria-labelledby="delivery-webhooks">
      <h2 id="delivery-webhooks">Webhook destinations</h2>
      <p className="secondary">
        Channels that scheduled reports may post a short summary to. People pick from this list; the address is stored encrypted
        and never shown again.
      </p>
      <AsyncSection query={hooks}>
        {(list) =>
          list.length === 0 ? (
            <p className="secondary">No destinations yet.</p>
          ) : (
            <ul className="delivery-share-list delivery-admin-list">
              {list.map((h) => (
                <WebhookRow
                  key={h.id}
                  id={h.id}
                  name={h.name}
                  kind={h.kind}
                  hint={h.url_hint}
                  lastTest={h.last_test_at}
                  lastError={h.last_test_error}
                />
              ))}
            </ul>
          )
        }
      </AsyncSection>
      <form
        className="stack"
        aria-label="Add a webhook destination"
        onSubmit={(e) => {
          e.preventDefault();
          add.mutate();
        }}
      >
        <div className="delivery-admin-fields">
          <label className="field">
            <span className="field-label">Name</span>
            <input
              className="input"
              aria-label="Name"
              value={draft.name}
              placeholder="Finance channel"
              onChange={(e) => setDraft({ ...draft, name: e.target.value })}
            />
          </label>
          <label className="field">
            <span className="field-label">Kind</span>
            <select
              className="input"
              aria-label="Kind"
              value={draft.kind}
              onChange={(e) => setDraft({ ...draft, kind: e.target.value as WebhookKind })}
            >
              {(['slack', 'teams', 'json'] as WebhookKind[]).map((k) => (
                <option key={k} value={k}>
                  {webhookKindLabel[k]}
                </option>
              ))}
            </select>
          </label>
          <label className="field">
            <span className="field-label">Webhook address</span>
            <input
              className="input"
              aria-label="Webhook address"
              type="url"
              value={draft.url}
              placeholder="https://hooks.slack.com/services/…"
              onChange={(e) => setDraft({ ...draft, url: e.target.value })}
            />
          </label>
        </div>
        {add.error ? <p role="alert">{problem(add.error)}</p> : null}
        <div className="row">
          <button className="btn btn-primary" disabled={add.isPending || !draft.name.trim() || !draft.url.trim()}>
            Add destination
          </button>
        </div>
      </form>
    </section>
  );
}

/** Administration → Report delivery: email status, limits and webhook destinations. */
export function ReportDeliveryPage(): ReactNode {
  const client = useQueryClient();
  const settings = useQuery({ queryKey: SETTINGS_KEY, queryFn: getDeliverySettings });
  return (
    <div className="page report-delivery-admin">
      <header className="page-header">
        <div>
          <h1 className="page-title">Report delivery</h1>
          <p className="page-subtitle">
            How scheduled reports reach people and channels, and how long shared reports stay open.{' '}
            <Link to="/admin/report-operations">Report operations</Link>
          </p>
        </div>
      </header>
      <div className="stack">
        <AsyncSection query={settings}>
          {(s) => (
            <>
              <EmailCard email={s.email} />
              <section className="card stack" aria-labelledby="delivery-limits">
                <h2 id="delivery-limits">Limits</h2>
                <LimitsForm value={s.settings} onSaved={() => void client.invalidateQueries({ queryKey: SETTINGS_KEY })} />
              </section>
            </>
          )}
        </AsyncSection>
        <WebhooksCard />
      </div>
    </div>
  );
}
