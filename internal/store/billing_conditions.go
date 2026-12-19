package store

import (
	"context"
	"encoding/json"

	"github.com/torvanis/janus/internal/usage"
)

// Billing conditions and the per-request billing detail.
//
// An upstream may carry administrator-set billing conditions (tier=spot,
// tier=private, geo=us: how that account is billed when the provider's
// response cannot say so); a model may override them per name (stored in
// its metadata_json, no column). The proxy hands them to billing as
// UsageEvent.BillingConditions, where a tier or location the response
// reports wins. usage_event.billing_detail records what was billed when it
// is more than plain text tokens: the audio/image/video slices and their
// rates, the conditions in force and where each came from, and searches.
var billingConditionsMigration = migration{name: "0107_billing_conditions", stmt: []string{
	`ALTER TABLE upstream ADD COLUMN billing_conditions TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE usage_event ADD COLUMN billing_detail TEXT NOT NULL DEFAULT ''`,
}, down: []string{
	`ALTER TABLE usage_event DROP COLUMN billing_detail`,
	`ALTER TABLE upstream DROP COLUMN billing_conditions`,
}}

// Where a billing condition in force came from (BillingDetail.ConditionSources).
const (
	ConditionFromResponse = "response"
	ConditionFromUpstream = "upstream"
	ConditionFromModel    = "model"
)

// BillingDetail is what a request was billed for, beyond its token totals:
// stored as JSON in usage_event.billing_detail and shown in the request
// log. Nil for a request billed as plain text tokens with no condition.
type BillingDetail struct {
	// Conditions are the billing conditions in force (tier, geo), and
	// ConditionSources where each came from (ConditionFrom*).
	Conditions       map[string]string `json:"conditions,omitempty"`
	ConditionSources map[string]string `json:"condition_sources,omitempty"`
	// Tokens are the priced parts of the token bill: each modality and
	// direction with its tokens, rate and line. Empty when the provider
	// quoted the call's cost.
	Tokens []usage.TokenCharge `json:"tokens,omitempty"`
	// Searches is how many hosted web searches (or grounding queries) the
	// response reports. SearchCostNano is what they cost and SearchLine
	// the price line that priced them; "provider" when the provider's
	// built-in per-search fee priced them, "" when nothing did.
	Searches       int64  `json:"searches,omitempty"`
	SearchCostNano int64  `json:"search_cost_nanousd,omitempty"`
	SearchLine     string `json:"search_line,omitempty"`
}

// SearchLineProvider is BillingDetail.SearchLine when the provider's own
// published per-search fee priced the searches (no price line set).
const SearchLineProvider = "provider"

// billingDetailText is the stored form ("" when nil).
func billingDetailText(d *BillingDetail) string {
	if d == nil {
		return ""
	}
	b, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	return string(b)
}

// readBillingDetail parses the stored form; anything unreadable is nil.
func readBillingDetail(s string) *BillingDetail {
	if s == "" {
		return nil
	}
	var d BillingDetail
	if json.Unmarshal([]byte(s), &d) != nil {
		return nil
	}
	return &d
}

// SetUpstreamBillingConditions replaces an upstream's billing conditions
// (validated with usage.CleanBillingConditions; nil clears them).
func (s *Store) SetUpstreamBillingConditions(ctx context.Context, id string, conds map[string]string) error {
	clean, err := usage.CleanBillingConditions(conds)
	if err != nil {
		return &ValidationError{Field: "billing_conditions", Message: err.Error()}
	}
	return s.execOne(ctx, `UPDATE upstream SET billing_conditions = ? WHERE id = ? AND deleted_at = ''`, usage.FormatConditions(clean), id)
}
