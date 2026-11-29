/**
 * Safety & Security → AI subscription tools. Claude Code, Codex, Gemini CLI
 * and similar tools that people sign in to with their own vendor plan,
 * sent through the Janus inspecting proxy:
 *
 * - Overview: how the proxy is set up (read-only: it comes from the server
 *   environment), the certificate people install, and 30 days of activity.
 * - Activity: every recorded call, filtered by person, provider, decision.
 * - Device setup: files IT deploys (certificate install scripts, Claude
 *   Code managed settings, per-person tool variables, and the built-in
 *   checks: Claude Code and Codex hooks that ask Janus before each prompt
 *   and tool step).
 *
 * Calls are paid by each person's vendor plan, so there is no cost here,
 * only tokens; a call whose provider reported no usage reads "Not reported".
 */
import { useState, type ReactNode } from 'react';
import { Link, useLocation, useParams } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import { api, qs } from '../../lib/api';
import { AsyncSection, Badge, CodeBlock, Field, Pagination } from '../../components/ui';
import { CopyIconButton } from '../../components/IconButton';
import { RetainedPanel, RouteTopNav } from '../../components/RouteTopNav';
import {
  CertificateFacts,
  CertInstallScripts,
  Choice,
  HookEventsTable,
  ProxyEventsTable,
  guessOS,
} from '../../components/SubscriptionToolsParts';
import { formatNumber, formatRelative } from '../../lib/format';
import { BuiltInChecksSetup, useToolHooksStatus } from './SubscriptionToolsChecks';
import { useUrlState, useUrlStateBatch } from '../../lib/hooks';
import {
  KEY_PLACEHOLDER,
  MANAGED_SETTINGS_PATH,
  OS_OPTIONS,
  TOOL_OPTIONS,
  UUID_PATTERN,
  certPaths,
  clientAppLabel,
  countOf,
  downloadText,
  HOOK_TOOLS,
  hookToolLabel,
  managedSettingsJson,
  providerLabel,
  proxyUrl,
  reasonLabel,
  toolEnvLines,
  janusHost,
  type DeviceOS,
  type ToolId,
} from '../../lib/subscriptionTools';
import type {
  ToolHookEventsPage,
  InspectProxyEventsPage,
  InspectProxyGroup,
  InspectProxyStatus,
  InspectProxySummary,
  InspectProxyTally,
} from '../../lib/types';
import { NotFoundPage } from '../Errors';

export const SUBSCRIPTION_TOOLS_PATH = '/admin/subscription-tools';
const DOCS_GUIDE = '/docs/admin/subscription-tools';
const PAGE_SIZE = 50;

export const subscriptionToolsTabs = [
  { id: 'overview', label: 'Overview' },
  { id: 'activity', label: 'Activity' },
  { id: 'setup', label: 'Device setup' },
] as const;

function useStatus() {
  return useQuery({
    queryKey: ['admin', 'inspect-proxy', 'status'],
    queryFn: () => api.get<InspectProxyStatus>('/api/v1/admin/inspect-proxy/status'),
  });
}

function useSummary() {
  return useQuery({
    queryKey: ['admin', 'inspect-proxy', 'summary'],
    queryFn: () => api.get<{ enabled: boolean; summary: InspectProxySummary }>('/api/v1/admin/inspect-proxy/summary'),
  });
}

export function SubscriptionToolsPage(): ReactNode {
  const { tab = 'overview' } = useParams();
  const location = useLocation();
  const status = useStatus();
  if (!subscriptionToolsTabs.some((item) => item.id === tab)) return <NotFoundPage />;
  return (
    <div className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">AI subscription tools</h1>
          <p className="page-subtitle">
            Claude Code, Codex, Gemini CLI and similar tools that people sign in to with their own Claude, ChatGPT or Google plan.
            Through the Janus proxy, and through the checks built into Claude Code and Codex, their requests are checked against
            your policies, recorded, and blocked when a rule says so. The person’s plan pays for them.
          </p>
        </div>
      </header>
      <RouteTopNav
        label="AI subscription tools"
        active={tab}
        items={subscriptionToolsTabs.map((item) => ({
          ...item,
          to: { pathname: `${SUBSCRIPTION_TOOLS_PATH}${item.id === 'overview' ? '' : `/${item.id}`}`, search: location.search },
        }))}
      />
      <RetainedPanel active={tab === 'overview'}>
        <Overview status={status} />
      </RetainedPanel>
      <RetainedPanel active={tab === 'activity'}>
        <Activity />
      </RetainedPanel>
      <RetainedPanel active={tab === 'setup'}>
        <div className="stack" style={{ gap: 'var(--janus-space-4)' }}>
          <AsyncSection query={status}>{(s) => (s.enabled ? <DeviceSetup status={s} /> : <ProxyOff />)}</AsyncSection>
          <BuiltInChecksSetup />
        </div>
      </RetainedPanel>
    </div>
  );
}

/* --- Overview ------------------------------------------------------------ */

function ProxyOff(): ReactNode {
  return (
    <section className="card stack">
      <div className="row wrap">
        <Badge tone="neutral" dot>
          Off
        </Badge>
        <strong>The inspecting proxy is off</strong>
      </div>
      <p className="small" style={{ margin: 0 }}>
        To turn it on, set JANUS_INSPECT_PROXY_ADDR (for example :3128) and the certificate files (JANUS_INSPECT_PROXY_CA_CERT,
        JANUS_INSPECT_PROXY_CA_KEY and, for most tools, JANUS_INSPECT_PROXY_CA_ROOT) in the server environment, then restart
        Janus. <Link to={DOCS_GUIDE}>Read the setup guide</Link>.
      </p>
    </section>
  );
}

/** Reasons an administrator should act, in plain words. Empty = all well. */
export function statusProblems(s: InspectProxyStatus): string[] {
  const out: string[] = [];
  if (s.ca_error) out.push(`The certificate could not be read: ${s.ca_error}`);
  const ca = s.ca;
  if (ca) {
    for (const w of ca.warnings ?? []) out.push(w);
    const warnDays = s.expiry_warning_days ?? 30;
    if (ca.days_left < 0) out.push('The certificate has expired. Tools refuse the proxy until a new one is installed.');
    else if (ca.days_left < warnDays)
      out.push(`The certificate expires in ${countOf(ca.days_left, 'day', 'days')}. Plan its replacement now.`);
  }
  return out;
}

function StatusCard({ s }: { s: InspectProxyStatus }): ReactNode {
  const problems = statusProblems(s);
  return (
    <section className="card stack" aria-labelledby="st-status-title">
      <div className="row-between">
        <h2 id="st-status-title" style={{ margin: 0 }}>
          Proxy
        </h2>
        {problems.length === 0 ? (
          <Badge tone="success" dot>
            On
          </Badge>
        ) : (
          <Badge tone="warning" dot>
            On, needs attention
          </Badge>
        )}
      </div>
      {problems.length > 0 ? (
        <div className="banner banner-warning" role="alert">
          <ul className="small" style={{ margin: 0, paddingLeft: 18 }}>
            {problems.map((p) => (
              <li key={p}>{p}</li>
            ))}
          </ul>
        </div>
      ) : null}
      <dl className="facts" aria-label="Proxy settings">
        <dt>Address for people</dt>
        <dd>
          <span className="row">
            <span className="mono">{s.public_addr}</span>
            <CopyIconButton value={s.public_addr ?? ''} label="Copy address" copiedLabel="Address copied" />
          </span>
        </dd>
        <dt>Listens on</dt>
        <dd className="mono">{s.listen_addr}</dd>
        <dt>Checked sites</dt>
        <dd>
          <div className="chip-list">
            {(s.decrypted_hosts ?? []).map((h) => (
              <span key={h} className="chip">
                {h}
              </span>
            ))}
          </div>
        </dd>
        <dt>Other sites</dt>
        <dd>{s.unknown_hosts === 'deny' ? 'Refused' : 'Passed through without being opened (sign-in pages included)'}</dd>
        <dt>If a policy check fails</dt>
        <dd>{s.fail_mode === 'open' ? 'Let the request through and record it' : 'Block the request'}</dd>
      </dl>
      {s.ca ? (
        <>
          <h3 style={{ margin: 0 }}>Certificate people install</h3>
          <CertificateFacts ca={s.ca} warnDays={s.expiry_warning_days} />
        </>
      ) : null}
      <p className="small muted" style={{ margin: 0 }}>
        These settings come from the server environment (JANUS_INSPECT_PROXY_…). To change them, edit your deployment and restart
        Janus. <Link to={DOCS_GUIDE}>How it works</Link>
      </p>
    </section>
  );
}

/** A token figure, or "Not reported" when no call in the set reported usage. */
function tokens(t: InspectProxyTally, value: number): ReactNode {
  return t.usage_reported > 0 ? formatNumber(value) : <span className="muted">Not reported</span>;
}

function Tile({ label, value, meta }: { label: string; value: ReactNode; meta?: string }): ReactNode {
  return (
    <div className="tile">
      <div className="overline">{label}</div>
      <div className="tile-value" style={{ fontSize: 'var(--janus-text-2xl)' }}>
        {value}
      </div>
      {meta ? <div className="tile-meta">{meta}</div> : null}
    </div>
  );
}

function TallyTable({
  title,
  first,
  rows,
  label,
}: {
  title: string;
  first: string;
  rows: InspectProxyGroup[];
  label: (g: InspectProxyGroup) => ReactNode;
}): ReactNode {
  return (
    <section className="card card-flush" aria-label={title}>
      <div className="card-header" style={{ padding: 'var(--janus-card-padding)', marginBottom: 0 }}>
        <h3 style={{ margin: 0 }}>{title}</h3>
      </div>
      {rows.length === 0 ? (
        <p className="small muted" style={{ padding: '0 var(--janus-card-padding) var(--janus-card-padding)', margin: 0 }}>
          No calls yet.
        </p>
      ) : (
        <div className="table-wrap">
          <table className="data">
            <thead>
              <tr>
                <th scope="col">{first}</th>
                <th scope="col" className="num">
                  Requests
                </th>
                <th scope="col" className="num">
                  Blocked
                </th>
                <th scope="col" className="num">
                  Tokens in
                </th>
                <th scope="col" className="num">
                  Tokens out
                </th>
                <th scope="col" className="num">
                  Cache reads
                </th>
                <th scope="col">Last call</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((g) => (
                <tr key={g.key || '(none)'}>
                  <th scope="row" style={{ fontWeight: 'normal' }}>
                    {label(g)}
                  </th>
                  <td className="num">{formatNumber(g.requests)}</td>
                  <td className="num">{g.blocked ? <Badge tone="danger">{formatNumber(g.blocked)}</Badge> : '0'}</td>
                  <td className="num">{tokens(g, g.tokens_in)}</td>
                  <td className="num">{tokens(g, g.tokens_out)}</td>
                  <td className="num">{tokens(g, g.tokens_cached)}</td>
                  <td className="small" style={{ whiteSpace: 'nowrap' }}>
                    {formatRelative(g.last_seen)}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}

function personCell(g: InspectProxyGroup): ReactNode {
  if (g.key.startsWith('service:')) return `Service token ${g.service_token || g.key.slice('service:'.length)}`;
  const name = g.name || g.email || (g.key ? 'Removed person' : 'Unknown');
  return (
    <Link to={`${SUBSCRIPTION_TOOLS_PATH}/activity?person=${encodeURIComponent(g.key)}`}>
      <div>{name}</div>
      {g.name && g.email ? <div className="small muted">{g.email}</div> : null}
    </Link>
  );
}

function Overview({ status }: { status: ReturnType<typeof useStatus> }): ReactNode {
  const summary = useSummary();
  return (
    <div className="stack" style={{ gap: 'var(--janus-space-4)' }}>
      <AsyncSection query={status}>{(s) => (s.enabled ? <StatusCard s={s} /> : <ProxyOff />)}</AsyncSection>
      <BuiltInChecksCard />
      <p className="small" style={{ margin: 0 }}>
        Who may use these tools is set per group in <Link to="/admin/users?tab=groups">People → Groups</Link> (Subscription AI
        tools: Allow or Block). Child Safety always blocks them for the children it covers.
      </p>
      <AsyncSection query={summary}>
        {({ summary: d }) => (
          <div className="stack" style={{ gap: 'var(--janus-space-4)' }}>
            <h2 style={{ margin: 0 }}>Last 30 days</h2>
            <div className="grid grid-tiles">
              <Tile label="Requests" value={formatNumber(d.totals.requests)} meta={countOf(d.people, 'person', 'people')} />
              <Tile
                label="Blocked"
                value={formatNumber(d.totals.blocked)}
                meta={d.totals.errors ? `${countOf(d.totals.errors, 'check', 'checks')} failed` : undefined}
              />
              <Tile
                label="Tokens in"
                value={tokens(d.totals, d.totals.tokens_in)}
                meta={
                  d.totals.usage_reported
                    ? `Including ${formatNumber(d.totals.tokens_cached)} read from cache and ${formatNumber(d.totals.tokens_cache_write)} written to it`
                    : undefined
                }
              />
              <Tile
                label="Tokens out"
                value={tokens(d.totals, d.totals.tokens_out)}
                meta={`Usage reported on ${formatNumber(d.totals.usage_reported)} of ${countOf(d.totals.requests, 'call', 'calls')}`}
              />
            </div>
            <p className="small muted" style={{ margin: 0 }}>
              Paid by each person’s plan: Janus records tokens but charges nothing and counts nothing against quotas.
            </p>
            {d.blocked_by_reason.length > 0 ? (
              <section className="card stack" aria-label="Blocked by reason">
                <h3 style={{ margin: 0 }}>Blocked by reason</h3>
                <dl className="facts">
                  {d.blocked_by_reason.map((r) => (
                    <BlockReason key={r.reason} reason={r.reason} count={r.count} />
                  ))}
                </dl>
              </section>
            ) : null}
            <TallyTable title="By person" first="Person" rows={d.by_person} label={personCell} />
            <TallyTable title="By tool" first="Tool" rows={d.by_client_app} label={(g) => clientAppLabel(g.key)} />
            <TallyTable title="By provider" first="Provider" rows={d.by_provider} label={(g) => providerLabel(g.key)} />
          </div>
        )}
      </AsyncSection>
    </div>
  );
}

/** Overview card: where tools send their built-in checks and each tool's last call. */
function BuiltInChecksCard(): ReactNode {
  const q = useToolHooksStatus();
  return (
    <AsyncSection query={q}>
      {(d) => {
        const used = d.tools.length > 0;
        return (
          <section className="card stack" aria-labelledby="st-checks-title">
            <div className="row-between">
              <h2 id="st-checks-title" style={{ margin: 0 }}>
                Built-in tool checks
              </h2>
              {used ? (
                <Badge tone="success" dot>
                  In use
                </Badge>
              ) : (
                <Badge tone="neutral" dot>
                  No checks yet
                </Badge>
              )}
            </div>
            <p className="small" style={{ margin: 0 }}>
              Claude Code, Codex, Gemini CLI, Cursor and GitHub Copilot CLI can ask Janus before each prompt is sent, before each
              tool runs, and after it ran. They need no proxy or certificate, only these addresses and each person’s Janus key.{' '}
              <Link to={`${SUBSCRIPTION_TOOLS_PATH}/setup`}>Set them up in Device setup</Link>.
            </p>
            <dl className="facts" aria-label="Built-in check addresses">
              {HOOK_TOOLS.map((t) => (
                <ToolEndpoint key={t.id} label={t.label} url={d.endpoints[t.id] ?? ''} />
              ))}
              <dt>If a check fails</dt>
              <dd>{d.fail_mode === 'open' ? 'Let the step through and record it' : 'Stop the step'}</dd>
            </dl>
            {used ? (
              <div className="table-wrap">
                <table className="data">
                  <thead>
                    <tr>
                      <th scope="col">Tool</th>
                      <th scope="col" className="num">
                        Checks
                      </th>
                      <th scope="col" className="num">
                        Blocked
                      </th>
                      <th scope="col" className="num">
                        People
                      </th>
                      <th scope="col">Last check</th>
                    </tr>
                  </thead>
                  <tbody>
                    {d.tools.map((t) => (
                      <tr key={t.tool}>
                        <th scope="row" style={{ fontWeight: 'normal' }}>
                          <Link to={`${SUBSCRIPTION_TOOLS_PATH}/activity?source=checks&tool=${encodeURIComponent(t.tool)}`}>
                            {hookToolLabel(t.tool)}
                          </Link>
                        </th>
                        <td className="num">{formatNumber(t.calls)}</td>
                        <td className="num">{t.blocked ? <Badge tone="danger">{formatNumber(t.blocked)}</Badge> : '0'}</td>
                        <td className="num">{formatNumber(t.people)}</td>
                        <td className="small" style={{ whiteSpace: 'nowrap' }}>
                          {formatRelative(t.last_seen)}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            ) : (
              <p className="small muted" style={{ margin: 0 }}>
                No tool has sent a check in the last 30 days.
              </p>
            )}
          </section>
        );
      }}
    </AsyncSection>
  );
}

function ToolEndpoint({ label, url }: { label: string; url: string }): ReactNode {
  return (
    <>
      <dt>{label}</dt>
      <dd>
        <span className="row" style={{ minWidth: 0 }}>
          <span className="mono small" style={{ overflowWrap: 'anywhere' }}>
            {url}
          </span>
          <CopyIconButton value={url} label={`Copy the ${label} address`} copiedLabel="Address copied" />
        </span>
      </dd>
    </>
  );
}

function BlockReason({ reason, count }: { reason: string; count: number }): ReactNode {
  return (
    <>
      <dt>{reasonLabel(reason)}</dt>
      <dd>
        <Link to={`${SUBSCRIPTION_TOOLS_PATH}/activity?decision=block`}>{formatNumber(count)}</Link>
      </dd>
    </>
  );
}

/* --- Activity ------------------------------------------------------------ */

const SOURCE_OPTIONS = [
  { id: 'proxy', label: 'Proxy' },
  { id: 'checks', label: 'Built-in checks' },
] as const;

function SourceSelect({ value, onChange }: { value: string; onChange: (next: string) => void }): ReactNode {
  return (
    <select className="select" aria-label="Source" value={value} onChange={(e) => onChange(e.target.value)}>
      {SOURCE_OPTIONS.map((o) => (
        <option key={o.id} value={o.id}>
          {o.label}
        </option>
      ))}
    </select>
  );
}

function Activity(): ReactNode {
  const [source] = useUrlState('source', 'proxy');
  return source === 'checks' ? <CheckActivity /> : <ProxyActivity />;
}

function ProxyActivity(): ReactNode {
  const summary = useSummary();
  const [person] = useUrlState('person', '');
  const [provider] = useUrlState('provider', '');
  const [decision] = useUrlState('decision', '');
  const [page] = useUrlState('offset', '0');
  const batch = useUrlStateBatch();
  const offset = Math.max(0, Number.parseInt(page, 10) || 0);
  const events = useQuery({
    queryKey: ['admin', 'inspect-proxy', 'events', person, provider, decision, offset],
    queryFn: () =>
      api.get<InspectProxyEventsPage>(
        `/api/v1/admin/inspect-proxy/events${qs({ person: person || null, provider: provider || null, decision: decision || null, limit: PAGE_SIZE, offset })}`,
      ),
  });
  const set = (key: string, value: string) => batch({ [key]: value || null, offset: null });
  const people = summary.data?.summary.by_person ?? [];
  const providers = summary.data?.summary.by_provider ?? [];
  const filtered = Boolean(person || provider || decision);
  return (
    <section className="card card-flush">
      <div className="st-filters" role="group" aria-label="Filters">
        <SourceSelect value="proxy" onChange={(v) => batch({ source: v === 'proxy' ? null : v, decision: null, offset: null })} />
        <select className="select" aria-label="Person" value={person} onChange={(e) => set('person', e.target.value)}>
          <option value="">Everyone</option>
          {people.map((g) => (
            <option key={g.key} value={g.key}>
              {g.key.startsWith('service:') ? `Service token ${g.service_token ?? ''}` : g.name || g.email || g.key}
            </option>
          ))}
          {person && !people.some((g) => g.key === person) ? <option value={person}>Selected person</option> : null}
        </select>
        <select className="select" aria-label="Provider" value={provider} onChange={(e) => set('provider', e.target.value)}>
          <option value="">Every provider</option>
          {providers
            .filter((g) => g.key)
            .map((g) => (
              <option key={g.key} value={g.key}>
                {providerLabel(g.key)}
              </option>
            ))}
          {provider && !providers.some((g) => g.key === provider) ? (
            <option value={provider}>{providerLabel(provider)}</option>
          ) : null}
        </select>
        <select className="select" aria-label="Decision" value={decision} onChange={(e) => set('decision', e.target.value)}>
          <option value="">Every decision</option>
          <option value="allow">Allowed</option>
          <option value="block">Blocked</option>
          <option value="error">Check failed</option>
          <option value="none">Not checked</option>
        </select>
        {filtered ? (
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={() => batch({ person: null, provider: null, decision: null, offset: null })}
          >
            Clear filters
          </button>
        ) : null}
      </div>
      <AsyncSection
        query={events}
        empty={{
          when: (d) => d.total === 0,
          title: filtered ? 'No calls match these filters' : 'No calls in the last 30 days',
          body: filtered
            ? 'Try a different person, provider or decision.'
            : 'Calls appear here once people send their tools through the proxy. Send them to Connect a subscription tool.',
        }}
      >
        {(d) => (
          <>
            <ProxyEventsTable events={d.events} withPerson />
            <Pagination
              offset={offset}
              limit={PAGE_SIZE}
              total={d.total}
              onChange={(next) => batch({ offset: next ? String(next) : null })}
            />
          </>
        )}
      </AsyncSection>
    </section>
  );
}

/** Activity of the built-in checks (prompt and tool hooks). */
function CheckActivity(): ReactNode {
  const summary = useSummary();
  const [person] = useUrlState('person', '');
  const [tool] = useUrlState('tool', '');
  const [decision] = useUrlState('decision', '');
  const [page] = useUrlState('offset', '0');
  const batch = useUrlStateBatch();
  const offset = Math.max(0, Number.parseInt(page, 10) || 0);
  const validDecision = decision === 'none' ? '' : decision;
  const events = useQuery({
    queryKey: ['admin', 'tool-hooks', 'events', person, tool, validDecision, offset],
    queryFn: () =>
      api.get<ToolHookEventsPage>(
        `/api/v1/admin/tool-hooks/events${qs({ person: person || null, tool: tool || null, decision: validDecision || null, limit: PAGE_SIZE, offset })}`,
      ),
  });
  const set = (key: string, value: string) => batch({ [key]: value || null, offset: null });
  const people = summary.data?.summary.by_person ?? [];
  const filtered = Boolean(person || tool || validDecision);
  return (
    <section className="card card-flush">
      <div className="st-filters" role="group" aria-label="Filters">
        <SourceSelect value="checks" onChange={(v) => batch({ source: v === 'proxy' ? null : v, tool: null, offset: null })} />
        <select className="select" aria-label="Tool" value={tool} onChange={(e) => set('tool', e.target.value)}>
          <option value="">Every tool</option>
          {HOOK_TOOLS.map((t) => (
            <option key={t.id} value={t.id}>
              {t.label}
            </option>
          ))}
        </select>
        <select className="select" aria-label="Decision" value={validDecision} onChange={(e) => set('decision', e.target.value)}>
          <option value="">Every decision</option>
          <option value="allow">Allowed</option>
          <option value="block">Blocked</option>
          <option value="error">Check failed</option>
        </select>
        {person ? <span className="chip">{people.find((g) => g.key === person)?.name ?? 'Selected person'}</span> : null}
        {filtered ? (
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={() => batch({ person: null, tool: null, decision: null, offset: null })}
          >
            Clear filters
          </button>
        ) : null}
      </div>
      <AsyncSection
        query={events}
        empty={{
          when: (d) => d.total === 0,
          title: filtered ? 'No checks match these filters' : 'No built-in checks in the last 30 days',
          body: filtered
            ? 'Try a different tool or decision.'
            : 'Checks appear here once Claude Code or Codex is set up to ask Janus. See Device setup.',
        }}
      >
        {(d) => (
          <>
            <HookEventsTable events={d.events} withPerson />
            <Pagination
              offset={offset}
              limit={PAGE_SIZE}
              total={d.total}
              onChange={(next) => batch({ offset: next ? String(next) : null })}
            />
          </>
        )}
      </AsyncSection>
    </section>
  );
}

/* --- Device setup ---------------------------------------------------------- */

function DeviceSetup({ status }: { status: InspectProxyStatus }): ReactNode {
  const [os, setOS] = useState<DeviceOS>(guessOS);
  const [tool, setTool] = useState<ToolId>('claude');
  const [certPath, setCertPath] = useState<string | null>(null);
  const [orgUUID, setOrgUUID] = useState('');
  const [quiet, setQuiet] = useState(false);
  const systemPaths = certPaths(os, 'system');
  const path = certPath ?? systemPaths.cert;
  const uuidError =
    orgUUID.trim() && !UUID_PATTERN.test(orgUUID.trim())
      ? 'An organization ID looks like 1b2c3d4e-…-…: 36 characters with dashes.'
      : undefined;
  const settings = managedSettingsJson({ certPath: path, orgUUID: uuidError ? '' : orgUUID, disableNonessentialTraffic: quiet });
  const perPerson = toolEnvLines(
    os,
    tool,
    systemPaths,
    proxyUrl('NAME', KEY_PLACEHOLDER, status.public_addr ?? ''),
    janusHost(status.public_url) || window.location.hostname,
  );
  const changeOS = (next: DeviceOS) => {
    setOS(next);
    setCertPath(null);
  };
  return (
    <div className="stack" style={{ gap: 'var(--janus-space-4)' }}>
      <p className="small" style={{ margin: 0 }}>
        Files for your device management (Jamf, Intune, Group Policy, scripts). Each person can also do this themselves on{' '}
        <Link to="/connect">Connect a subscription tool</Link>.
      </p>
      <section className="card stack" aria-labelledby="st-cert-title">
        <h2 id="st-cert-title" style={{ margin: 0 }}>
          1. Install the certificate on every computer
        </h2>
        {status.ca ? (
          <CertInstallScripts ca={status.ca} scope="system" os={os} onOSChange={changeOS} />
        ) : (
          <p className="small">The certificate could not be read. Fix it first (see Overview).</p>
        )}
      </section>

      <section className="card stack" aria-labelledby="st-managed-title">
        <h2 id="st-managed-title" style={{ margin: 0 }}>
          2. Claude Code managed settings
        </h2>
        <p className="small muted" style={{ margin: 0 }}>
          Trusts the certificate in Claude Code for everyone, and can allow sign-in to your Claude organization only. Put the file
          at <span className="mono">{MANAGED_SETTINGS_PATH[os]}</span>.
        </p>
        <Choice label="Operating system for the settings file" value={os} options={OS_OPTIONS} onChange={changeOS} />
        <div className="st-generator-fields">
          <Field label="Certificate location on each computer" hint="Where the install script puts it.">
            <input
              className="input mono"
              aria-label="Certificate location on each computer"
              value={path}
              onChange={(e) => setCertPath(e.target.value)}
            />
          </Field>
          <Field
            label="Claude organization ID (optional)"
            hint="Only accounts in this organization can sign in."
            error={uuidError}
          >
            <input
              className="input mono"
              aria-label="Claude organization ID"
              placeholder="Empty: any Claude account may sign in"
              value={orgUUID}
              aria-invalid={Boolean(uuidError)}
              onChange={(e) => setOrgUUID(e.target.value)}
            />
          </Field>
        </div>
        <label className="row small" style={{ alignItems: 'flex-start' }}>
          <input type="checkbox" checked={quiet} onChange={(e) => setQuiet(e.target.checked)} />
          <span>
            Turn off nonessential traffic (telemetry and error reports). Unchecked by default, because Claude Code then also stops
            checking for updates.
          </span>
        </label>
        <CodeBlock code={settings} language="managed-settings.json" />
        <div>
          <button type="button" className="btn btn-sm" onClick={() => downloadText('managed-settings.json', settings)}>
            Download managed-settings.json
          </button>
        </div>
        <div className="banner banner-info" role="note">
          <span className="small">
            HTTPS_PROXY is not in this file on purpose: it carries each person’s own Janus key, so it is set per person (step 3).
          </span>
        </div>
      </section>

      <section className="card stack" aria-labelledby="st-person-title">
        <h2 id="st-person-title" style={{ margin: 0 }}>
          3. Each person’s proxy setting
        </h2>
        <p className="small muted" style={{ margin: 0 }}>
          The proxy knows who someone is by their Janus key, so each person sets these with their own key. A per-person script in
          your device management can fill in NAME and {KEY_PLACEHOLDER}; otherwise send people to Connect a subscription tool.
        </p>
        <Choice label="Tool" value={tool} options={TOOL_OPTIONS} onChange={setTool} />
        <CodeBlock code={perPerson} language={os === 'windows' ? 'PowerShell' : 'Shell'} />
        <p className="small muted" style={{ margin: 0 }}>
          A person who removes these settings bypasses Janus. To make the proxy the only way out, block direct access to the
          checked sites at your firewall, or lock the settings with device management.
        </p>
      </section>
    </div>
  );
}
