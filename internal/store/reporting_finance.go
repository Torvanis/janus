package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Finance sections (reporting/finance.go): spend forecast vs budget and
// chargeback. Every figure is read through reportSource (totals, rows and
// window), so the planner, chunked and raw engines agree exactly; nothing
// here reads the request log directly.

// reportFinanceGroupings lists the groupings a finance family reads, for
// the planner's prefetch and the chunked executor's per-chunk questions.
func reportFinanceGroupings(d reporting.Definition, family string) [][2][]string {
	switch family {
	case "forecast":
		return [][2][]string{{{"day"}, {"cost_usd"}}}
	case "chargeback":
		alloc, line := reporting.ChargebackAllocateBy(d), reporting.ChargebackLineItems(d)
		out := [][2][]string{{{alloc}, reportChargebackMetrics}}
		if line != "" {
			out = append(out, [2][]string{{alloc, line}, reportChargebackMetrics})
		}
		return out
	}
	return nil
}

var reportChargebackMetrics = []string{"requests", "tokens_in", "tokens_out", "cost_usd"}

func reportFinanceMoney(key, title string) reporting.Column {
	return reporting.Column{Key: key, Label: title, Unit: "USD"}
}

// reportProjection projects spend over [start, end) seen up to an instant:
// elapsed and total are days since start, recent is spend over the last
// recentDays days.
type reportProjection struct {
	rate, recentRate, linear, trend, low, high *float64
}

func reportProject(spent *float64, elapsed, total float64, recent *float64, recentDays float64) reportProjection {
	var p reportProjection
	// Too little history projects noise: at least one day, or a quarter of
	// a shorter period.
	if spent == nil || elapsed < math.Min(1, total/4) || elapsed <= 0 {
		return p
	}
	rate := *spent / elapsed
	p.rate = reportNumber(rate)
	remaining := math.Max(0, total-elapsed)
	p.linear = reportNumber(*spent + rate*remaining)
	trend := rate
	if recent != nil && recentDays > 0 {
		trend = *recent / recentDays
		p.recentRate = reportNumber(trend)
	}
	p.trend = reportNumber(*spent + trend*remaining)
	p.low = reportNumber(math.Min(*p.linear, *p.trend))
	p.high = reportNumber(math.Max(*p.linear, *p.trend))
	return p
}

func reportDays(d time.Duration) float64 { return d.Hours() / 24 }

// reportForecast adds the forecast sections: the report scope's projection,
// every visible budget and cost spending limit, and daily spend.
func (s *Store) reportForecast(ctx context.Context, r *reporting.Result, src reportSource, scope reporting.Scope) error {
	d := r.Definition
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return err
	}
	asOf := r.End
	if !r.DataCutoff.IsZero() && r.DataCutoff.Before(asOf) {
		asOf = r.DataCutoff
	}
	horizon := reporting.ForecastHorizon(d, r.Start, r.End)
	if horizon.Before(asOf) {
		horizon = asOf
	}
	trendDays := reporting.ForecastTrendDays(d)
	recentFrom := func(from time.Time) time.Time {
		t := asOf.In(loc).AddDate(0, 0, -trendDays)
		if t.Before(from) {
			return from
		}
		return t
	}

	// The report scope's own projection.
	totals, _, err := src.totals(ctx, []string{"cost_usd"})
	if err != nil {
		return err
	}
	spent := totals["cost_usd"]
	rf := recentFrom(r.Start)
	var recent *float64
	if asOf.After(rf) {
		w, err := src.window(ctx, rf, asOf, "organization", "", "")
		if err != nil {
			return err
		}
		recent = w.metrics([]string{"cost_usd"})["cost_usd"]
		if !w.costsKnown && spent != nil {
			reportWarn(r, "Some requests have incomplete pricing, so the forecast uses recorded spend only and may be low.")
		}
	}
	elapsed, total := reportDays(asOf.Sub(r.Start)), reportDays(horizon.Sub(r.Start))
	p := reportProject(spent, elapsed, total, recent, reportDays(asOf.Sub(rf)))
	round := func(v float64) *float64 { return reportNumber(math.Round(v*10) / 10) }
	trendLabel := "Recent daily spend (last " + strconv.Itoa(trendDays) + " days)"
	if trendDays == 1 {
		trendLabel = "Recent daily spend (last day)"
	}
	notes := []string{}
	if horizon.After(asOf) {
		notes = append(notes, "Projected to "+horizon.In(loc).Format("Jan 2, 2006 15:04 MST")+" (end of the period). The range runs from the average daily rate so far to the rate over the last "+strconv.Itoa(trendDays)+" days. It is a straight-line estimate from recorded spend, not a quote.")
	} else {
		notes = append(notes, "This period has no time left to project, so the projection equals recorded spend. Choose Today, This month, This quarter or Year to date to project ahead.")
	}
	if p.linear == nil {
		notes = append(notes, "Not enough history yet to project spend.")
	}
	r.Sections = append(r.Sections, reporting.Section{ID: reporting.SectionForecast, Title: "Spend forecast",
		Columns: []reporting.Column{reportFinanceMoney("spent_usd", "Spent so far"), reportFinanceMoney("projected_low_usd", "Projected (low)"), reportFinanceMoney("projected_high_usd", "Projected (high)"),
			reportFinanceMoney("linear_projection_usd", "Projected at the average rate"), reportFinanceMoney("trend_projection_usd", "Projected at the recent rate"),
			reportFinanceMoney("daily_rate_usd", "Average daily spend"), reportFinanceMoney("recent_daily_rate_usd", trendLabel),
			{Key: "elapsed_days", Label: "Days elapsed", Unit: "count"}, {Key: "remaining_days", Label: "Days left", Unit: "count"}},
		Rows: []reporting.Row{{Dimensions: map[string]string{}, Values: map[string]*float64{"spent_usd": spent, "projected_low_usd": p.low, "projected_high_usd": p.high,
			"linear_projection_usd": p.linear, "trend_projection_usd": p.trend, "daily_rate_usd": p.rate, "recent_daily_rate_usd": p.recentRate,
			"elapsed_days": round(elapsed), "remaining_days": round(math.Max(0, total-elapsed))}}},
		Notes: notes})

	if err := s.reportForecastBudgets(ctx, r, src, scope, asOf, recentFrom); err != nil {
		return err
	}

	// Daily spend with a running total.
	days, err := src.rows(ctx, []string{"day"}, []string{"cost_usd"})
	if err != nil {
		return err
	}
	sort.SliceStable(days, func(i, j int) bool { return days[i].Dimensions["day"] < days[j].Dimensions["day"] })
	daily := reporting.Section{ID: reporting.SectionForecastDaily, Title: "Daily spend", Columns: []reporting.Column{{Key: "day", Label: "Day"}, reportFinanceMoney("cost_usd", "Spend"), reportFinanceMoney("cumulative_usd", "Spend to date")},
		Rows: []reporting.Row{}, Notes: []string{"Calendar days use the report timezone."}}
	var running *float64
	sum := 0.
	for _, row := range days {
		v := row.Values["cost_usd"]
		if v != nil && (running != nil || len(daily.Rows) == 0) {
			sum += *v
			running = reportNumber(sum)
		} else {
			running = nil
		}
		daily.Rows = append(daily.Rows, reporting.Row{Dimensions: map[string]string{"day": row.Dimensions["day"]}, Values: map[string]*float64{"cost_usd": v, "cumulative_usd": running}})
	}
	if len(daily.Rows) == 0 {
		daily.Notes = append(daily.Notes, "No matching recorded requests in this interval.")
	}
	r.Sections = append(r.Sections, daily)
	return nil
}

// reportForecastTarget is one budget or spending limit to forecast.
type reportForecastTarget struct {
	name, kind, subject, model string
	start, end                 time.Time
	amountNano                 int64
}

func (s *Store) reportForecastBudgets(ctx context.Context, r *reporting.Result, src reportSource, scope reporting.Scope, asOf time.Time, recentFrom func(time.Time) time.Time) error {
	d := r.Definition
	loc, _ := time.LoadLocation(d.Timezone)
	retained, err := s.reportRetention(ctx)
	if err != nil {
		return err
	}
	targets := []reportForecastTarget{}
	budgets, err := s.ListReportBudgets(ctx)
	if err != nil {
		return err
	}
	for _, b := range budgets {
		if !reportSubjectVisible(b.Scope, b.SubjectID, scope) || !b.Start.Before(r.End) || !b.End.After(r.Start) || !b.Start.Before(asOf) {
			continue
		}
		targets = append(targets, reportForecastTarget{name: b.Name, kind: b.Scope, subject: b.SubjectID, start: b.Start, end: b.End, amountNano: b.AmountNano})
	}
	quotas, err := s.ListQuotas(ctx)
	if err != nil {
		return err
	}
	sort.SliceStable(quotas, func(i, j int) bool { return quotas[i].ID < quotas[j].ID })
	windows := map[string]string{WindowDaily: "Daily", WindowWeekly: "Weekly", WindowMonthly: "Monthly"}
	for _, q := range quotas {
		title, calendar := windows[q.Window]
		if q.Metric != MetricCostUSD || !calendar || !containsString([]string{"organization", "user", "team", "group", "service_token"}, q.SubjectType) || !reportSubjectVisible(q.SubjectType, q.SubjectID, scope) {
			continue
		}
		ws, we, err := reportQuotaBounds(q.Window, asOf)
		if err != nil {
			continue
		}
		name := title + " spending limit"
		if q.ModelID != "" {
			name += " · " + q.ModelName
		}
		targets = append(targets, reportForecastTarget{name: name, kind: q.SubjectType, subject: q.SubjectID, model: q.ModelID, start: ws, end: we, amountNano: q.Limit})
	}
	section := reporting.Section{ID: reporting.SectionForecastBudgets, Title: "Budgets and spending limits",
		Columns: []reporting.Column{{Key: "budget", Label: "Budget"}, {Key: "status", Label: "Status"}, {Key: "applies_to", Label: "Applies to"}, {Key: "budget_period", Label: "Period"},
			reportFinanceMoney("amount_usd", "Budget"), reportFinanceMoney("spent_usd", "Spent so far"), {Key: "utilization", Label: "Used", Unit: "ratio"},
			reportFinanceMoney("projected_low_usd", "Projected (low)"), reportFinanceMoney("projected_high_usd", "Projected (high)"),
			{Key: "days_until_exhausted", Label: "Days until used up", Unit: "count"}, {Key: "at_risk", Label: "At risk (1 = yes)", Unit: "count"}},
		Rows: []reporting.Row{},
		Notes: []string{"At risk: the high projection reaches " + strconv.FormatFloat(reporting.ForecastAtRiskPercent(d), 'f', -1, 64) + "% of the budget, or the budget is already used up. Days until used up assume the higher of the average and recent daily rates, and are left blank beyond a year. Budgets are for reporting only; spending limits are enforced by the gateway.",
			"Spending limits use UTC calendar windows. Rolling-window limits are not forecast."}}
	if len(targets) == 0 {
		section.Notes = append(section.Notes, "No budgets or cost spending limits apply to this report's audience and period. An administrator can add reporting budgets under Reports.")
	}
	type ranked struct {
		row  reporting.Row
		rank int
	}
	out := []ranked{}
	pct := reporting.ForecastAtRiskPercent(d) / 100
	unavailable := map[string]bool{}
	for _, t := range targets {
		at := asOf
		if t.end.Before(at) {
			at = t.end
		}
		amount := float64(t.amountNano) / 1e9
		values := map[string]*float64{"amount_usd": reportNumber(amount), "spent_usd": nil, "utilization": nil, "projected_low_usd": nil, "projected_high_usd": nil, "days_until_exhausted": nil, "at_risk": nil}
		status, rank := "Unavailable", 4
		switch {
		case len(d.Filters) > 0:
			unavailable["Budgets need all spend in the audience, so they are not compared while filters are on."] = true
		case t.start.Before(r.Start) || t.start.Before(retained):
			unavailable["Some budgets started before this report's period. Choose a period that starts on or before the budget start to compare them."] = true
		default:
			w, err := src.window(ctx, t.start, at, t.kind, t.subject, t.model)
			if err != nil {
				return err
			}
			spent := w.metrics([]string{"cost_usd"})["cost_usd"]
			values["spent_usd"] = spent
			if spent == nil {
				break
			}
			if !w.costsKnown {
				unavailable["Some requests have incomplete pricing, so the forecast uses recorded spend only and may be low."] = true
			}
			remaining := w.remaining(t.amountNano)
			values["utilization"] = reportRatio(*spent, amount)
			from := recentFrom(t.start)
			var recent *float64
			if at.After(from) {
				rw, err := src.window(ctx, from, at, t.kind, t.subject, t.model)
				if err != nil {
					return err
				}
				recent = rw.metrics([]string{"cost_usd"})["cost_usd"]
			}
			p := reportProject(spent, reportDays(at.Sub(t.start)), reportDays(t.end.Sub(t.start)), recent, reportDays(at.Sub(from)))
			values["projected_low_usd"], values["projected_high_usd"] = p.low, p.high
			left := amount - *spent
			if rem := remaining; rem != nil {
				left = *rem
			}
			switch {
			case left <= 0:
				values["days_until_exhausted"] = reportNumber(0)
			case p.rate != nil:
				rate := *p.rate
				if p.recentRate != nil && *p.recentRate > rate {
					rate = *p.recentRate
				}
				// Beyond a year the number means "not at this pace"; leave it
				// blank rather than print six-figure day counts.
				if days := left / rate; rate > 0 && days <= 366 {
					values["days_until_exhausted"] = reportNumber(math.Round(days*10) / 10)
				}
			}
			switch {
			case left <= 0 && (*spent > 0 || amount > 0):
				status, rank = "Over budget", 0
				values["at_risk"] = reportNumber(1)
			case p.high == nil:
				status, rank = "Not enough history", 3
			case *p.high >= amount*pct:
				status, rank = "At risk", 1
				values["at_risk"] = reportNumber(1)
			default:
				status, rank = "On track", 2
				values["at_risk"] = reportNumber(0)
			}
		}
		dims := map[string]string{"budget": t.name, "status": status, "applies_to": s.reportFinanceSubject(ctx, t.kind, t.subject), "budget_period": reportFinancePeriod(t.start, t.end, loc)}
		out = append(out, ranked{reporting.Row{Dimensions: dims, Values: values}, rank})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].rank < out[j].rank })
	for _, o := range out {
		section.Rows = append(section.Rows, o.row)
	}
	notes := []string{}
	for n := range unavailable {
		notes = append(notes, n)
	}
	sort.Strings(notes)
	section.Notes = append(section.Notes, notes...)
	r.Sections = append(r.Sections, section)
	return nil
}

// reportFinancePeriod is a budget's [start, end) for readers: calendar
// dates when both ends are local midnights (end shown inclusive).
func reportFinancePeriod(start, end time.Time, loc *time.Location) string {
	s, e := start.In(loc), end.In(loc)
	midnight := func(t time.Time) bool {
		return t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0
	}
	if midnight(s) && midnight(e) {
		last := e.AddDate(0, 0, -1)
		if last.Equal(s) {
			return s.Format("Jan 2, 2006")
		}
		return s.Format("Jan 2, 2006") + " – " + last.Format("Jan 2, 2006")
	}
	return s.Format("Jan 2, 2006 15:04") + " – " + e.Format("Jan 2, 2006 15:04")
}

// reportFinanceSubject names a budget's subject for readers.
func (s *Store) reportFinanceSubject(ctx context.Context, kind, id string) string {
	tables := map[string][2]string{"user": {"app_user", "Person"}, "team": {"team", "Team"}, "group": {"user_group", "Group"}, "service_token": {"service_token", "Service credential"}}
	t, ok := tables[kind]
	if !ok {
		return "Organization"
	}
	var name string
	err := s.queryRow(ctx, `SELECT name FROM `+t[0]+` WHERE id = ?`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) || strings.TrimSpace(name) == "" {
		return t[1] + " (deleted)"
	}
	if err != nil {
		return t[1]
	}
	return t[1] + ": " + name
}

// reportChargeback adds the allocation table (line items, subtotals, the
// unallocated bucket and a total) and its summary.
func (s *Store) reportChargeback(ctx context.Context, r *reporting.Result, src reportSource) error {
	d := r.Definition
	alloc, line := reporting.ChargebackAllocateBy(d), reporting.ChargebackLineItems(d)
	hide := d.Finance != nil && d.Finance.HideUnallocated
	metrics := reportChargebackMetrics
	totals, _, err := src.totals(ctx, metrics)
	if err != nil {
		return err
	}
	groups, err := src.rows(ctx, []string{alloc}, metrics)
	if err != nil {
		return err
	}
	items := map[string][]reporting.Row{}
	if line != "" {
		rows, err := src.rows(ctx, []string{alloc, line}, metrics)
		if err != nil {
			return err
		}
		for _, row := range rows {
			items[row.Dimensions[alloc]] = append(items[row.Dimensions[alloc]], row)
		}
	}
	byCost := func(rows []reporting.Row, key string) {
		sort.SliceStable(rows, func(i, j int) bool {
			a, b := rows[i].Values["cost_usd"], rows[j].Values["cost_usd"]
			switch {
			case a == nil || b == nil:
				if (a == nil) != (b == nil) {
					return a != nil
				}
			case *a != *b:
				return *a > *b
			}
			return rows[i].Dimensions[key] < rows[j].Dimensions[key]
		})
	}
	byCost(groups, alloc)
	totalCost := totals["cost_usd"]
	share := func(v *float64) *float64 {
		if v == nil || totalCost == nil {
			return nil
		}
		return reportRatio(*v, *totalCost)
	}
	values := func(in map[string]*float64) map[string]*float64 {
		out := map[string]*float64{}
		for _, m := range metrics {
			out[m] = in[m]
		}
		out["share"] = share(in["cost_usd"])
		return out
	}
	what := map[string]string{"cost_center": "cost center", "project": "project", "team": "team"}[alloc]
	cols := reportColumns([]string{alloc}, nil)
	cols = append(cols, reporting.Column{Key: "line_type", Label: "Line"})
	if line != "" {
		cols = append(cols, reportColumns([]string{line}, nil)...)
	}
	cols = append(cols, reportColumns(nil, metrics)...)
	cols = append(cols, reporting.Column{Key: "share", Label: "Share of spend", Unit: "ratio"})
	section := reporting.Section{ID: reporting.SectionChargeback, Title: "Chargeback by " + what, Columns: cols, Rows: []reporting.Row{},
		Notes: []string{"Recorded spend at the prices in effect when each request ran. Line items are grouped by " + strings.ReplaceAll(line, "_", " ") + "; each " + what + " ends with a subtotal, and the last line is the total."}}
	if line == "" {
		section.Notes[0] = "Recorded spend at the prices in effect when each request ran. One line per " + what + "; the last line is the total."
	}
	if alloc == "team" {
		section.Notes = append(section.Notes, "A request from someone in more than one team is listed under each of their teams, so team subtotals can add up to more than the total.")
	}
	var unallocated *reporting.Row
	for _, g := range groups {
		key := g.Dimensions[alloc]
		if key == reportUnknown {
			gg := g
			unallocated = &gg
			continue
		}
		lines := items[key]
		byCost(lines, line)
		for _, it := range lines {
			dims := map[string]string{alloc: key, "line_type": reporting.LineItem, line: it.Dimensions[line]}
			section.Rows = append(section.Rows, reporting.Row{Dimensions: dims, Values: values(it.Values)})
		}
		section.Rows = append(section.Rows, reporting.Row{Dimensions: map[string]string{alloc: key, "line_type": reporting.LineSubtotal}, Values: values(g.Values)})
	}
	total := values(totals)
	unallocatedCost := reportNumber(0)
	if unallocated != nil {
		unallocatedCost = unallocated.Values["cost_usd"]
		if hide {
			for _, m := range metrics {
				a, b := total[m], unallocated.Values[m]
				if a == nil || b == nil {
					total[m] = nil
				} else {
					total[m] = reportNumber(*a - *b)
				}
			}
			total["share"] = share(total["cost_usd"])
			section.Notes = append(section.Notes, "Spend with no "+what+" is left out of this table and its total, as chosen for this report. The summary shows how much.")
		} else {
			section.Rows = append(section.Rows, reporting.Row{Dimensions: map[string]string{alloc: reportUnknown, "line_type": reporting.LineUnallocated}, Values: values(unallocated.Values)})
			section.Notes = append(section.Notes, "Unallocated: spend with no "+what+" recorded on the request.")
		}
	}
	section.Rows = append(section.Rows, reporting.Row{Dimensions: map[string]string{"line_type": reporting.LineTotal}, Values: total})
	if len(groups) == 0 {
		section.Notes = append(section.Notes, "No matching recorded requests in this interval.")
	}
	r.Sections = append(r.Sections, section)

	var allocated, unallocatedShare *float64
	if totalCost != nil && unallocatedCost != nil {
		allocated = reportNumber(*totalCost - *unallocatedCost)
		unallocatedShare = reportRatio(*unallocatedCost, *totalCost)
	}
	r.Sections = append(r.Sections, reporting.Section{ID: reporting.SectionChargebackSummary, Title: "Chargeback summary",
		Columns: []reporting.Column{reportFinanceMoney("total_cost_usd", "Total spend"), reportFinanceMoney("allocated_cost_usd", "Allocated to a "+what), reportFinanceMoney("unallocated_cost_usd", "Unallocated"),
			{Key: "unallocated_ratio", Label: "Unallocated share", Unit: "ratio"}, {Key: "requests", Label: "Requests", Unit: "count"}, {Key: "allocations", Label: "Number of " + what + "s", Unit: "count"}},
		Rows: []reporting.Row{{Dimensions: map[string]string{}, Values: map[string]*float64{"total_cost_usd": totalCost, "allocated_cost_usd": allocated, "unallocated_cost_usd": unallocatedCost,
			"unallocated_ratio": unallocatedShare, "requests": totals["requests"], "allocations": reportNumber(float64(len(groups) - map[bool]int{true: 1, false: 0}[unallocated != nil]))}}},
		Notes: []string{"Total spend counts each request once."}})
	return nil
}
