/**
 * Pieces shared by Administration → AI subscription tools and the person's
 * "Connect a subscription tool" page: the certificate facts, the per-OS
 * certificate install script, and the table of recent proxied calls.
 */
import type { ReactNode } from 'react';
import { Badge, CodeBlock } from './ui';
import { t } from '../lib/i18n';
import { CopyIconButton } from './IconButton';
import { STOPPED_STATUS, formatDate, formatDateTime, formatNumber } from '../lib/format';
import type { InspectProxyCA, InspectProxyEvent, ToolHookEvent } from '../lib/types';
import {
  OS_OPTIONS,
  certInstallScript,
  clientAppLabel,
  countOf,
  decisionLabel,
  decisionTone,
  downloadText,
  hookStepLabel,
  hookToolLabel,
  providerLabel,
  reasonLabel,
  scriptFileName,
  type DeviceOS,
  type InstallScope,
} from '../lib/subscriptionTools';
import './subscription-tools.css';

/** Guess the visitor's OS so the right commands show first. */
export function guessOS(): DeviceOS {
  const ua = typeof navigator === 'undefined' ? '' : navigator.userAgent;
  if (/Windows/i.test(ua)) return 'windows';
  if (/Mac/i.test(ua)) return 'macos';
  return 'linux';
}

/** A small choice of options shown as segmented buttons. */
export function Choice<T extends string>({
  label,
  value,
  options,
  onChange,
}: {
  label: string;
  value: T;
  options: { id: T; label: string }[];
  onChange: (next: T) => void;
}): ReactNode {
  return (
    <div className="segmented" role="group" aria-label={label}>
      {options.map((o) => (
        <button key={o.id} type="button" aria-pressed={value === o.id} onClick={() => onChange(o.id)}>
          {o.label}
        </button>
      ))}
    </div>
  );
}

export function expiryBadge(ca: InspectProxyCA, warnDays = 30): ReactNode {
  if (ca.days_left < 0) return <Badge tone="danger">Expired</Badge>;
  if (ca.days_left < warnDays) return <Badge tone="warning">{`Expires in ${countOf(ca.days_left, 'day', 'days')}`}</Badge>;
  return null;
}

/** Subject, expiry and fingerprint of the certificate to install, with a download link. */
export function CertificateFacts({ ca, warnDays }: { ca: InspectProxyCA; warnDays?: number }): ReactNode {
  return (
    <dl className="facts" aria-label="Certificate">
      <dt>Certificate</dt>
      <dd>
        {ca.subject} {ca.kind === 'intermediate' ? <Badge tone="warning">Intermediate</Badge> : null}
      </dd>
      <dt>Expires</dt>
      <dd>
        {formatDate(ca.not_after)} {expiryBadge(ca, warnDays)}
      </dd>
      <dt>SHA-256 fingerprint</dt>
      <dd>
        <span className="row" style={{ alignItems: 'flex-start' }}>
          <span className="fingerprint">{ca.sha256}</span>
          <CopyIconButton value={ca.sha256} label="Copy fingerprint" copiedLabel="Fingerprint copied" />
        </span>
      </dd>
      <dt>Download</dt>
      <dd>
        <a className="btn btn-sm" href={ca.download_url} download="janus-proxy-ca.pem">
          Download certificate
        </a>
      </dd>
    </dl>
  );
}

/** OS tabs with a script that installs the certificate, shown and downloadable. */
export function CertInstallScripts({
  ca,
  scope,
  os,
  onOSChange,
}: {
  ca: InspectProxyCA;
  scope: InstallScope;
  os: DeviceOS;
  onOSChange: (os: DeviceOS) => void;
}): ReactNode {
  const script = certInstallScript(os, scope, { url: ca.download_url, sha256: ca.sha256 });
  const file = scriptFileName(os, scope);
  const how =
    os === 'windows'
      ? scope === 'system'
        ? 'Run it in PowerShell as Administrator, or deploy it with Intune or Group Policy.'
        : 'Run it in PowerShell. Windows asks you to confirm the new certificate.'
      : scope === 'system'
        ? `Run it with sudo (sh ${file}), or deploy it with your device management tool.`
        : `Run it in a terminal (sh ${file}).${os === 'macos' ? ' macOS asks for your password.' : ''}`;
  return (
    <div className="stack">
      <Choice label="Operating system" value={os} options={OS_OPTIONS} onChange={onOSChange} />
      <p className="small muted" style={{ margin: 0 }}>
        The script downloads the certificate, refuses it unless the fingerprint matches, and adds it to the trusted certificates.{' '}
        {how}
      </p>
      <CodeBlock code={script} language={os === 'windows' ? 'PowerShell' : 'Shell'} />
      <div>
        <button type="button" className="btn btn-sm" onClick={() => downloadText(file, script)}>
          Download {file}
        </button>
      </div>
    </div>
  );
}

/** Token counts of one call, or "Not reported" when the provider sent none. */
export function eventTokens(e: Pick<InspectProxyEvent, 'usage_reported' | 'tokens_in' | 'tokens_out'>): string {
  if (!e.usage_reported) return 'Not reported';
  return `${formatNumber(e.tokens_in)} in · ${formatNumber(e.tokens_out)} out`;
}

export function personLabel(e: Pick<InspectProxyEvent, 'user_name' | 'user_email' | 'service_token_name' | 'user_id'>): string {
  if (e.user_name || e.user_email) return e.user_name || e.user_email;
  if (e.service_token_name) return `Service token ${e.service_token_name}`;
  return e.user_id ? 'Removed person' : 'Unknown';
}

/** Recent calls through the proxy. withPerson adds the Person column (admin view). */
export function ProxyEventsTable({ events, withPerson }: { events: InspectProxyEvent[]; withPerson?: boolean }): ReactNode {
  return (
    <div className="table-wrap">
      <table className="data">
        <thead>
          <tr>
            <th scope="col">Time</th>
            {withPerson ? <th scope="col">Person</th> : null}
            <th scope="col">Tool</th>
            <th scope="col">Provider</th>
            <th scope="col">Model</th>
            <th scope="col">Decision</th>
            <th scope="col">Reason</th>
            <th scope="col" className="num">
              Status
            </th>
            <th scope="col" className="num">
              Tokens
            </th>
          </tr>
        </thead>
        <tbody>
          {events.map((e) => (
            <tr key={e.id}>
              <td className="small" style={{ whiteSpace: 'nowrap' }}>
                {formatDateTime(e.created_at)}
              </td>
              {withPerson ? (
                <td>
                  <div>{personLabel(e)}</div>
                  {e.user_name && e.user_email ? <div className="small muted">{e.user_email}</div> : null}
                </td>
              ) : null}
              <td>{clientAppLabel(e.client_app)}</td>
              <td>{providerLabel(e.provider)}</td>
              <td className="mono small">{e.requested_model || <span className="muted">Not reported</span>}</td>
              <td>
                <Badge tone={decisionTone(e.decision ?? '')}>{decisionLabel(e.decision ?? '')}</Badge>
              </td>
              <td className="small">{reasonLabel(e.policy_reason ?? '')}</td>
              <td className="num small">
                {e.http_status === STOPPED_STATUS ? (
                  <span title={t('requests.stoppedHint')}>{t('requests.stopped')}</span>
                ) : (
                  e.http_status || '—'
                )}
              </td>
              <td className="num small" style={{ whiteSpace: 'nowrap' }}>
                {e.usage_reported ? eventTokens(e) : <span className="muted">Not reported</span>}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

/** Built-in checks (prompt and tool hooks) a tool asked Janus for. */
export function HookEventsTable({ events, withPerson }: { events: ToolHookEvent[]; withPerson?: boolean }): ReactNode {
  return (
    <div className="table-wrap">
      <table className="data">
        <thead>
          <tr>
            <th scope="col">Time</th>
            {withPerson ? <th scope="col">Person</th> : null}
            <th scope="col">Tool</th>
            <th scope="col">Step</th>
            <th scope="col">Decision</th>
            <th scope="col">Reason</th>
            <th scope="col" className="num">
              Time taken
            </th>
          </tr>
        </thead>
        <tbody>
          {events.map((e) => (
            <tr key={e.id}>
              <td className="small" style={{ whiteSpace: 'nowrap' }}>
                {formatDateTime(e.created_at)}
              </td>
              {withPerson ? (
                <td>
                  <div>{personLabel(e)}</div>
                  {e.user_name && e.user_email ? <div className="small muted">{e.user_email}</div> : null}
                </td>
              ) : null}
              <td>{hookToolLabel(e.tool)}</td>
              <td className="small">{hookStepLabel(e.event, e.tool_name)}</td>
              <td>
                <Badge tone={decisionTone(e.decision)}>{decisionLabel(e.decision)}</Badge>
              </td>
              <td className="small">{reasonLabel(e.policy_reason ?? '')}</td>
              <td className="num small">{`${formatNumber(e.latency_ms)} ms`}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
