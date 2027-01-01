package store

import (
	"context"
	"sort"

	"github.com/torvanis/janus/internal/reporting"
)

// Groups cap (Definition.TopN): a table keeps its N largest groups and
// combines every other group into one "Other" row.
//
// The Other row is computed from the engines' mergeable aggregates, never
// from rendered values:
//   - additive metrics (requests, tokens, cost, errors, denials, blocks,
//     fallbacks, estimated/unpriced requests) are the exact sums of the rows
//     it replaces;
//   - distinct users (active_users) is the exact size of the union of the
//     replaced groups' user sets (not a sum and not an estimate);
//   - rates (success_rate, cache_hit_rate) are recomputed exactly from the
//     summed numerators and denominators;
//   - percentiles are recomputed over the combined requests: exact on the raw
//     engine, histogram estimates (marked in Approx) on the planner, exactly
//     like any other row.
//
// For overlapping dimensions (team, group) a request in two replaced groups
// counts once per group, exactly as it does in the rows themselves, so
// Other + kept rows always equals the sum of the uncapped rows.
//
// Without TopN the engines keep their hard group cap (too_large error).

// reportGroupRows renders one grouped table, applying the definition's TopN
// cap for table when one is set.
func reportGroupRows(ctx context.Context, src reportSource, d reporting.Definition, table string, dims, metrics []string) ([]reporting.Row, *reporting.TopNInfo, error) {
	n, metric := reporting.TopNFor(d, table, metrics)
	if n <= 0 || len(dims) == 0 {
		rows, err := src.rows(ctx, dims, metrics)
		return rows, nil, err
	}
	return src.rowsTop(ctx, dims, metrics, n, metric)
}

// reportRankTop returns the indices of the n largest rows by metric
// (descending; null values rank last; ties keep the table's order) and the
// remaining indices in table order.
func reportRankTop(rows []reporting.Row, n int, metric string) (top, rest []int) {
	idx := make([]int, len(rows))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		va, vb := rows[idx[a]].Values[metric], rows[idx[b]].Values[metric]
		switch {
		case va == nil || vb == nil:
			return va != nil && vb == nil
		default:
			return *va > *vb
		}
	})
	if n > len(idx) {
		n = len(idx)
	}
	top = append([]int(nil), idx[:n]...)
	kept := make(map[int]bool, n)
	for _, i := range top {
		kept[i] = true
	}
	for i := range rows {
		if !kept[i] {
			rest = append(rest, i)
		}
	}
	return top, rest
}

// reportOtherDims is the Other row's dimension map.
func reportOtherDims(dims []string) map[string]string {
	out := make(map[string]string, len(dims))
	for _, d := range dims {
		out[d] = reporting.OtherValue
	}
	return out
}

// reportCapRows applies the cap to rendered rows; other renders the Other
// row's values from the replaced rows' indices.
func reportCapRows(rows []reporting.Row, dims []string, n int, metric string, other func(rest []int) reporting.Row) ([]reporting.Row, *reporting.TopNInfo) {
	info := &reporting.TopNInfo{N: n, Metric: metric, Groups: len(rows)}
	if len(rows) <= n {
		return rows, info
	}
	top, rest := reportRankTop(rows, n, metric)
	out := make([]reporting.Row, 0, n+1)
	for _, i := range top {
		out = append(out, rows[i])
	}
	o := other(rest)
	o.Dimensions = reportOtherDims(dims)
	o.Other = true
	out = append(out, o)
	info.OtherGroups = len(rest)
	return out, info
}

func (f reportFactSource) rowsTop(_ context.Context, dims, metrics []string, n int, metric string) ([]reporting.Row, *reporting.TopNInfo, error) {
	buckets, err := reportBuckets(reportFactsFor(f.facts, metrics), dims, f.loc)
	if err != nil {
		return nil, nil, err
	}
	rows := make([]reporting.Row, len(buckets))
	for i, b := range buckets {
		rows[i] = reporting.Row{Dimensions: b.dims, Values: reportMetrics(b.facts, metrics)}
	}
	out, info := reportCapRows(rows, dims, n, metric, func(rest []int) reporting.Row {
		var tail []*reportFact
		for _, i := range rest {
			tail = append(tail, buckets[i].facts...)
		}
		return reporting.Row{Values: reportMetrics(tail, metrics)}
	})
	return out, info, nil
}

func (ps *planSource) rowsTop(ctx context.Context, dims, metrics []string, n int, metric string) ([]reporting.Row, *reporting.TopNInfo, error) {
	buckets, err := ps.bucketsFor(ctx, dims, metrics)
	if err != nil {
		return nil, nil, err
	}
	rows := planRenderRows(buckets, metrics)
	out, info := reportCapRows(rows, dims, n, metric, func(rest []int) reporting.Row {
		var agg planAgg
		if reportWantsUsers(metrics) {
			agg.users = map[string]bool{}
		}
		for _, i := range rest {
			agg.merge(&buckets[i].agg)
		}
		vals, approx := agg.metrics(metrics)
		return reporting.Row{Values: vals, Approx: approx}
	})
	return out, info, nil
}
