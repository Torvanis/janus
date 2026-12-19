package usage

import (
	"math/rand"
	"reflect"
	"testing"
)

func TestParseLineV2Keys(t *testing.T) {
	good := []string{
		"rate_in_audio_nanousd", "rate_out_image_nanousd@tier=priority", "rate_cached_video_nanousd@geo=eu,prompt_over=200000,tier=flex",
		"rate_cache_write_5m_text_nanousd", "rate_cache_write_1h_audio_nanousd", "rate_in_nanousd@tier=priority", "rate_out_nanousd@geo=us",
		"rate_in_nanousd@prompt_over=272000,tier=priority", "price_item_nanousd@kind=song", "price_audio_second_nanousd@geo=eu",
		"price_ksearch_nanousd", "price_hour_nanousd@mode=realtime", "price_audio_minute_nanousd@mode=realtime", "price_kpage_nanousd@mode=batch",
	}
	for _, k := range good {
		if l, err := ParseLine(k); err != nil || l.Key() != k {
			t.Errorf("%s: %v", k, err)
		}
	}
	bad := []string{
		"rate_in_smell_nanousd", "rate_think_nanousd", "rate_in_audio_nanousd@quality=high", "rate_in_nanousd@mode=batch",
		"price_item_nanousd@prompt_over=5", "rate_in_nanousd@tier=priority,prompt_over=5", "price_item_nanousd@moon=full",
		"rate_in_audio_nanousd@prompt_over=0", "price_teleport_nanousd",
	}
	for _, k := range bad {
		if _, err := ParseLine(k); err == nil {
			t.Errorf("%q was accepted", k)
		}
	}
	if d, m, ok := TokenRateParts("rate_cache_write_5m_audio_nanousd"); !ok || d != "cache_write_5m" || m != "audio" {
		t.Errorf("parts: %s %s %v", d, m, ok)
	}
	if d, m, ok := TokenRateParts("rate_cache_write_1h_nanousd"); !ok || d != "cache_write_1h" || m != "" {
		t.Errorf("parts: %s %s %v", d, m, ok)
	}
}

// Without slices, conditions or format 2 lines, TokenPrice bills exactly
// what it always did: ComputeCostAll at the rates for the prompt's size.
func TestTokenPriceMatchesLegacy(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	for i := 0; i < 5000; i++ {
		r := Rates{InNano: rng.Int63n(1e11), OutNano: rng.Int63n(1e11), CachedNano: rng.Int63n(1e10), CacheWrite5mNano: rng.Int63n(1e11), CacheWrite1hNano: rng.Int63n(1e11)}
		if i%2 == 0 {
			r.Lines = map[string]int64{
				"rate_in_nanousd@prompt_over=200000": rng.Int63n(1e11), "rate_out_nanousd@prompt_over=200000": rng.Int63n(1e11),
				"rate_cached_nanousd@prompt_over=1000000": rng.Int63n(1e10), "price_image_nanousd": 40_000_000,
			}
		}
		c := TokenCounts{In: rng.Int63n(2e6), Out: rng.Int63n(2e5), Cached: rng.Int63n(2e6), CacheWrite5m: rng.Int63n(1e5), CacheWrite1h: rng.Int63n(1e5)}
		if got, want := TokenPrice(c, r), ComputeCostAll(c, r.ForPrompt(c.In)); got != want {
			t.Fatalf("case %d: %d, want %d", i, got, want)
		}
	}
}

func TestApplyModifiers(t *testing.T) {
	in := map[string]int64{"rate_in_nanousd": 100, "rate_in_nanousd@tier=priority": 170, "price_request_nanousd@kind=x": 10, "context_window": 5}
	got := ApplyModifiers(in, []Modifier{
		{When: map[string]string{"tier": "priority"}, Multiply: 2},
		{When: map[string]string{"geo": "eu"}, Multiply: 1.1},
	})
	want := map[string]int64{
		"rate_in_nanousd": 100, "rate_in_nanousd@tier=priority": 170, "price_request_nanousd@kind=x": 10, "context_window": 5,
		"rate_in_nanousd@geo=eu":                            110,
		"rate_in_nanousd@geo=eu,tier=priority":              187, // the explicit priority line x 1.1, not 100 x 2 x 1.1
		"price_request_nanousd@kind=x,tier=priority":        20,
		"price_request_nanousd@geo=eu,kind=x":               11,
		"price_request_nanousd@geo=eu,kind=x,tier=priority": 22,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	if len(in) != 4 {
		t.Fatal("input changed")
	}
	if out := ApplyModifiers(in, nil); !reflect.DeepEqual(out, in) {
		t.Fatal("no modifiers changed the lines")
	}
}

func TestUnitWithConditions(t *testing.T) {
	r := Rates{Lines: map[string]int64{"price_item_nanousd@kind=song": 80, "price_item_nanousd@kind=song,tier=private": 112}}
	u := UnitUse{Base: LineItem, Quantity: 1, Attrs: map[string]string{"kind": "song", "tier": "standard"}}
	if n, _, _ := r.PriceUnit(u.WithConditions(map[string]string{"tier": "private"})); n != 80 {
		t.Fatalf("a measured attribute was overridden: %d", n)
	}
	u.Attrs = map[string]string{"kind": "song"}
	if n, key, _ := r.PriceUnit(u.WithConditions(map[string]string{"tier": "private"})); n != 112 || key != "price_item_nanousd@kind=song,tier=private" {
		t.Fatalf("private: %d %s", n, key)
	}
	if u.Attrs["tier"] != "" {
		t.Fatal("WithConditions changed its receiver's map")
	}
	if n, _, _ := r.PriceUnit(UnitUse{Base: LineSearches, Quantity: 1}); n != 0 {
		t.Fatal(n)
	}
	if (UnitUse{Base: LineItem}).Unit() != "item" || (UnitUse{Base: LineSearches}).Unit() != "search" || (UnitUse{Base: LineHour}).Unit() != "hour" || (UnitUse{Base: LineAudioSecond}).Unit() != "audio_second" {
		t.Fatal("unit names")
	}
}
