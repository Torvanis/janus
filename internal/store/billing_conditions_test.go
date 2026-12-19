package store

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/torvanis/janus/internal/usage"
)

// 0107 adds upstream.billing_conditions and usage_event.billing_detail; its
// down drops both, so rollback then migrate works, and rows written before
// it read as "no conditions, no detail".
func TestBillingConditionsMigration(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	up, err := s.CreateUpstream(ctx, "acct-"+NewID(), "openai_compatible", "https://api.example.com", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if up.BillingConditions != nil {
		t.Fatalf("new upstream has conditions %v", up.BillingConditions)
	}
	if err := s.SetUpstreamBillingConditions(ctx, up.ID, map[string]string{"tier": " Private", "geo": "us"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.UpstreamByID(ctx, up.ID)
	if err != nil || !reflect.DeepEqual(got.BillingConditions, map[string]string{"tier": "private", "geo": "us"}) {
		t.Fatalf("stored = %v %v", got.BillingConditions, err)
	}
	var verr *ValidationError
	if err := s.SetUpstreamBillingConditions(ctx, up.ID, map[string]string{"zone": "a"}); !errors.As(err, &verr) {
		t.Fatalf("unknown condition = %v, want a validation error", err)
	}

	detail := &BillingDetail{
		Conditions: map[string]string{"tier": "private"}, ConditionSources: map[string]string{"tier": ConditionFromUpstream},
		Tokens:   []usage.TokenCharge{{Modality: "audio", Kind: "in", Tokens: 1200, RateNano: 3_000_000_000, Line: "rate_in_audio_nanousd@tier=private"}},
		Searches: 2, SearchCostNano: 28_000_000, SearchLine: SearchLineProvider,
	}
	ev := &UsageEvent{UpstreamID: up.ID, ModelName: "m", RequestID: "r-detail", HTTPStatus: 200, BillingDetail: detail}
	if err := s.InsertUsageEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	plain := &UsageEvent{UpstreamID: up.ID, ModelName: "m", RequestID: "r-plain", HTTPStatus: 200}
	if err := s.InsertUsageEvent(ctx, plain); err != nil {
		t.Fatal(err)
	}
	back, err := s.UsageEventByID(ctx, ev.ID)
	if err != nil || !reflect.DeepEqual(back.BillingDetail, detail) {
		t.Fatalf("detail round trip = %+v %v", back.BillingDetail, err)
	}
	if back, _ := s.UsageEventByID(ctx, plain.ID); back.BillingDetail != nil {
		t.Fatalf("plain row has a detail: %+v", back.BillingDetail)
	}

	if err := s.RollbackMigration(ctx, "0107_billing_conditions"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("re-apply after rollback: %v", err)
	}
	got, _ = s.UpstreamByID(ctx, up.ID)
	if got.BillingConditions != nil {
		t.Fatalf("after re-apply = %v, want none", got.BillingConditions)
	}
	if back, _ := s.UsageEventByID(ctx, ev.ID); back == nil || back.BillingDetail != nil {
		t.Fatalf("old row after re-apply = %+v", back)
	}
}

// A model's own billing conditions live in its metadata: a patch sets and
// clears them, refuses malformed ones, and discovery refreshing the
// provider layer keeps them.
func TestModelBillingConditionsPatch(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	up, err := s.CreateUpstream(ctx, "acct", "openai_compatible", "https://api.example.com", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertDiscoveredModel(ctx, up.ID, "gpt-x", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	models, err := s.ListModels(ctx, ModelFilter{UpstreamID: up.ID})
	if err != nil || len(models) != 1 {
		t.Fatalf("models = %v %v", models, err)
	}
	m := models[0]
	set := map[string]string{"geo": "US"}
	if err := s.PatchModel(ctx, m.ID, ModelPatch{BillingConditions: &set}); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshModelMetadata(ctx, m.ID, AutomaticMetadata{}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.ModelByID(ctx, m.ID)
	if !reflect.DeepEqual(got.BillingConditions, map[string]string{"geo": "us"}) {
		t.Fatalf("model conditions = %v", got.BillingConditions)
	}
	bad := map[string]string{"tier": "a b"}
	var verr *ValidationError
	if err := s.PatchModel(ctx, m.ID, ModelPatch{BillingConditions: &bad}); !errors.As(err, &verr) || verr.Field != "billing_conditions" {
		t.Fatalf("bad = %v", err)
	}
	empty := map[string]string{}
	if err := s.PatchModel(ctx, m.ID, ModelPatch{BillingConditions: &empty}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ModelByID(ctx, m.ID); got.BillingConditions != nil {
		t.Fatalf("cleared = %v", got.BillingConditions)
	}
}
