/**
 * A short plain-language summary above a finance report's tables: the
 * forecast range and the budgets that need attention, or the chargeback
 * totals. Reads only the frozen result's finance sections; renders nothing
 * when they are absent (for example when costs are turned off).
 */
import type { ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { formatReportPercent, usdSummaryFromDollars } from '../../lib/format';
import type { ReportResult, ReportSection } from '../../lib/reports';
import './finance.css';

const percent = { format: (ratio: number) => formatReportPercent(ratio * 100) };

/** A summary amount: sub-cent reads "<$0.01", with the exact amount on hover. */
function money(v: number | null | undefined): ReactNode {
  if (typeof v !== 'number' || !Number.isFinite(v)) return 'Unavailable';
  const { text, title } = usdSummaryFromDollars(v);
  return title ? <span title={title}>{text}</span> : text;
}

function section(result: ReportResult, id: string): ReportSection | undefined {
  return result.sections.find((s) => s.id === id);
}

export function FinanceSummary({ result }: { result: ReportResult }) {
  const forecast = section(result, 'forecast')?.rows[0]?.values;
  const budgetSection = section(result, 'forecast_budgets');
  const budgets = budgetSection?.rows ?? [];
  const chargeback = section(result, 'chargeback_summary')?.rows[0]?.values;
  if (!forecast && !chargeback) return null;
  const attention = budgets.filter((r) => r.values.at_risk === 1);
  return (
    <section className="report-finance-summary" aria-label="Finance summary">
      {forecast && (
        <div className="report-finance-card">
          <h3>Spend forecast</h3>
          <p>
            Spent so far <strong>{money(forecast.spent_usd)}</strong>.{' '}
            {typeof forecast.projected_low_usd === 'number' && typeof forecast.projected_high_usd === 'number' ? (
              <>
                Projected by the end of the period:{' '}
                <strong>
                  {forecast.projected_low_usd === forecast.projected_high_usd ? (
                    money(forecast.projected_high_usd)
                  ) : (
                    <>
                      {money(forecast.projected_low_usd)} to {money(forecast.projected_high_usd)}
                    </>
                  )}
                </strong>
                .
              </>
            ) : (
              'Not enough history yet to project spend.'
            )}
          </p>
          {budgetSection && budgets.length === 0 && !(budgetSection as { row_count?: number }).row_count && (
            <>
              <p>No budgets are set for this scope.</p>
              <p>
                <Link className="report-finance-action" to="/reports?tab=Budgets">
                  Set a budget
                </Link>
              </p>
            </>
          )}
          {budgets.length > 0 && (
            <p>
              {attention.length === 0
                ? budgets.length === 1
                  ? 'The budget is on track or not yet comparable.'
                  : `All ${budgets.length} budgets are on track or not yet comparable.`
                : `${attention.length} of ${budgets.length} ${budgets.length === 1 ? 'budget needs' : 'budgets need'} attention:`}
            </p>
          )}
          {attention.length > 0 && (
            <ul className="report-finance-risks">
              {attention.map((r, i) => (
                <li key={`${r.dimensions.budget}-${i}`}>
                  <span className="report-finance-flag">{r.dimensions.status}</span> {r.dimensions.budget}
                  {r.dimensions.applies_to ? ` · ${r.dimensions.applies_to}` : ''} · {money(r.values.spent_usd)} of{' '}
                  {money(r.values.amount_usd)}
                </li>
              ))}
            </ul>
          )}
        </div>
      )}
      {chargeback && (
        <div className="report-finance-card">
          <h3>Chargeback</h3>
          <p>
            Total spend <strong>{money(chargeback.total_cost_usd)}</strong> · allocated{' '}
            <strong>{money(chargeback.allocated_cost_usd)}</strong> · unallocated{' '}
            <strong>{money(chargeback.unallocated_cost_usd)}</strong>
            {typeof chargeback.unallocated_ratio === 'number' && ` (${percent.format(chargeback.unallocated_ratio)})`}.
          </p>
          <p className="secondary">Download the PDF for a statement with line items, subtotals and totals.</p>
        </div>
      )}
    </section>
  );
}
