package usage

import (
	"math/rand"
	"reflect"
	"testing"
)

// TokenPriceDetail's charges add up to its total (before the one
// truncating division) and the total is TokenPrice's, slices, conditions
// and fallbacks included.
func TestTokenPriceDetailAddsUp(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	r := Rates{InNano: 1_250_000_000, OutNano: 10_000_000_000, CachedNano: 125_000_000, CacheWrite5mNano: 1_560_000_000, Lines: map[string]int64{
		"rate_in_audio_nanousd":          3_000_000_000,
		"rate_out_audio_nanousd":         12_000_000_000,
		"rate_in_nanousd@tier=flex":      625_000_000,
		"rate_in_audio_nanousd@geo=us":   3_300_000_000,
		"rate_out_image_nanousd":         30_000_000_000,
		"rate_cached_audio_nanousd":      300_000_000,
		"rate_in_nanousd@prompt_over=10": 2_500_000_000,
	}}
	for i := 0; i < 500; i++ {
		in := rng.Int63n(5000)
		tc := TokenCounts{In: in, Out: rng.Int63n(3000), Cached: rng.Int63n(in + 1), CacheWrite5m: rng.Int63n(200),
			Modalities: map[string]TokenSlice{
				SliceAudio: {In: rng.Int63n(in + 1), Out: rng.Int63n(500), Cached: rng.Int63n(100)},
				SliceImage: {In: rng.Int63n(300), Out: rng.Int63n(2000)},
			}}
		switch i % 3 {
		case 1:
			tc.Conditions = map[string]string{CondTier: "flex"}
		case 2:
			tc.Conditions = map[string]string{CondGeo: "us"}
		}
		total, charges := TokenPriceDetail(tc, r)
		if want := TokenPrice(tc, r); total != want {
			t.Fatalf("case %d: detail total %d, TokenPrice %d", i, total, want)
		}
		var sum int64
		for _, c := range charges {
			if c.Tokens <= 0 || c.Line == "" {
				t.Fatalf("case %d: charge %+v", i, c)
			}
			sum += c.Tokens * c.RateNano
		}
		if sum/TokensPerRateUnit != total {
			t.Fatalf("case %d: charges sum %d, total %d", i, sum/TokensPerRateUnit, total)
		}
	}
}

func TestTokenPriceDetailNamesLines(t *testing.T) {
	r := Rates{InNano: 1e9, OutNano: 2e9, Lines: map[string]int64{"rate_in_audio_nanousd": 10e9, "rate_in_nanousd@tier=spot": 5e8}}
	_, charges := TokenPriceDetail(TokenCounts{In: 1000, Out: 10, Conditions: map[string]string{CondTier: "spot"},
		Modalities: map[string]TokenSlice{SliceAudio: {In: 400}, SliceVideo: {In: 100}}}, r)
	want := []TokenCharge{
		{Modality: "audio", Kind: "in", Tokens: 400, RateNano: 10e9, Line: "rate_in_audio_nanousd"},
		// No video rate: the plain input rate for the tier prices it.
		{Modality: "video", Kind: "in", Tokens: 100, RateNano: 5e8, Line: "rate_in_nanousd@tier=spot"},
		{Modality: "text", Kind: "in", Tokens: 500, RateNano: 5e8, Line: "rate_in_nanousd@tier=spot"},
		{Modality: "text", Kind: "out", Tokens: 10, RateNano: 2e9, Line: "rate_out_nanousd"},
	}
	if !reflect.DeepEqual(charges, want) {
		t.Fatalf("charges = %+v", charges)
	}
}

func TestCleanBillingConditions(t *testing.T) {
	got, err := CleanBillingConditions(map[string]string{" Tier ": " Spot", "geo": ""})
	if err != nil || !reflect.DeepEqual(got, map[string]string{"tier": "spot"}) {
		t.Fatalf("clean = %v %v", got, err)
	}
	for _, bad := range []map[string]string{{"region": "us"}, {"tier": "private inference"}, {"geo": "-us"}} {
		if _, err := CleanBillingConditions(bad); err == nil {
			t.Fatalf("%v accepted", bad)
		}
	}
	if got, _ := CleanBillingConditions(map[string]string{"tier": ""}); got != nil {
		t.Fatalf("empty = %v", got)
	}
	if s := FormatConditions(map[string]string{"tier": "private", "geo": "us"}); s != "geo=us,tier=private" {
		t.Fatalf("format = %q", s)
	}
	if c := ParseConditions("geo=us,tier=private"); !reflect.DeepEqual(c, map[string]string{"geo": "us", "tier": "private"}) {
		t.Fatalf("parse = %v", c)
	}
	if ParseConditions("") != nil {
		t.Fatal("empty parse")
	}
}
