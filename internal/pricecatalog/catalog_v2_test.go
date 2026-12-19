package pricecatalog_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/pricecatalog"
	"github.com/torvanis/janus/internal/usage"
)

var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/catalog-v2-golden.expected.json")

// goldenParse is the parse of testdata/catalog-v2-golden.json that every
// implementation of format 2 (this gateway and janus-web) must produce:
// the lines and modifiers each entry and default keeps, what was skipped,
// and every model's prices after modifiers (Lookup).
type goldenParse struct {
	Format        string                      `json:"format"`
	Version       string                      `json:"version"`
	NotUnderstood pricecatalog.NotUnderstood  `json:"not_understood"`
	Entries       []goldenItem                `json:"entries"`
	Defaults      []goldenItem                `json:"defaults"`
	Resolved      map[string]map[string]int64 `json:"resolved"`
}

type goldenItem struct {
	Provider      string                  `json:"provider"`
	Model         string                  `json:"model,omitempty"`
	Type          string                  `json:"type"`
	Lines         map[string]int64        `json:"lines"`
	Modifiers     []pricecatalog.Modifier `json:"modifiers,omitempty"`
	NotUnderstood int                     `json:"not_understood"`
}

func parseGolden(t *testing.T) *pricecatalog.Catalog {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "catalog-v2-golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := pricecatalog.Parse(raw)
	if err != nil {
		t.Fatalf("golden catalog: %v", err)
	}
	return c
}

func TestGoldenV2Parse(t *testing.T) {
	c := parseGolden(t)
	got := goldenParse{Format: c.Format, Version: c.Version, NotUnderstood: c.NotUnderstood, Resolved: map[string]map[string]int64{}}
	for _, e := range c.Entries {
		got.Entries = append(got.Entries, goldenItem{e.Provider, e.Model, e.Type, e.Lines, e.Modifiers, e.NotUnderstood})
		got.Resolved[e.Provider+"/"+e.Model] = c.Lookup(e.Provider, e.Model, e.Type).Values
	}
	for _, d := range c.Defaults {
		got.Defaults = append(got.Defaults, goldenItem{d.Provider, "", d.Type, d.Lines, d.Modifiers, d.NotUnderstood})
		got.Resolved[d.Provider+" default "+d.Type] = c.Lookup(d.Provider, "not-in-the-catalog", d.Type).Values
	}
	path := filepath.Join("testdata", "catalog-v2-golden.expected.json")
	enc, err := json.MarshalIndent(got, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	enc = append(enc, '\n')
	if *updateGolden {
		if err := os.WriteFile(path, enc, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, enc) {
		t.Fatalf("golden parse differs from %s (run with -update-golden after checking the change):\n%s", path, enc)
	}
}

// The cases the golden file holds, asserted by hand so the expected file
// cannot drift into agreeing with a bug.
func TestGoldenV2Cases(t *testing.T) {
	c := parseGolden(t)
	if c.FormatMajor() != 2 {
		t.Fatalf("format %q", c.Format)
	}
	// Skipped: 1 hologram line, 5 all-unknown lines, 3 modifier-zoo
	// modifiers, the teleport default, 1 openai default line.
	if c.NotUnderstood.Count != 11 || len(c.NotUnderstood.Samples) != 11 {
		t.Fatalf("not understood: %+v", c.NotUnderstood)
	}
	for _, want := range []string{
		"newvendor/hologram-1: price_hologram_frame_nanousd", "newvendor/all-unknown: price_request_nanousd",
		"newvendor/all-unknown: rate_in_nanousd@mood=happy", "newvendor/modifier-zoo: modifiers[0]",
		"newvendor/modifier-zoo: modifiers[1]", "newvendor/modifier-zoo: modifiers[2]", "newvendor default teleport: type",
		"openai default chat: rate_in_nanousd@tier=priority,zone=a",
	} {
		if !contains(c.NotUnderstood.Samples, want) {
			t.Errorf("samples lack %q: %v", want, c.NotUnderstood.Samples)
		}
	}
	// An unknown type is a label; the entry still prices what it can.
	holo := c.Exact("newvendor", "hologram-1")
	if holo == nil || holo.Type != "hologram" || !reflect.DeepEqual(holo.Lines, map[string]int64{"rate_in_nanousd": 1e9}) || holo.NotUnderstood != 1 {
		t.Fatalf("hologram: %+v", holo)
	}
	// Every price skipped: in the catalog, unpriced, and the provider's
	// default does not stand in for it.
	all := c.Exact("newvendor", "all-unknown")
	if all == nil || len(all.Lines) != 0 || all.NotUnderstood != 5 {
		t.Fatalf("all-unknown: %+v", all)
	}
	if v := c.Lookup("newvendor", "all-unknown", "chat").Values; len(v) != 0 {
		t.Fatalf("all-unknown resolved to %v, want nothing (unpriced)", v)
	}
	// A default for an unknown type is dropped.
	if c.DefaultFor("newvendor", "teleport") != nil {
		t.Fatal("default for an unknown type kept")
	}
	if _, d := c.Counts(); d != 3 {
		t.Fatalf("defaults: %d", d)
	}
	// Aliases and new types.
	if e := c.Exact("google", "lyria-3.5"); e == nil || e.Model != "lyria-3-pro" || e.Type != "music" {
		t.Fatalf("lyria alias: %+v", e)
	}
	if v := c.Lookup("google", "lyria-9", "music").Values; v["price_item_nanousd@kind=song"] != 80_000_000 {
		t.Fatalf("music default: %v", v)
	}

	// Modifiers: explicit lines win, the rest are multiplied.
	tier := c.Lookup("openai", "gpt-tiered", "chat").Values
	for k, want := range map[string]int64{
		"rate_in_nanousd@tier=priority":                     3_500_000_000,  // explicit, not 2x
		"rate_out_nanousd@tier=priority":                    14_000_000_000, // explicit
		"rate_cached_nanousd@tier=priority":                 1_000_000_000,  // 0.5 x 2
		"rate_in_nanousd@tier=private":                      2_800_000_000,  // 2 x 1.4
		"rate_cached_nanousd@tier=private":                  700_000_000,
		"rate_in_nanousd@prompt_over=272000,tier=priority":  7_000_000_000,  // explicit combo
		"rate_out_nanousd@prompt_over=272000,tier=priority": 24_000_000_000, // long-prompt line x 2
		"rate_in_nanousd@prompt_over=272000,tier=private":   5_600_000_000,
	} {
		if tier[k] != want {
			t.Errorf("gpt-tiered %s = %d, want %d", k, tier[k], want)
		}
	}
	if _, ok := tier["rate_in_nanousd@tier=priority,tier=private"]; ok || len(tier) != 8+7 {
		t.Errorf("gpt-tiered resolved %d keys: %v", len(tier), tier)
	}
	// Entry over provider: the entry's geo=us 1.1 replaces the provider's
	// 1.25; the provider's flex 0.5 still applies; matching modifiers
	// multiply.
	geo := c.Lookup("together", "llama-geo", "chat").Values
	for k, want := range map[string]int64{
		"rate_in_nanousd@geo=us": 968_000_000, "rate_in_nanousd@tier=flex": 440_000_000, "rate_in_nanousd@geo=us,tier=flex": 484_000_000,
	} {
		if geo[k] != want {
			t.Errorf("llama-geo %s = %d, want %d", k, geo[k], want)
		}
	}
	zoo := c.Lookup("newvendor", "modifier-zoo", "chat").Values
	if zoo["rate_in_nanousd@geo=eu"] != 1_200_000_000 || zoo["rate_in_nanousd@geo=eu,tier=private"] != 1_800_000_000 {
		t.Errorf("modifier-zoo: %v", zoo)
	}
	if _, ok := zoo["rate_in_nanousd@tier=flex"]; ok {
		t.Error("an unknown modifier kind was applied")
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// rates turns catalog values into what billing prices with.
func rates(v map[string]int64) usage.Rates {
	r := usage.Rates{InNano: v["rate_in_nanousd"], OutNano: v["rate_out_nanousd"], CachedNano: v["rate_cached_nanousd"],
		CacheWrite5mNano: v["rate_cache_write_5m_nanousd"], CacheWrite1hNano: v["rate_cache_write_1h_nanousd"], Lines: map[string]int64{}}
	for k, n := range v {
		if _, err := usage.ParseLine(k); err == nil {
			r.Lines[k] = n
		}
	}
	return r
}

func TestGoldenV2Billing(t *testing.T) {
	c := parseGolden(t)
	look := func(provider, model, typ string) usage.Rates { return rates(c.Lookup(provider, model, typ).Values) }
	type tc struct {
		name   string
		r      usage.Rates
		counts usage.TokenCounts
		want   int64
	}
	rt := look("openai", "gpt-realtime-x", "realtime")
	live := look("google", "gemini-live-x", "realtime")
	tiered := look("openai", "gpt-tiered", "chat")
	spot := look("fireworks", "model-spot", "chat")
	for _, tc := range []tc{
		{
			// audio: 500 fresh x $32 + 100 cached x $0.40 + 400 out x $64;
			// text: 300 fresh x $4 (rate_in_text) + 100 cached x $0.40 (bare) + 100 out x $16 (bare).
			"realtime audio and text slices", rt,
			usage.TokenCounts{In: 1000, Out: 500, Cached: 200, Modalities: map[string]usage.TokenSlice{usage.SliceAudio: {In: 600, Out: 400, Cached: 100}}},
			(500*32e9 + 100*0.4e9 + 400*64e9 + 300*4e9 + 100*0.4e9 + 100*16e9) / 1e6,
		},
		{
			// audio in $3, image in $1, video has no rate: bare $0.50; audio out $12, text out $2.
			"modality fallback to bare rates", live,
			usage.TokenCounts{In: 2000, Out: 300, Modalities: map[string]usage.TokenSlice{
				usage.SliceAudio: {In: 1000, Out: 200}, usage.SliceImage: {In: 258}, usage.SliceVideo: {In: 500}}},
			(1000*3e9 + 258*1e9 + 500*0.5e9 + 242*0.5e9 + 200*12e9 + 100*2e9) / 1e6,
		},
		{
			"slices never bill more tokens than the totals", live,
			usage.TokenCounts{In: 100, Out: 10, Modalities: map[string]usage.TokenSlice{usage.SliceAudio: {In: 5000, Out: 900}}},
			(100*3e9 + 10*12e9) / 1e6,
		},
		{"no tier: plain rates", tiered, usage.TokenCounts{In: 1000, Out: 100, Cached: 200}, (800*2e9 + 200*0.5e9 + 100*8e9) / 1e6},
		{
			// explicit priority lines win for in/out; cached comes from the 2x modifier.
			"tier line beats modifier", tiered,
			usage.TokenCounts{In: 1000, Out: 100, Cached: 200, Conditions: map[string]string{"tier": "priority"}},
			(800*3.5e9 + 200*1e9 + 100*14e9) / 1e6,
		},
		{
			"private tier: modifier 1.4", tiered,
			usage.TokenCounts{In: 1000, Out: 100, Cached: 200, Conditions: map[string]string{"tier": "private"}},
			(800*2.8e9 + 200*0.7e9 + 100*11.2e9) / 1e6,
		},
		{
			// whole request at the long rates; priority: explicit combo for
			// in, long-prompt out x 2, cached from the tier modifier.
			"prompt_over plus tier", tiered,
			usage.TokenCounts{In: 300_000, Out: 1000, Cached: 100_000, Conditions: map[string]string{"tier": "priority"}},
			(200_000*7e9 + 100_000*1e9 + 1000*24e9) / 1e6,
		},
		{
			"prompt_over without tier", tiered, usage.TokenCounts{In: 300_000, Out: 1000},
			(300_000*4e9 + 1000*12e9) / 1e6,
		},
		{"spot tier line", spot, usage.TokenCounts{In: 1e6, Out: 1e6, Conditions: map[string]string{"tier": "spot"}}, 0.9e9},
		{"unknown tier: plain rates", spot, usage.TokenCounts{In: 1e6, Out: 1e6, Conditions: map[string]string{"tier": "flex"}}, 1.8e9},
	} {
		if got := usage.TokenPrice(tc.counts, tc.r); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}

	// Units.
	for _, u := range []struct {
		name  string
		r     usage.Rates
		use   usage.UnitUse
		conds map[string]string
		want  int64
		ok    bool
	}{
		{"one Lyria song", look("google", "lyria-3-pro", "music"), usage.UnitUse{Base: usage.LineItem, Quantity: 1, Attrs: map[string]string{"kind": "song"}}, nil, 80_000_000, true},
		{"Lyria clip", look("google", "lyria-3-pro", "music"), usage.UnitUse{Base: usage.LineItem, Quantity: 2, Attrs: map[string]string{"kind": "clip"}}, nil, 80_000_000, true},
		{"item without a kind line", look("google", "lyria-4", "music"), usage.UnitUse{Base: usage.LineItem, Quantity: 1, Attrs: map[string]string{"kind": "clip"}}, nil, 0, false},
		{"3 searches at $5 per 1,000", look("perplexity", "sonar-x", "search"), usage.UnitUse{Base: usage.LineSearches, Quantity: 3}, nil, 15_000_000, true},
		{"half an hour", look("xai", "voice-x", "realtime"), usage.UnitUse{Base: usage.LineHour, Quantity: 0.5}, nil, 1_500_000_000, true},
		{"10 s of audio", look("xai", "voice-x", "realtime"), usage.UnitUse{Base: usage.LineAudioSecond, Quantity: 10}, nil, 500_000, true},
		{"10 s of audio in the EU", look("xai", "voice-x", "realtime"), usage.UnitUse{Base: usage.LineAudioSecond, Quantity: 10}, map[string]string{"geo": "eu"}, 600_000, true},
		{"realtime transcription", look("together", "whisper-x", "stt"), usage.UnitUse{Base: usage.LineAudioMinute, Quantity: 2, Attrs: map[string]string{"mode": "realtime"}}, nil, 7_000_000, true},
		{"standard transcription", look("together", "whisper-x", "stt"), usage.UnitUse{Base: usage.LineAudioMinute, Quantity: 2}, nil, 3_000_000, true},
		{"batch OCR", look("mistral", "ocr-x", "ocr"), usage.UnitUse{Base: usage.LinePages, Quantity: 10, Attrs: map[string]string{"mode": "batch"}}, nil, 5_000_000, true},
		{"all prices unknown: unpriced, not free", look("newvendor", "all-unknown", "chat"), usage.UnitUse{Base: usage.LineRequest, Quantity: 1}, nil, 0, false},
	} {
		got, _, ok := u.r.PriceUnit(u.use.WithConditions(u.conds))
		if got != u.want || ok != u.ok {
			t.Errorf("%s: %d %v, want %d %v", u.name, got, ok, u.want, u.ok)
		}
	}
}

func v2Catalog(mutate func(v map[string]any)) []byte {
	v := map[string]any{
		"format": pricecatalog.FormatV2, "version": "1.2", "generated_at": "2026-11-16T00:00:00Z", "publisher": "X",
		"entries": []any{map[string]any{"provider": "p", "model": "m", "type": "chat", "lines": map[string]any{"rate_in_nanousd": 1},
			"source": map[string]any{"url": "https://x.example", "read_at": "2026-11-16"}}},
	}
	if mutate != nil {
		mutate(v)
	}
	b, _ := json.Marshal(v)
	return b
}

// What protects the catalog stays strict in format 2.
func TestParseV2Strict(t *testing.T) {
	if _, err := pricecatalog.Parse(v2Catalog(nil)); err != nil {
		t.Fatalf("good: %v", err)
	}
	entry := func(v map[string]any) map[string]any { return v["entries"].([]any)[0].(map[string]any) }
	for name, mutate := range map[string]func(map[string]any){
		"format 3":         func(v map[string]any) { v["format"] = "janus-price-catalog/3" },
		"version":          func(v map[string]any) { v["version"] = "v1" },
		"generated_at":     func(v map[string]any) { v["generated_at"] = "yesterday" },
		"publisher":        func(v map[string]any) { v["publisher"] = " " },
		"no source":        func(v map[string]any) { delete(entry(v), "source") },
		"no lines":         func(v map[string]any) { entry(v)["lines"] = map[string]any{} },
		"negative known":   func(v map[string]any) { entry(v)["lines"] = map[string]any{"rate_in_nanousd": -1} },
		"negative unknown": func(v map[string]any) { entry(v)["lines"] = map[string]any{"price_warp_nanousd": -1} },
		"multiply zero": func(v map[string]any) {
			entry(v)["modifiers"] = []any{map[string]any{"when": map[string]any{"tier": "x"}, "multiply": 0}}
		},
		"multiply negative": func(v map[string]any) {
			entry(v)["modifiers"] = []any{map[string]any{"when": map[string]any{"tier": "x"}, "multiply": -2}}
		},
		"upper provider":      func(v map[string]any) { entry(v)["provider"] = "OpenAI" },
		"upper type":          func(v map[string]any) { entry(v)["type"] = "Chat" },
		"duplicate":           func(v map[string]any) { v["entries"] = append(v["entries"].([]any), entry(v)) },
		"no model":            func(v map[string]any) { entry(v)["model"] = "" },
		"lines not an object": func(v map[string]any) { entry(v)["lines"] = []any{1} },
		"duplicate default": func(v map[string]any) {
			d := map[string]any{"provider": "p", "type": "chat", "lines": map[string]any{"rate_in_nanousd": 1}, "source": entry(v)["source"]}
			v["defaults"] = []any{d, d}
		},
		"default bad source": func(v map[string]any) {
			v["defaults"] = []any{map[string]any{"provider": "p", "type": "chat", "lines": map[string]any{"rate_in_nanousd": 1}, "source": map[string]any{"url": "ftp://x"}}}
		},
		"unknown-type default -1": func(v map[string]any) {
			v["defaults"] = []any{map[string]any{"provider": "p", "type": "warp", "lines": map[string]any{"x": -1}}}
		},
	} {
		if _, err := pricecatalog.Parse(v2Catalog(mutate)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A minor format version is still format 2.
	if c, err := pricecatalog.Parse(v2Catalog(func(v map[string]any) { v["format"] = "janus-price-catalog/2.7" })); err != nil || c.FormatMajor() != 2 {
		t.Fatalf("2.7: %v", err)
	}
}

// Format 1 is read exactly as before: nothing format 2 adds is accepted.
func TestParseV1StaysStrict(t *testing.T) {
	base := func(lines map[string]any, extra map[string]any) []byte {
		e := map[string]any{"provider": "p", "model": "m", "type": "chat", "lines": lines,
			"source": map[string]any{"url": "https://x.example", "read_at": "2026-11-16"}}
		for k, v := range extra {
			e[k] = v
		}
		b, _ := json.Marshal(map[string]any{"format": pricecatalog.Format, "version": "1", "generated_at": "2026-11-16T00:00:00Z",
			"publisher": "X", "entries": []any{e}, "defaults": []any{}})
		return b
	}
	if _, err := pricecatalog.Parse(base(map[string]any{"rate_in_nanousd": 1, "rate_in_nanousd@prompt_over=5": 2, "price_request_nanousd@tier=flex": 3}, nil)); err != nil {
		t.Fatalf("v1 good: %v", err)
	}
	for name, raw := range map[string][]byte{
		"item unit":        base(map[string]any{"price_item_nanousd@kind=song": 1}, nil),
		"ksearch":          base(map[string]any{"price_ksearch_nanousd": 1}, nil),
		"modality rate":    base(map[string]any{"rate_in_audio_nanousd": 1}, nil),
		"tier on a token":  base(map[string]any{"rate_in_nanousd@tier=priority": 1}, nil),
		"geo on a unit":    base(map[string]any{"price_request_nanousd@geo=us": 1}, nil),
		"mode on a unit":   base(map[string]any{"price_audio_minute_nanousd@mode=realtime": 1}, nil),
		"music type":       base(map[string]any{"rate_in_nanousd": 1}, map[string]any{"type": "music"}),
		"modifiers":        base(map[string]any{"rate_in_nanousd": 1}, map[string]any{"modifiers": []any{map[string]any{"when": map[string]any{"tier": "x"}, "multiply": 2}}}),
		"unknown field":    base(map[string]any{"rate_in_nanousd": 1}, map[string]any{"surprise": 1}),
		"unknown line":     base(map[string]any{"price_warp_nanousd": 1}, nil),
		"two token conds":  base(map[string]any{"rate_in_nanousd@prompt_over=5,tier=x": 1}, nil),
		"float price":      base(map[string]any{"rate_in_nanousd": 1.5}, nil),
		"label type":       base(map[string]any{"rate_in_nanousd": 1}, map[string]any{"type": "hologram"}),
		"mixed known+bad":  base(map[string]any{"rate_in_nanousd": 1, "rate_out_smell_nanousd": 1}, nil),
		"text modality":    base(map[string]any{"rate_out_text_nanousd": 1}, nil),
		"audio second":     base(map[string]any{"price_audio_second_nanousd": 1}, nil),
		"hour":             base(map[string]any{"price_hour_nanousd": 1}, nil),
		"kind on an image": base(map[string]any{"price_image_nanousd@kind=x": 1}, nil),
	} {
		if _, err := pricecatalog.Parse(raw); err == nil {
			t.Errorf("v1 %s: accepted", name)
		}
	}
	// The bundled catalog is format 1 and parses with nothing skipped.
	b, err := pricecatalog.Bundled()
	if err != nil || b.FormatMajor() != 1 || b.NotUnderstood.Count != 0 {
		t.Fatalf("bundled: %v %+v", err, b)
	}
	if !strings.HasPrefix(pricecatalog.DefaultV2URL, "https://janusedge.com/") {
		t.Fatal(pricecatalog.DefaultV2URL)
	}
}
