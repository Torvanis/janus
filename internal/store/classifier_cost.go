package store

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/torvanis/janus/internal/reporting"
)

// Classifier runs.
//
// Janus calls models for itself: Security Gateway checks, Auto-routing,
// Usage insights labels and capability probes. Each call is a usage event of
// its own with an internal client app. It is never a request: it is left out
// of every request count, success rate and speed, and is counted in a line of
// its own (classifier_runs, classifier_cost_nanousd).
//
// SettingClassifierCost says who a run's cost belongs to. In the default,
// "separate", nobody: the event names the classifier and no caller. In
// "request" the run of a request carries the caller, team, token and model of
// that request, so its cost is in their figures and their spending limits;
// run_model_id and run_model_name then keep which classifier ran. Either way
// the event is written once, so the total of the organization is the same,
// and a change of the setting never touches an event already written.

// Values of SettingClassifierCost.
const (
	SettingClassifierCost  = "classifier_cost"
	ClassifierCostSeparate = "separate"
	ClassifierCostRequest  = "request"
)

// InternalInsightsClientApp marks the calls Usage insights makes to label a
// request.
const InternalInsightsClientApp = "janus-usage-insights"

// internalAppsSQL lists the client apps of the gateway's own calls. No caller
// can send one of these names (clientAppName).
const internalAppsSQL = "('" + InternalClientApp + "','" + InternalRoutingClientApp + "','" + InternalProbeClientApp + "','" + InternalInsightsClientApp + "')"

// IsInternalClientApp reports whether an event is a call Janus made for
// itself.
func IsInternalClientApp(app string) bool {
	switch app {
	case InternalClientApp, InternalRoutingClientApp, InternalProbeClientApp, InternalInsightsClientApp:
		return true
	}
	return false
}

// runSQL is true for a classifier run; col is the client_app column.
func runSQL(col string) string { return col + " IN " + internalAppsSQL }

// ranModelID and ranModelName are the model that answered: for a run whose
// cost is on a request, the classifier and not the request's model.
const (
	ranModelID   = "CASE WHEN run_model_id <> '' THEN run_model_id ELSE model_id END"
	ranModelName = "CASE WHEN run_model_id <> '' THEN run_model_name ELSE model_name END"
)

// runsAsRunsSQL moves classifier runs that were rolled up as requests to the
// columns for runs. The hourly sums that belong to nobody are Janus's own
// calls: every request has a person or a service token. It adds, because the
// previous release may fold more runs into a row that is already right.
const runsAsRunsSQL = `UPDATE usage_rollup SET run_count = run_count + request_count, run_cost_nanousd = cost_nanousd, request_count = 0, error_count = 0
	WHERE user_id = '' AND service_token_id = '' AND token_id = '' AND (request_count <> 0 OR error_count <> 0)`

// Three migrations keep which classifier ran when its cost was put on the
// request (usageRunModelMigration), give the hourly sums columns for runs
// (rollupRunsMigration) and fill those (classifierCostMigration). They are
// apart so that none locks two tables, or a table while it rewrites rows.
var (
	rollupRunsMigration = migration{name: "0114_usage_rollup_runs", stmt: []string{
		`ALTER TABLE usage_rollup ADD COLUMN run_count BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE usage_rollup ADD COLUMN run_cost_nanousd BIGINT NOT NULL DEFAULT 0`,
	}, down: []string{
		`ALTER TABLE usage_rollup DROP COLUMN run_cost_nanousd`,
		`ALTER TABLE usage_rollup DROP COLUMN run_count`,
	}}
	usageRunModelMigration = migration{name: "0116_usage_run_model", stmt: []string{
		`ALTER TABLE usage_event ADD COLUMN run_model_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE usage_event ADD COLUMN run_model_name TEXT NOT NULL DEFAULT ''`,
	}, down: []string{
		`ALTER TABLE usage_event DROP COLUMN run_model_name`,
		`ALTER TABLE usage_event DROP COLUMN run_model_id`,
	}}
	classifierCostMigration = migration{name: "0118_classifier_cost", stmt: []string{
		runsAsRunsSQL,
	}, down: []string{
		`UPDATE usage_rollup SET request_count = request_count + run_count, run_count = 0, run_cost_nanousd = 0`,
	}}
)

// ClassifierCostMode returns who the cost of a classifier run belongs to.
func (s *Store) ClassifierCostMode(ctx context.Context) (string, error) {
	v, _, err := s.systemSetting(ctx, SettingClassifierCost)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}
	if v == ClassifierCostRequest {
		return v, nil
	}
	return ClassifierCostSeparate, nil
}

// SetClassifierCostMode stores the choice; it applies to new requests.
func (s *Store) SetClassifierCostMode(ctx context.Context, mode string) error {
	if mode != ClassifierCostSeparate && mode != ClassifierCostRequest {
		return &ValidationError{Field: "mode", Message: "Choose separate or request"}
	}
	return s.putSystemSetting(ctx, SettingClassifierCost, mode)
}

// RequestClassifierCost is what the classifier runs of one request cost.
type RequestClassifierCost struct {
	Runs     int   `json:"runs"`
	CostNano int64 `json:"cost_nanousd"`
	// OnRequest is the part that is in the caller's own figures.
	OnRequestNano int64 `json:"on_request_nanousd"`
}

// ClassifierCostOfRequest sums the runs a request caused: security checks,
// Auto-routing decisions and Usage insights labels.
func (s *Store) ClassifierCostOfRequest(ctx context.Context, requestID string) (RequestClassifierCost, error) {
	var c RequestClassifierCost
	if requestID == "" {
		return c, nil
	}
	err := s.queryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(cost_nanousd),0), COALESCE(SUM(CASE WHEN run_model_id <> '' THEN cost_nanousd ELSE 0 END),0)
		FROM usage_event WHERE request_id = ? AND `+runSQL("client_app")+` AND modality = 'classification'`, requestID).Scan(&c.Runs, &c.CostNano, &c.OnRequestNano)
	return c, err
}

// ChargedRuns are the classifier runs whose cost was added to the requests of
// one person ("Add to the request").
type ChargedRuns struct {
	Runs     int64 `json:"runs"`
	CostNano int64 `json:"cost_nanousd"`
	// The part that belongs to no request in the log: the check of what a
	// chat's tools brought in, or a run just outside the range of its request.
	UnlistedRuns     int64 `json:"unlisted_runs"`
	UnlistedCostNano int64 `json:"unlisted_cost_nanousd"`
}

// chargedRunSQL is true for a run whose cost was added to a request, whatever
// the setting is now.
var chargedRunSQL = "run_model_id <> '' AND " + runSQL("client_app")

// owner is the filter without what narrows the log to some of the requests:
// whose they are, and when.
func (f RequestFilter) owner() RequestFilter {
	return RequestFilter{UserID: f.UserID, ServiceTokenID: f.ServiceTokenID, TeamIDs: f.TeamIDs, TokenID: f.TokenID, Principal: f.Principal, Start: f.Start, End: f.End, IncludeInternal: true}
}

// Narrowed reports whether the filter leaves out some of the requests of its
// owner and range.
func (f RequestFilter) Narrowed() bool {
	return f.Model != "" || f.ModelKey != "" || f.Modality != "" || f.Status != "" || f.Accounting != "" || f.RequestID != "" || f.VoiceCallID != "" ||
		f.Source != "" || f.Classified != "" || f.TokensInGT != nil || f.TokensInLT != nil || f.TokensOutGT != nil || f.TokensOutLT != nil
}

// ChargedRuns sums the runs added to the requests of the filter's owner in its
// range. The unlisted part is left out of a narrowed log, which has no place
// for it.
func (s *Store) ChargedRuns(ctx context.Context, f RequestFilter) (ChargedRuns, error) {
	var c ChargedRuns
	scope, args := f.owner().clause()
	sum := `SELECT COUNT(*), COALESCE(SUM(cost_nanousd),0) FROM usage_event WHERE ` + scope + ` AND ` + chargedRunSQL
	if err := s.queryRow(ctx, sum, args...).Scan(&c.Runs, &c.CostNano); err != nil {
		return c, fmt.Errorf("sum classifier runs: %w", err)
	}
	if c.Runs == 0 || f.Narrowed() {
		return c, nil
	}
	err := s.queryRow(ctx, sum+` AND NOT EXISTS (SELECT 1 FROM usage_event q WHERE q.request_id = usage_event.request_id AND q.request_id <> '' AND NOT (`+
		runSQL("q.client_app")+`) AND `+scope+`)`, append(slices.Clone(args), args...)...).Scan(&c.UnlistedRuns, &c.UnlistedCostNano)
	if err != nil {
		return c, fmt.Errorf("sum classifier runs without a request: %w", err)
	}
	return c, nil
}

// AttachClassifierCost puts the runs of each request on its event. A client may
// use a request ID again: then they stand on the first of those requests, so
// that nothing is shown twice.
func (s *Store) AttachClassifierCost(ctx context.Context, f RequestFilter, events []*UsageEvent) error {
	ids := make([]any, 0, len(events))
	for _, e := range events {
		if e.RequestID != "" {
			ids = append(ids, e.RequestID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	scope, args := f.owner().clause()
	where := ` FROM usage_event WHERE ` + scope + ` AND request_id IN (` + placeholders(len(ids)) + `) AND `
	args = append(args, ids...)
	runs := map[string]ChargedRuns{}
	err := s.eachRow(ctx, `SELECT request_id, COUNT(*), COALESCE(SUM(cost_nanousd),0)`+where+chargedRunSQL+` GROUP BY request_id`, args, func(scan func(...any) error) error {
		var id string
		var c ChargedRuns
		err := scan(&id, &c.Runs, &c.CostNano)
		runs[id] = c
		return err
	})
	if err != nil || len(runs) == 0 {
		return err
	}
	first := map[string]string{}
	err = s.eachRow(ctx, `SELECT request_id, id`+where+`NOT (`+runSQL("client_app")+`) ORDER BY created_at, id`, args, func(scan func(...any) error) error {
		var request, id string
		err := scan(&request, &id)
		if first[request] == "" {
			first[request] = id
		}
		return err
	})
	if err != nil {
		return err
	}
	for _, e := range events {
		if first[e.RequestID] == e.ID {
			e.ClassifierRuns, e.ClassifierCostNano = runs[e.RequestID].Runs, runs[e.RequestID].CostNano
		}
	}
	return nil
}

func (s *Store) eachRow(ctx context.Context, query string, args []any, read func(scan func(...any) error) error) error {
	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := read(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}

// PlanProbes counts the calls that measured a person's own plan. They are
// Janus's own calls and carry the person's name, but no classifier ran and
// nobody was charged.
func (s *Store) PlanProbes(ctx context.Context, f RequestFilter) (n int64, err error) {
	scope, args := f.owner().clause()
	err = s.queryRow(ctx, `SELECT COUNT(*) FROM usage_event WHERE `+scope+` AND run_model_id = '' AND `+runSQL("client_app"), args...).Scan(&n)
	return n, err
}

// Report metrics that are not in the catalog: the tokens of classifier runs,
// which a token quota does not count.
const (
	reportRunTokensIn  = "classifier_tokens_in"
	reportRunTokensOut = "classifier_tokens_out"
)

// reportRunsMatter reports whether a table of these metrics shows anything of
// a classifier run. If not, a group made of runs alone is left out: it would
// be a line of zeros.
func reportRunsMatter(metrics []string) bool {
	for _, m := range metrics {
		switch m {
		case "cost_usd", "tokens_in", "tokens_out", "tokens_cached", "cache_hit_rate", "classifier_runs", "classifier_cost_usd":
			return true
		}
	}
	return false
}

// reportFactsFor leaves the runs out where they do not matter.
func reportFactsFor(facts []*reportFact, metrics []string) []*reportFact {
	if reportRunsMatter(metrics) {
		return facts
	}
	out := make([]*reportFact, 0, len(facts))
	for _, f := range facts {
		if !IsInternalClientApp(f.e.ClientApp) {
			out = append(out, f)
		}
	}
	return out
}

// reportClassifierRuns adds the line for the runs of the report, when there
// are any.
func reportClassifierRuns(ctx context.Context, r *reporting.Result, src reportSource) error {
	v, _, err := src.totals(ctx, []string{"classifier_runs", "classifier_cost_usd"})
	if err != nil {
		return err
	}
	if n := v["classifier_runs"]; n == nil || *n == 0 {
		return nil
	}
	sec := reportStatSection("classifier_runs", "Classifier runs", v,
		"Models Janus called for itself, such as security checks, Auto-routing and Usage insights. Their cost is part of the recorded cost of this report. They are not counted as requests and do not change the success rate or the speed.")
	sec.Columns = reportColumns(nil, []string{"classifier_runs", "classifier_cost_usd"})
	r.Sections = append(r.Sections, sec)
	return nil
}
