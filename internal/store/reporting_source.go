package store

import (
	"context"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// reportSource is one period's matching requests as the report sections
// read them. Two implementations exist:
//
//   - reportFactSource: every matching request loaded into Go (the raw
//     engine; exact, bounded by reportMaxRows);
//   - planSource: the query planner, which answers each question with SQL
//     GROUP BY over the hourly cube for whole hours plus the raw log for the
//     rest, and merges the partial aggregates in Go.
//
// Both must render byte-identical results except for percentile metrics,
// which the planner estimates from histograms (marked in Approx).
type reportSource interface {
	// count is the number of matching requests (Result.SourceRows).
	count(ctx context.Context) (int64, error)
	// totals renders metrics over every matching request.
	totals(ctx context.Context, metrics []string) (map[string]*float64, map[string]reporting.Approx, error)
	// rows groups by dims, exactly like reportAggregate.
	rows(ctx context.Context, dims, metrics []string) ([]reporting.Row, error)
	// rowsTop is rows capped to the n largest groups by metric plus one
	// exact "Other" row (see reporting_topn.go).
	rowsTop(ctx context.Context, dims, metrics []string, n int, metric string) ([]reporting.Row, *reporting.TopNInfo, error)
	// baseline renders, for each row of a table grouped by dims in the
	// current period, this (baseline) source's values of the same group
	// (shift maps baseline calendar labels onto the current period); see
	// reporting_rowcompare.go. unmatched reports baseline groups no row
	// shows.
	baseline(ctx context.Context, dims, metrics []string, rows []reporting.Row, shift func(dim, v string) string) (vals []map[string]*float64, approx []map[string]reporting.Approx, unmatched bool, err error)
	// warnings lists the fact warnings in first-occurrence order.
	warnings(ctx context.Context) ([]string, error)
	// quality returns the per-request quality counters.
	quality(ctx context.Context) (reportQualityCounts, error)
	// users returns the distinct non-empty user ids.
	users(ctx context.Context) (map[string]bool, error)
	// window narrows to [from, to) and one policy/budget subject.
	window(ctx context.Context, from, to time.Time, kind, id, modelID string) (reportWindow, error)
}

// reportQualityCounts are per-request counters for data quality, cost
// coverage and the discount scenario.
type reportQualityCounts struct {
	groupsUnknown, classUnknown, incomplete            float64
	priced, knownFree, unpriced, disabled, costUnknown float64
	// costStatusUnknown counts cost_status "unknown" only; costUnknown
	// is every status outside the four known ones.
	costStatusUnknown float64
	earliest          time.Time
}

// costsKnown reports every request is priced or known free.
func (q reportQualityCounts) costsKnown() bool {
	return q.unpriced == 0 && q.disabled == 0 && q.costUnknown == 0
}

// reportWindow is a narrowed set of requests (quota window, budget period).
type reportWindow struct {
	n          int64
	costsKnown bool
	metrics    func(metrics []string) map[string]*float64
	// approx marks the metrics that are histogram estimates (nil: every
	// value is exact).
	approx func(metrics []string) map[string]reporting.Approx
	// remaining renders amount minus the recorded spend (nil on overflow).
	remaining func(amount int64) *float64
}

func reportRequestCount(facts []*reportFact) int64 {
	var n int64
	for _, f := range facts {
		if !IsInternalClientApp(f.e.ClientApp) {
			n++
		}
	}
	return n
}

// reportFactSource is the raw engine: facts already loaded and filtered.
type reportFactSource struct {
	facts []*reportFact
	loc   *time.Location
}

func (f reportFactSource) count(context.Context) (int64, error) {
	return reportRequestCount(f.facts), nil
}

func (f reportFactSource) totals(_ context.Context, metrics []string) (map[string]*float64, map[string]reporting.Approx, error) {
	return reportMetrics(f.facts, metrics), nil, nil
}

func (f reportFactSource) rows(_ context.Context, dims, metrics []string) ([]reporting.Row, error) {
	return reportAggregate(f.facts, dims, metrics, f.loc)
}

func (f reportFactSource) warnings(context.Context) ([]string, error) {
	return reportFactWarnings(f.facts), nil
}

func (f reportFactSource) quality(context.Context) (reportQualityCounts, error) {
	var q reportQualityCounts
	for _, x := range f.facts {
		if q.earliest.IsZero() || x.e.CreatedAt.Before(q.earliest) {
			q.earliest = x.e.CreatedAt
		}
		if IsInternalClientApp(x.e.ClientApp) {
			continue // these are counts of requests
		}
		if !x.groupsKnown {
			q.groupsUnknown++
		}
		if !x.classificationKnown {
			q.classUnknown++
		}
		if x.e.HTTPStatus == 0 {
			q.incomplete++
		}
		switch x.costStatus {
		case "priced":
			q.priced++
		case "known_free":
			q.knownFree++
		case "unpriced":
			q.unpriced++
		case "disabled":
			q.disabled++
		default:
			q.costUnknown++
		}
		if x.costStatus == "unknown" {
			q.costStatusUnknown++
		}
	}
	return q, nil
}

func (f reportFactSource) users(context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	for _, x := range f.facts {
		if x.e.UserID != "" && !IsInternalClientApp(x.e.ClientApp) {
			out[x.e.UserID] = true
		}
	}
	return out, nil
}

func (f reportFactSource) window(_ context.Context, from, to time.Time, kind, id, modelID string) (reportWindow, error) {
	matching := []*reportFact{}
	for _, x := range f.facts {
		if !x.e.CreatedAt.Before(from) && x.e.CreatedAt.Before(to) && reportSubjectMatches(x, kind, id) && (modelID == "" || modelID == x.e.ModelID) {
			matching = append(matching, x)
		}
	}
	return reportWindow{
		n:          reportRequestCount(matching),
		costsKnown: reportCostsKnown(matching),
		metrics:    func(m []string) map[string]*float64 { return reportMetrics(matching, m) },
		remaining:  func(amount int64) *float64 { return reportBudgetRemaining(amount, matching) },
	}, nil
}
