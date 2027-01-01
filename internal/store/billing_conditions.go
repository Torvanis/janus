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
	// Requests is how many requests the model's price per request was billed
	// for (more than one for a batch, or inputs that were sent one by one),
	// RequestCostNano what that came to and RequestLine the price line.
	Requests        int64  `json:"requests,omitempty"`
	RequestCostNano int64  `json:"request_cost_nanousd,omitempty"`
	RequestLine     string `json:"request_line,omitempty"`
	// Voice is what a real-time voice call was, nil for anything else.
	Voice *VoiceDetail `json:"voice,omitempty"`
}

// VoiceDetail is what is worth knowing about one voice call beyond its
// tokens and cost.
type VoiceDetail struct {
	// CallSeconds is how long the caller was connected.
	CallSeconds float64 `json:"call_seconds"`
	// BilledSeconds is the session length a duration-billed model charges
	// for, and SecondsFrom who measured it: VoiceSecondsProvider for the
	// provider's own closing total, VoiceSecondsJanus for Janus's clock
	// (the provider went away without one).
	BilledSeconds float64 `json:"billed_seconds,omitempty"`
	SecondsFrom   string  `json:"seconds_from,omitempty"`
	// Responses is how many answers the provider reported usage for, and
	// Unreported how many it began without ever reporting it. Their tokens
	// are missing from the call, never guessed.
	Responses  int `json:"responses,omitempty"`
	Unreported int `json:"unreported,omitempty"`
	// Messages are the text messages of a call that the provider bills by
	// themselves (price_item_nanousd@kind=text_message), with what they
	// cost. MessagesUnpriced is set when Janus has no price for them.
	Messages         int   `json:"messages,omitempty"`
	MessagesCostNano int64 `json:"messages_cost_nanousd,omitempty"`
	MessagesUnpriced bool  `json:"messages_unpriced,omitempty"`
	// UnreportedTools is set when tools that run at the provider were on,
	// and the provider does not say whether it used them.
	UnreportedTools bool `json:"unreported_tools,omitempty"`
	// Transcription is the work of the speech recognition models that
	// wrote down what the caller said. Its cost is part of the call's; its
	// tokens are not, because another model used them.
	Transcription []VoiceTranscription `json:"transcription,omitempty"`
}

// Who measured VoiceDetail.BilledSeconds.
const (
	VoiceSecondsProvider = "provider"
	VoiceSecondsJanus    = "janus"
)

// VoiceTranscription is one transcription model's work in a call.
type VoiceTranscription struct {
	Model     string  `json:"model"`
	TokensIn  int64   `json:"tokens_in,omitempty"`
	TokensOut int64   `json:"tokens_out,omitempty"`
	Seconds   float64 `json:"seconds,omitempty"`
	CostNano  int64   `json:"cost_nanousd"`
	// Unpriced is set when Janus has no price for the model.
	Unpriced bool `json:"unpriced,omitempty"`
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
