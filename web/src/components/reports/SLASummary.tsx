/**
 * The verdict at the top of a provider reliability (SLA) report: how many
 * providers missed a target, overall availability against its target, and
 * the providers furthest from target. Reads only the frozen
 * provider_sla_summary and provider_sla sections; renders nothing without
 * them.
 */
import type { ReportResult, ReportRow } from '../../lib/reports';
import { formatNumber, formatReportPercent } from '../../lib/format';
import './finance.css';

// Two decimals, as the PDF verdict shows; only exactly 100% reads as 100%.
const percent = { format: (ratio: number) => formatReportPercent(ratio * 100, 2) };
const num = (v: number | null | undefined): number | null => (typeof v === 'number' && Number.isFinite(v) ? v : null);

/** A latency in plain units: "850 ms", "10 s", "1.5 s". */
// Estimates keep two significant digits, as the reader's other estimates do.
function durationText(ms: number, estimate = false): string {
  const digits = { maximumSignificantDigits: estimate ? 2 : 3 };
  if (Math.abs(ms) < 1000) return `${new Intl.NumberFormat('en-US', estimate ? digits : {}).format(Math.round(ms))} ms`;
  return `${new Intl.NumberFormat('en-US', digits).format(ms / 1000)} s`;
}

/** The breaching providers, lowest availability first (as the chart ranks them), then slowest. */
function slaOffenders(rows: ReportRow[]): ReportRow[] {
  return rows
    .filter((r) => r.values.availability_breach === 1 || r.values.latency_breach === 1)
    .sort(
      (a, b) =>
        (num(a.values.availability) ?? 1) - (num(b.values.availability) ?? 1) ||
        (num(b.values.latency_p95_ms) ?? 0) - (num(a.values.latency_p95_ms) ?? 0),
    );
}

/** A provider's name as the report tables show it: the reader's current
 * upstream_label; the upstream id once the upstream is deleted (its label is
 * "Unknown/deleted: <id>"); "Unknown" when neither is recorded. */
function providerName(r: ReportRow): string {
  const label = r.dimensions.upstream_label;
  if (label && label !== '(unknown)' && !label.startsWith('Unknown/deleted: ')) return label;
  const id = r.dimensions.upstream;
  return id && id !== '(unknown)' ? id : 'Unknown';
}

const SHOWN = 3;

export function SLASummary({ result }: { result: ReportResult }) {
  const summary = result.sections.find((s) => s.id === 'provider_sla_summary')?.rows[0]?.values;
  if (!summary) return null;
  const rows = result.sections.find((s) => s.id === 'provider_sla')?.rows ?? [];
  const providers = num(summary.upstreams) ?? 0;
  const breaching = num(summary.upstreams_breaching) ?? 0;
  const availability = num(summary.availability);
  const availabilityTarget = num(summary.availability_target);
  const latencyTarget = num(summary.latency_p95_target_ms);
  const offenders = slaOffenders(rows).slice(0, SHOWN);
  const targets = [
    availability !== null &&
      `availability ${percent.format(availability)}${availabilityTarget !== null ? ` vs ${percent.format(availabilityTarget)} target` : ''}`,
    latencyTarget !== null && `95th-percentile latency target ${durationText(latencyTarget)}`,
  ].filter(Boolean);
  return (
    <section className="report-finance-summary" aria-label="Reliability summary">
      <div className="report-finance-card">
        <h3>Provider reliability</h3>
        {providers === 0 ? (
          <p>No provider handled requests in this period, so there is nothing to measure yet.</p>
        ) : (
          <p>
            <strong>
              {breaching === 0
                ? providers === 1
                  ? 'The provider met its targets'
                  : `All ${formatNumber(providers)} providers met their targets`
                : `${formatNumber(breaching)} of ${formatNumber(providers)} ${providers === 1 ? 'provider' : 'providers'} missed a target`}
            </strong>{' '}
            this period{targets.length ? ` · ${targets.join(' · ')}` : ''}.
          </p>
        )}
        {offenders.length > 0 && (
          <>
            <p>
              {breaching > offenders.length
                ? `Furthest from target (${offenders.length} of ${formatNumber(breaching)}):`
                : 'Furthest from target:'}
            </p>
            <ul className="report-finance-risks">
              {offenders.map((r, i) => {
                const avail = num(r.values.availability);
                const p95 = num(r.values.latency_p95_ms);
                return (
                  <li key={`${r.dimensions.upstream}-${i}`}>
                    <span className="report-finance-flag">{r.dimensions.sla_status}</span> {providerName(r)}
                    {avail !== null && ` · availability ${percent.format(avail)}`}
                    {p95 !== null &&
                      ` · 95th-percentile latency ${r.approx?.latency_p95_ms ? `≈ ${durationText(p95, true)}` : durationText(p95)}`}
                  </li>
                );
              })}
            </ul>
          </>
        )}
      </div>
    </section>
  );
}
