package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/pricecatalog"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
	"github.com/torvanis/janus/internal/voice"
)

// voiceMeter counts what a call used. The rules, measured against both APIs:
//
//   - GPT-Live is billed by session second. The provider reports the total so
//     far every 15 s and the final one when the session is closed properly:
//     that figure is the bill. When the provider goes away without it, Janus's
//     own clock is, because up to 15 s were never reported.
//   - Grok Voice is billed by session second too, but reports the total so far
//     only with each answer, so Janus's clock is always the bill. While the
//     caller says itself when its speech ends, only speech is billed: then it
//     is the last report and the caller's speech since. A text message costs
//     extra, and is counted by Janus.
//   - Realtime is billed by token. Each response reports its own usage, in
//     which the conversation so far counts as input again; the sum is the
//     bill. A response that never reported is counted as such and its tokens
//     are left out: tokens are never guessed.
//   - The model that transcribes the caller, and the model a GPT-Live session
//     delegates to, are priced as the models they are.
type voiceMeter struct {
	mu         sync.Mutex
	byDuration bool
	startedAt  time.Time // the provider's session runs
	stoppedAt  time.Time
	reported   float64
	final      bool
	// Where only speech is billed at times (spoken), the bill is the last
	// report, the caller's speech since it, and the time since it, if time
	// counts now: ticks is from when, zero while it does not.
	spoken bool
	speech float64
	ticks  time.Time
	// messages are the text messages billed by themselves, and unseen is
	// set when the provider may have run tools it does not report.
	messages int
	unseen   bool

	reports         int // usage reports so far
	in, out, cached int64
	cost            int64 // tokens, at each response's own price
	charges         map[string]*usage.TokenCharge
	responses       int
	transcripts     map[string]*store.VoiceTranscription

	backends  map[string]voiceBackend // by provider name
	asked     string                  // the backend in use, as the caller names it
	searches  int64
	delegated int
}

type voiceBackend struct {
	model   *store.Model
	managed string
}

// begin is called once the provider is connected.
func (m *voiceMeter) begin(c *voiceCall) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byDuration = c.codec.ByDuration()
	if c.codec.Protocol() == voice.XAIRealtime {
		// xAI's session runs from the connection, and only this clock says
		// how long: it must not wait until Janus reads the first event.
		m.startedAt = time.Now()
	}
}

// running starts the session clock (once).
func (m *voiceMeter) running() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.startedAt.IsZero() {
		m.startedAt = time.Now()
	}
}

// stop stops the session clock (once).
func (m *voiceMeter) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stoppedAt.IsZero() {
		m.stoppedAt = time.Now()
	}
}

// closed reports whether the provider gave its own closing total.
func (m *voiceMeter) closed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.final
}

// seen is how many usage reports have come in.
func (m *voiceMeter) seen() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reports
}

// delegate is the caller's name for the backend in use, "" when there is none.
func (m *voiceMeter) delegate() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.asked
}

// backend remembers which catalog model the provider's name stands for.
func (m *voiceMeter) backend(asked string, model *store.Model, managed string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.backends == nil {
		m.backends = map[string]voiceBackend{}
	}
	m.backends[model.Name] = voiceBackend{model: model, managed: managed}
	m.asked = asked
}

// add takes one usage report.
func (m *voiceMeter) add(ctx context.Context, c *voiceCall, u voice.Usage) {
	defer func() {
		m.mu.Lock()
		m.reports++
		m.mu.Unlock()
	}()
	switch u.Kind {
	case voice.UsageSeconds:
		m.mu.Lock()
		if !m.final {
			m.reported, m.final = u.Seconds, u.Final
			m.speech = 0
			if !m.ticks.IsZero() {
				m.ticks = time.Now()
			}
		}
		if m.byDuration && c.codec.Protocol() == voice.XAIRealtime {
			m.responses++
		}
		m.mu.Unlock()
	case voice.UsageClock:
		m.mu.Lock()
		m.clock(u.Running)
		m.mu.Unlock()
	case voice.UsageSpeech:
		m.mu.Lock()
		m.speech += u.Seconds
		m.mu.Unlock()
	case voice.UsageMessage:
		m.mu.Lock()
		m.messages++
		m.mu.Unlock()
	case voice.UsageUnseen:
		m.mu.Lock()
		m.unseen = true
		m.mu.Unlock()
	case voice.UsageResponse:
		rates := c.s.modelRates(ctx, c.model)
		cost, charges := usage.TokenPriceDetail(voiceTokens(u.Tokens, c.event.BillingConditions), rates)
		m.mu.Lock()
		m.responses++
		m.in += u.Tokens.TokensIn
		m.out += u.Tokens.TokensOut
		m.cached += u.Tokens.TokensCached
		m.cost += cost
		m.charge(charges)
		m.mu.Unlock()
	case voice.UsageTranscription:
		m.transcribed(c.voiceSideRates(ctx, u.Model), u)
	case voice.UsageDelegated:
		c.recordDelegated(ctx, u)
	}
}

// clock notes whether time counts from now on.
func (m *voiceMeter) clock(runs bool) {
	switch {
	case !runs && !m.spoken:
		// Only speech is billed from here. What passed so far was time.
		if !m.startedAt.IsZero() {
			m.reported = math.Max(m.reported, time.Since(m.startedAt).Seconds())
		}
		m.spoken = true
	case !runs && !m.ticks.IsZero():
		m.speech += time.Since(m.ticks).Seconds()
		m.ticks = time.Time{}
	case runs && m.spoken && m.ticks.IsZero():
		m.ticks = time.Now()
	}
}

func voiceTokens(u adapter.Usage, conds map[string]string) usage.TokenCounts {
	out := usage.TokenCounts{In: u.TokensIn, Out: u.TokensOut, Cached: u.TokensCached, Conditions: conds, Modalities: map[string]usage.TokenSlice{}}
	for k, p := range u.Modalities {
		out.Modalities[k] = usage.TokenSlice{In: p.In, Out: p.Out, Cached: p.Cached}
	}
	return out
}

// charge adds priced token lines together, so the request log shows one line
// per kind of token however many responses there were.
func (m *voiceMeter) charge(lines []usage.TokenCharge) {
	if m.charges == nil {
		m.charges = map[string]*usage.TokenCharge{}
	}
	for _, l := range lines {
		key := fmt.Sprintf("%s|%s|%s|%d", l.Modality, l.Kind, l.Line, l.RateNano)
		if have := m.charges[key]; have != nil {
			have.Tokens += l.Tokens
			continue
		}
		line := l
		m.charges[key] = &line
	}
}

func (m *voiceMeter) transcribed(rates usage.Rates, u voice.Usage) {
	var cost int64
	priced := false
	if u.Seconds > 0 {
		cost, priced = voiceSecondsPrice(rates, u.Seconds, nil)
	} else {
		cost = usage.TokenPrice(voiceTokens(u.Tokens, nil), rates)
		priced = cost > 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.transcripts == nil {
		m.transcripts = map[string]*store.VoiceTranscription{}
	}
	t := m.transcripts[u.Model]
	if t == nil {
		t = &store.VoiceTranscription{Model: u.Model}
		m.transcripts[u.Model] = t
	}
	t.TokensIn += u.Tokens.TokensIn
	t.TokensOut += u.Tokens.TokensOut
	t.Seconds += u.Seconds
	t.CostNano += cost
	t.Unpriced = t.Unpriced || !priced
}

// voiceSecondsPrice prices audio time at whichever time line a model has.
func voiceSecondsPrice(rates usage.Rates, seconds float64, conds map[string]string) (nano int64, ok bool) {
	nano, _, _, ok = voiceTimeLine(rates, seconds, conds)
	return nano, ok
}

func voiceTimeLine(rates usage.Rates, seconds float64, conds map[string]string) (nano int64, key string, use usage.UnitUse, ok bool) {
	use = usage.UnitUse{Attrs: map[string]string{usage.CondMode: "realtime"}, Source: usage.MeasureResponse}.WithConditions(conds)
	if nano, key, use, ok = audioTimeLine(rates, seconds, use); ok {
		return nano, key, use, true
	}
	return 0, "", usage.UnitUse{Base: usage.LineAudioSecond, Quantity: seconds, Source: usage.MeasureResponse}, false
}

// audioTimeLine prices seconds of audio at whichever time line a model has:
// per minute, per second or per hour. use says who measured and under which
// conditions.
func audioTimeLine(rates usage.Rates, seconds float64, use usage.UnitUse) (nano int64, key string, priced usage.UnitUse, ok bool) {
	for _, unit := range []struct {
		base string
		per  float64
	}{{usage.LineAudioMinute, 60}, {usage.LineAudioSecond, 1}, {usage.LineHour, 3600}} {
		priced = use
		priced.Base, priced.Quantity = unit.base, seconds/unit.per
		if nano, key, ok = rates.PriceUnit(priced); ok {
			return nano, key, priced, true
		}
	}
	return 0, "", use, false
}

// priceUse is Rates.PriceUnit, and for minutes of audio also the lines per
// second and per hour. priced is the quantity in the unit of the line.
func priceUse(rates usage.Rates, u usage.UnitUse) (nano int64, key string, priced usage.UnitUse, ok bool) {
	if nano, key, ok = rates.PriceUnit(u); ok || u.Base != usage.LineAudioMinute {
		return nano, key, u, ok
	}
	return audioTimeLine(rates, math.Round(u.Quantity*60*1e6)/1e6, u)
}

// voiceSideRates are the prices of a model that worked beside the voice
// model: its own card when the organization's catalog has it at the same
// provider account, else the price catalog's entry.
func (c *voiceCall) voiceSideRates(ctx context.Context, name string) usage.Rates {
	if name == "" {
		return usage.Rates{}
	}
	if resolved, err := c.s.cachedResolveModel(ctx, name); err == nil && resolved.Managed == nil {
		for _, m := range append([]*store.Model{resolved.Model}, resolved.Alternatives...) {
			if m != nil && m.UpstreamID == c.model.UpstreamID {
				return c.s.modelRates(ctx, m)
			}
		}
	}
	up, err := c.s.cachedUpstreamByID(ctx, c.model.UpstreamID)
	if err != nil {
		return usage.Rates{}
	}
	values, _ := pricecatalog.Reference(c.s.priceCatalog().Current(), up.AdapterType, up.BaseURL, name, []string{adapter.ModalitySTT})
	out := usage.Rates{InNano: values["rate_in_nanousd"], OutNano: values["rate_out_nanousd"], CachedNano: values["rate_cached_nanousd"], Lines: map[string]int64{}}
	for k, v := range values {
		if _, err := usage.ParseLine(k); err == nil {
			out.Lines[k] = v
		}
	}
	return out
}

// seconds is the session's billed length so far and who measured it.
func (m *voiceMeter) seconds() (float64, string) {
	if m.final {
		return m.reported, store.VoiceSecondsProvider
	}
	if m.startedAt.IsZero() {
		return m.reported, store.VoiceSecondsJanus
	}
	end := m.stoppedAt
	if end.IsZero() {
		end = time.Now()
	}
	if m.spoken {
		total := m.reported + m.speech
		if !m.ticks.IsZero() {
			total += math.Max(0, end.Sub(m.ticks).Seconds())
		}
		return math.Round(total*1000) / 1000, store.VoiceSecondsJanus
	}
	return math.Max(m.reported, math.Round(end.Sub(m.startedAt).Seconds()*1000)/1000), store.VoiceSecondsJanus
}

// delta is what the call has used so far, for the quotas it runs against.
func (m *voiceMeter) delta(ctx context.Context, c *voiceCall) quota.Delta {
	var rates usage.Rates
	if c.model != nil {
		rates = c.s.modelRates(ctx, c.model)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d := quota.Delta{TokensIn: m.in, TokensOut: m.out, CostNano: m.cost}
	if m.byDuration {
		seconds, _ := m.seconds()
		d.CostNano, _ = voiceSecondsPrice(rates, seconds, c.event.BillingConditions)
		extra, _ := voiceMessagePrice(rates, m.messages, c.event.BillingConditions)
		d.CostNano += extra
	}
	for _, t := range m.transcripts {
		d.CostNano += t.CostNano
	}
	if c.pipe == nil {
		request, _, _ := rates.RequestPrice(1, c.event.BillingConditions)
		d.CostNano += request
	}
	if c.s.Config.LocalOnly || c.personal != nil {
		d.CostNano = 0
	}
	return d
}

// voiceMessagePrice prices the text messages a provider bills by themselves.
func voiceMessagePrice(rates usage.Rates, n int, conds map[string]string) (nano int64, ok bool) {
	if n == 0 {
		return 0, true
	}
	nano, _, ok = rates.PriceUnit(usage.UnitUse{Base: usage.LineItem, Quantity: float64(n), Attrs: map[string]string{usage.CondKind: "text_message"},
		Source: usage.MeasureResponse}.WithConditions(conds))
	return nano, ok
}

// fill writes the call's usage onto its usage event.
func (m *voiceMeter) fill(ctx context.Context, c *voiceCall, e *store.UsageEvent) {
	rates := c.s.modelRates(ctx, c.model)
	e.HTTPStatus = http.StatusSwitchingProtocols
	e.RequestBytes, e.ResponseBytes = c.bytesIn.Load(), c.bytesOut.Load()
	length := time.Since(c.started)
	// The length of a call is no answer time: it stays out of the latency
	// figures and stands in the detail.
	e.LatencyMs = 0
	m.mu.Lock()
	defer m.mu.Unlock()
	detail := &store.VoiceDetail{CallSeconds: math.Round(length.Seconds()*10) / 10, Responses: m.responses, Unreported: c.codec.Unreported(), UnreportedTools: m.unseen}
	bill := &store.BillingDetail{Voice: detail}
	if len(e.BillingConditions) > 0 {
		bill.Conditions, bill.ConditionSources = e.BillingConditions, e.BillingConditionSources
	}
	e.BillingDetail = bill
	e.TokensIn, e.TokensOut, e.TokensCached = m.in, m.out, m.cached
	priced := rates.InNano != 0 || rates.OutNano != 0 || len(m.charges) > 0 && m.cost > 0
	e.CostNano = m.cost
	if m.byDuration {
		seconds, from := m.seconds()
		detail.BilledSeconds, detail.SecondsFrom = seconds, from
		nano, line, use, ok := voiceTimeLine(rates, seconds, e.BillingConditions)
		if from == store.VoiceSecondsJanus {
			use.Source = usage.MeasureDefault
		}
		e.BilledUnit, e.BilledQuantity, e.BilledLine = use.Unit(), use.Quantity, line
		e.CostNano = nano
		e.AccountingMode = usage.AccountingMeasured
		priced = ok
		if !ok && seconds > 0 {
			e.AccountingMode = usage.AccountingMeasuredUnpriced
			e.BilledUnit = "audio_second"
		}
		extra, known := voiceMessagePrice(rates, m.messages, e.BillingConditions)
		detail.Messages, detail.MessagesCostNano, detail.MessagesUnpriced = m.messages, extra, !known
		e.CostNano += extra
	} else {
		e.AccountingMode = usage.AccountingUpstream
		bill.Tokens = sortedCharges(m.charges)
	}
	free := false
	if nano, line, ok := rates.RequestPrice(1, e.BillingConditions); ok && c.pipe == nil && c.personal == nil && !c.s.Config.LocalOnly {
		// A call is one request, however long it is.
		noteRequestPrice(e, 1, nano, line)
		free, priced = !priced, priced || nano > 0
	}
	e.CostStatus = "unpriced"
	if priced {
		e.CostStatus = "priced"
	} else if free {
		e.CostStatus = "known_free"
	}
	for _, name := range sortedKeys(m.transcripts) {
		detail.Transcription = append(detail.Transcription, *m.transcripts[name])
		e.CostNano += m.transcripts[name].CostNano
		if m.transcripts[name].Unpriced && e.CostStatus == "priced" {
			e.CostStatus = "unknown"
		}
	}
	if (detail.Unreported > 0 || detail.UnreportedTools || detail.MessagesUnpriced) && e.CostStatus == "priced" {
		// The provider bills, or may bill, more than Janus can price.
		e.CostStatus = "unknown"
	}
	if c.pipe != nil {
		// Each of its requests has a row and a price of its own.
		e.CostNano, e.CostStatus, e.AccountingMode = 0, "known_free", usage.AccountingNone
	}
	if c.personal != nil {
		// The person's own plan pays, not the organization.
		e.CostNano, e.CostStatus, e.BilledLine = 0, "known_free", ""
		e.AccountingMode = usage.AccountingMeasured
		detail.MessagesCostNano, detail.MessagesUnpriced = 0, false
	}
	if c.s.Config.LocalOnly {
		e.CostNano, e.CostStatus = 0, "disabled"
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedCharges(m map[string]*usage.TokenCharge) []usage.TokenCharge {
	var out []usage.TokenCharge
	for _, k := range sortedKeys(m) {
		out = append(out, *m[k])
	}
	return out
}

// voiceSnapshot is a call's usage event as another replica would write it.
type voiceSnapshot struct {
	Event    *store.UsageEvent `json:"event"`
	GroupIDs []string          `json:"group_ids"`
}

// snapshot puts the usage so far into the call's session record.
func (m *voiceMeter) snapshot(ctx context.Context, c *voiceCall) {
	e := *c.event
	m.fill(ctx, c, &e)
	if e.SecgwAction == "" {
		c.guard.stamp(&e, false)
		c.guard.covered(&e)
	}
	v := c.session
	v.TokensIn, v.TokensOut, v.TokensCached, v.CostNano = e.TokensIn, e.TokensOut, e.TokensCached, e.CostNano
	v.BilledMs = int64(math.Round(e.BillingDetail.Voice.BilledSeconds * 1000))
	raw, err := json.Marshal(voiceSnapshot{Event: &e, GroupIDs: e.GroupIDs})
	if err != nil {
		return
	}
	v.Snapshot = string(raw)
}

// recordDelegated writes a request-log row for one answer of the text model a
// GPT-Live session delegated to: another model did that work, at its own
// price and against its own quotas.
func (c *voiceCall) recordDelegated(ctx context.Context, u voice.Usage) {
	m := &c.meter
	m.mu.Lock()
	m.searches += u.Tokens.ToolCalls[adapter.ToolWebSearch]
	if !u.Final {
		m.mu.Unlock()
		return
	}
	searches := m.searches
	m.searches = 0
	m.delegated++
	n := m.delegated
	backend, known := m.backends[u.Model]
	m.mu.Unlock()
	if !known {
		c.s.Logger.WarnContext(ctx, "voice: usage of an unknown backend model", "model", u.Model, "request_id", c.event.RequestID)
		return
	}
	src := c.event
	e := &store.UsageEvent{UserID: src.UserID, ServiceTokenID: src.ServiceTokenID, TokenID: src.TokenID, TeamIDs: src.TeamIDs, GroupIDs: src.GroupIDs,
		Project: src.Project, CostCenter: src.CostCenter, EndpointPath: src.EndpointPath, HTTPMethod: src.HTTPMethod, Modality: adapter.ModalityResponse,
		Streaming: true, UserAgent: src.UserAgent, ClientIP: src.ClientIP, XForwardedFor: src.XForwardedFor, Referer: src.Referer, ClientApp: src.ClientApp,
		RequestedModelName: u.Model, ManagedModelID: backend.managed, RequestID: fmt.Sprintf("%s-d%d", src.RequestID, n), HTTPStatus: http.StatusOK}
	c.s.stampServedModel(ctx, e, backend.model)
	rates := c.s.modelRates(ctx, backend.model)
	stampReportingCost(e, rates, c.s.cachedRateCard(ctx, backend.model.ID).OK, c.s.Config.LocalOnly)
	if searches > 0 {
		u.Tokens.ToolCalls = map[string]int64{adapter.ToolWebSearch: searches}
	}
	c.s.applyUsage(e, u.Tokens, rates, 0)
	c.s.recordEvent(ctx, e, c.who.Load().quota, backend.model, nil)
	c.s.observeProxyMetrics(e, backend.model.UpstreamName, u.Began)
}
