package httpapi

import (
	"context"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// stampBillingConditions sets the billing conditions an administrator gave
// the model's upstream and the model itself (the model's win per
// condition) on the event, before the response is read: a tier or location
// the response reports wins over both (applyUsageMetered). A failed
// upstream read leaves only the model's conditions: billing must not make
// a healthy request fail.
func (s *Server) stampBillingConditions(ctx context.Context, event *store.UsageEvent, model *store.Model) {
	event.BillingConditions, event.BillingConditionSources = nil, nil
	set := func(conds map[string]string, source string) {
		for k, v := range conds {
			if event.BillingConditions == nil {
				event.BillingConditions, event.BillingConditionSources = map[string]string{}, map[string]string{}
			}
			event.BillingConditions[k], event.BillingConditionSources[k] = v, source
		}
	}
	event.SearchFeeNano = 0
	if up, err := s.cachedUpstreamByID(ctx, model.UpstreamID); err == nil && up != nil {
		event.SearchFeeNano, _ = adapter.WebSearchFeeNano(up.BaseURL)
		set(up.BillingConditions, store.ConditionFromUpstream)
	}
	set(model.BillingConditions, store.ConditionFromModel)
}

// searchCost is what the hosted web searches a response reports cost: the
// model's price_ksearch_nanousd line for the request's conditions when it
// has one, else the provider's published per-search fee the adapter
// computed (ToolFeeNano: Anthropic web search, Gemini grounding), else the
// fee the event's provider is known by (fee per search: OpenAI, xAI), else
// nothing (line "": the request log says that no price is set). The line
// replaces the built-in fee, never adds to it.
func searchCost(extracted adapter.Usage, rates usage.Rates, conds map[string]string, fee int64) (searches, nano int64, line string) {
	searches = extracted.ToolCalls[adapter.ToolWebSearch]
	if searches > 0 {
		unit := usage.UnitUse{Base: usage.LineSearches, Quantity: float64(searches), Source: usage.MeasureResponse}
		if n, key, ok := rates.PriceUnit(unit.WithConditions(conds)); ok {
			return searches, n, key
		}
	}
	if extracted.ToolFeeNano > 0 {
		return searches, extracted.ToolFeeNano, store.SearchLineProvider
	}
	if searches > 0 && fee > 0 {
		return searches, searches * fee, store.SearchLineProvider
	}
	return searches, 0, ""
}

// billingDetail is what the request log shows a request was billed for,
// when there is more to say than its token totals: the audio, image and
// video slices with their rates, the conditions in force (and where each
// came from), and searches. charges are the token parts TokenPriceDetail
// priced (nil for a quoted cost). Nil when there is nothing more.
func billingDetail(event *store.UsageEvent, extracted adapter.Usage, counts usage.TokenCounts, charges []usage.TokenCharge, searches, searchNano int64, searchLine string) *store.BillingDetail {
	if len(counts.Modalities) == 0 && len(event.BillingConditions) == 0 && searches == 0 {
		return nil
	}
	d := &store.BillingDetail{Searches: searches, SearchCostNano: searchNano, SearchLine: searchLine, Tokens: charges}
	if len(event.BillingConditions) > 0 {
		d.Conditions = event.BillingConditions
		d.ConditionSources = make(map[string]string, len(event.BillingConditions))
		for k := range event.BillingConditions {
			source := event.BillingConditionSources[k]
			if _, said := extracted.BillingConditions[k]; said || source == "" {
				source = store.ConditionFromResponse
			}
			d.ConditionSources[k] = source
		}
	}
	return d
}
