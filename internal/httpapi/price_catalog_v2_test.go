package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// What the measurement fills (adapter.Usage.Modalities and
// BillingConditions, UsageEvent.BillingConditions) reaches the bill:
// modality slices at their rates, the response's tier over the upstream's
// set conditions, and unit lines matched with the same conditions.
func TestApplyUsageSlicesAndConditions(t *testing.T) {
	h := newHarness(t)
	rates := usage.Rates{InNano: 1e9, OutNano: 2e9, Lines: map[string]int64{
		"rate_in_audio_nanousd":                 10e9,
		"rate_out_audio_nanousd":                20e9,
		"rate_in_nanousd@tier=priority":         3e9,
		"rate_in_audio_nanousd@tier=priority":   30e9,
		"price_item_nanousd@kind=song":          80_000_000,
		"price_item_nanousd@geo=eu,kind=song":   90_000_000,
		"price_item_nanousd@kind=song,tier=pro": 100_000_000,
	}}
	u := adapter.Usage{TokensIn: 1000, TokensOut: 100, Reported: true,
		Modalities: map[string]adapter.ModalityTokens{"audio": {In: 400, Out: 50}}}

	ev := &store.UsageEvent{Modality: "chat"}
	h.server.applyUsage(ev, u, rates, -1)
	if want := int64((600*1e9 + 400*10e9 + 50*2e9 + 50*20e9) / 1e6); ev.CostNano != want {
		t.Fatalf("slices: %d, want %d", ev.CostNano, want)
	}

	// The upstream is set to geo=eu; the response says priority.
	u.BillingConditions = map[string]string{"tier": "priority"}
	ev = &store.UsageEvent{Modality: "chat", BillingConditions: map[string]string{"geo": "eu", "tier": "standard"}}
	h.server.applyUsage(ev, u, rates, -1)
	if want := int64((600*3e9 + 400*30e9 + 50*2e9 + 50*20e9) / 1e6); ev.CostNano != want {
		t.Fatalf("priority: %d, want %d", ev.CostNano, want)
	}
	if ev.BillingConditions["tier"] != "priority" || ev.BillingConditions["geo"] != "eu" {
		t.Fatalf("conditions: %v", ev.BillingConditions)
	}

	// A measured item matches lines by kind and the request's conditions.
	ev = &store.UsageEvent{Modality: adapter.ModalityAudio, BillingConditions: map[string]string{"geo": "eu"},
		Measured: &usage.UnitUse{Base: usage.LineItem, Quantity: 2, Attrs: map[string]string{"kind": "song"}, Source: usage.MeasureResponse}}
	h.server.applyUsage(ev, adapter.Usage{}, rates, -1)
	if ev.CostNano != 180_000_000 || ev.BilledLine != "price_item_nanousd@geo=eu,kind=song" || ev.BilledUnit != "item" || ev.AccountingMode != usage.AccountingMeasured {
		t.Fatalf("item: %d %q %q %s", ev.CostNano, ev.BilledLine, ev.BilledUnit, ev.AccountingMode)
	}
	// No line for the item: measured and unpriced, never free.
	ev = &store.UsageEvent{Modality: adapter.ModalityAudio,
		Measured: &usage.UnitUse{Base: usage.LineItem, Quantity: 1, Attrs: map[string]string{"kind": "clip"}, Source: usage.MeasureResponse}}
	h.server.applyUsage(ev, adapter.Usage{}, rates, -1)
	if ev.CostNano != 0 || ev.AccountingMode != usage.AccountingMeasuredUnpriced {
		t.Fatalf("unpriced item: %d %s", ev.CostNano, ev.AccountingMode)
	}
}

func TestPriceCatalogStatusShowsFormatAndNotUnderstood(t *testing.T) {
	h := newHarness(t)
	admin := adminSession(t, h)
	rec := h.doAsSession(admin, http.MethodGet, "/api/v1/admin/price-catalog", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Catalog struct {
			Format        string `json:"format"`
			NotUnderstood struct {
				Count int `json:"count"`
			} `json:"not_understood"`
		} `json:"catalog"`
		DefaultV2URL string `json:"default_v2_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Catalog.Format != "janus-price-catalog/1" || body.Catalog.NotUnderstood.Count != 0 || body.DefaultV2URL != "https://janusedge.com/pricing/catalog-v2.json" {
		t.Fatalf("status: %s", rec.Body.String())
	}
}
