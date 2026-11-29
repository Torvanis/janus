package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/torvanis/janus/internal/reporting"
)

// ReportParameterError is a run-time parameter value the runner may not use
// (unknown model, bad period, missing value). Message is safe to show.
type ReportParameterError struct{ Message string }

func (e *ReportParameterError) Error() string { return e.Message }

// ResolveReportParameters applies a runner's parameter values to a saved
// definition and checks them against the runner's live access:
//
//   - the team must be one the runner may report on (ResolveReportScope of
//     the resulting definition; ErrReportScopeDenied otherwise);
//   - each model must be a catalog model (id or name) or appear in the
//     runner's own report data over the longest options window;
//   - the period must be valid (and fit exact precision).
//
// The values never widen what the runner can see: the run is still scoped
// to the runner exactly like any other run.
func (s *Store) ResolveReportParameters(ctx context.Context, userID string, saved reporting.Definition, v reporting.ParameterValues) (reporting.Definition, error) {
	d, err := reporting.ApplyParameters(saved, v)
	if err != nil {
		return saved, &ReportParameterError{Message: reportParameterMessage(err)}
	}
	if _, err := s.ResolveReportScope(ctx, userID, d); err != nil {
		// Unknown and forbidden teams look the same to the runner.
		return saved, ErrReportScopeDenied
	}
	if reporting.HasParameter(saved, reporting.ParameterModel) {
		for _, m := range d.Filters["model"] {
			ok, err := s.reportModelKnown(ctx, userID, d, m)
			if err != nil {
				return saved, err
			}
			if !ok {
				return saved, &ReportParameterError{Message: fmt.Sprintf("Model %q is not in the catalog or in your report data.", m)}
			}
		}
	}
	return d, nil
}

// ErrReportScopeDenied: the runner may not report on the chosen scope.
var ErrReportScopeDenied = errors.New("report scope denied")

func reportParameterMessage(err error) string {
	msg := strings.TrimSuffix(err.Error(), ".")
	if msg == "" {
		return "Invalid report parameters."
	}
	return strings.ToUpper(msg[:1]) + msg[1:] + "."
}

// reportModelKnown reports whether m names a catalog model or a model in
// the runner's own report data.
func (s *Store) reportModelKnown(ctx context.Context, userID string, d reporting.Definition, m string) (bool, error) {
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM model WHERE id=? OR name=?`, m, m).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	q := m
	if len(q) > ReportOptionsMaxQuery {
		q = q[:ReportOptionsMaxQuery]
	}
	opts, err := s.ReportFilterOptions(ctx, userID, d, ReportOptionsRequest{Days: ReportOptionsMaxDays, Limit: ReportOptionsMaxLimit, Q: q, Dimensions: []string{"model"}})
	if err != nil {
		return false, err
	}
	for _, o := range opts.Dimensions["model"] {
		if o.ID == m {
			return true, nil
		}
	}
	return false, nil
}
