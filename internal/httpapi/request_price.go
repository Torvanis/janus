package httpapi

import (
	"strings"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// The price per request (price_request_nanousd).
//
// It is billed once for every request the provider answered, beside what else
// the request costs. These are not billed: a request Janus refused, a failed
// try at a pool's member, an error of the provider, a request given up before
// the answer began, reading or following a job, and counting tokens. A reply
// that was stopped or broke off is, as its tokens are. A job Janus follows is
// billed when it finishes, with its video. In a batch every answered line is a
// request, at the batch price. Embeddings that Janus sends one input at a time
// are as many requests: the provider answers, and bills, each of them.
//
// A cost the provider quotes is the whole bill, as for every other price.

// priceRequest adds the price per request to an event that was priced for
// everything else.
func (s *Server) priceRequest(event *store.UsageEvent, rates usage.Rates) {
	switch {
	case event.AccountingMode == usage.AccountingNone, event.AccountingMode == usage.AccountingUpstreamCost,
		event.StatusCheck, event.BilledOnResult, s.Config.LocalOnly:
		return
	}
	if nano, line, ok := requestPrice(event, rates); ok {
		noteRequestPrice(event, max(1, event.ProviderCalls), nano, line)
	}
}

// requestPrice is what an event's requests cost at the model's price per
// request, ok false when it has none.
func requestPrice(event *store.UsageEvent, rates usage.Rates) (nano int64, line string, ok bool) {
	if countsTokens(event.EndpointPath) {
		return 0, "", false
	}
	return rates.RequestPrice(event.ProviderCalls, event.BillingConditions)
}

func pricedPerRequest(event *store.UsageEvent, rates usage.Rates) bool {
	_, _, ok := requestPrice(event, rates)
	return ok
}

// noteRequestPrice puts the price of n requests on the event. A model priced
// by the request alone is priced (at 0: free) whatever else was measured.
func noteRequestPrice(event *store.UsageEvent, n, nano int64, line string) {
	unpriced := event.AccountingMode == usage.AccountingMeasuredUnpriced
	if unpriced {
		event.AccountingMode = usage.AccountingMeasured
	}
	if nano == 0 {
		return
	}
	event.CostNano += nano
	if event.BillingDetail == nil {
		event.BillingDetail = &store.BillingDetail{}
	}
	event.BillingDetail.Requests, event.BillingDetail.RequestCostNano, event.BillingDetail.RequestLine = n, nano, line
	if event.BilledLine == "" && (event.BilledUnit == "" || unpriced) {
		event.BilledUnit, event.BilledQuantity, event.BilledLine = usage.UnitUse{Base: usage.LineRequest}.Unit(), float64(n), line
	}
}

// billStoppedRequest is for a buffered reply its caller did not wait for. The
// provider had begun to answer: its tokens are not known, but the price per
// request is due.
func (s *Server) billStoppedRequest(event *store.UsageEvent, rates usage.Rates) {
	nano, _, ok := requestPrice(event, rates)
	if !ok || nano == 0 || event.SubscriptionID != "" {
		return
	}
	event.AccountingMode = usage.AccountingMeasured
	s.priceRequest(event, rates)
	if event.CostNano == 0 {
		event.AccountingMode = usage.AccountingNone
		return
	}
	settleReportingCost(event, s.Config.LocalOnly)
}

// countsTokens reports the endpoints that only count or cut tokens and run no
// model.
func countsTokens(path string) bool {
	switch strings.TrimSuffix(path, "/") {
	case "/v1/messages/count_tokens", "/v1/responses/input_tokens", "/v1/tokenize", "/v1/detokenize":
		return true
	}
	return false
}
