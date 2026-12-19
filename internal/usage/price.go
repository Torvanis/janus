package usage

import (
	"math"
	"sort"
	"strconv"
)

// Token pricing by modality, billing condition and modifier.
//
// A request's tokens may be priced in slices: the audio, image and video
// parts of its input and output at the model's rates for that modality
// (rate_in_audio_nanousd, …), the rest at the text rates. A modality
// without its own rate falls back to the bare rate of the same direction,
// so a model priced by the five rates alone bills exactly as before.
//
// Token rates and unit lines may also depend on the request's billing
// conditions (TokenCounts.Conditions, UnitUse.Attrs): the service tier the
// provider used (tier=priority, flex, private, …) and where it ran the
// request (geo=us, …). The line whose conditions all hold and that names
// the most of them wins, so an explicit line for a condition always beats
// the plain one; long-prompt thresholds (prompt_over) still pick the
// highest threshold the prompt passes for the whole request.

// Modalities a token slice may be keyed by (TokenCounts.Modalities). Text
// is never keyed: it is whatever the slices leave.
const (
	SliceAudio = "audio"
	SliceImage = "image"
	SliceVideo = "video"
)

// sliceOrder is the order slices take their share of the totals.
var sliceOrder = []string{SliceAudio, SliceImage, SliceVideo}

// TokenSlice is the part of a request's tokens of one modality, in the
// convention of TokenCounts: In is that modality's whole prompt part,
// Cached and the cache writes are parts of In.
type TokenSlice struct {
	In           int64
	Out          int64
	Cached       int64
	CacheWrite5m int64
	CacheWrite1h int64
}

// tokenRateLine is one candidate price for a token direction.
type tokenRateLine struct {
	dir, modality string
	conds         map[string]string
	key           string
	value         int64
}

// tokenSelector picks each slice's five rates for one request.
type tokenSelector struct {
	lines []tokenRateLine
	conds map[string]string
	best  int64 // the highest prompt_over threshold the prompt passes
}

func (r Rates) tokenSelector(promptTokens int64, conds map[string]string) tokenSelector {
	s := tokenSelector{conds: conds}
	for _, f := range []struct {
		dir string
		v   int64
	}{{"in", r.InNano}, {"out", r.OutNano}, {"cached", r.CachedNano}, {"cache_write_5m", r.CacheWrite5mNano}, {"cache_write_1h", r.CacheWrite1hNano}} {
		s.lines = append(s.lines, tokenRateLine{dir: f.dir, key: TokenRateBase(f.dir, ""), value: f.v})
	}
	for key, v := range r.Lines {
		l, err := parseKey(key)
		if err != nil {
			continue
		}
		dir, modality, ok := TokenRateParts(l.Base)
		if !ok || (modality == "" && len(l.Conditions) == 0) {
			continue
		}
		s.lines = append(s.lines, tokenRateLine{dir: dir, modality: modality, conds: l.Conditions, key: key, value: v})
	}
	for _, l := range s.lines {
		raw, ok := l.conds[CondPromptOver]
		if !ok || !s.holdsExcept(l, CondPromptOver) {
			continue
		}
		if n, _ := strconv.ParseInt(raw, 10, 64); promptTokens > n && n > s.best {
			s.best = n
		}
	}
	return s
}

// holdsExcept reports whether every condition of l but skip holds.
func (s tokenSelector) holdsExcept(l tokenRateLine, skip string) bool {
	for name, want := range l.conds {
		if name == skip {
			continue
		}
		if name == CondPromptOver {
			if n, _ := strconv.ParseInt(want, 10, 64); n != s.best || n == 0 {
				return false
			}
			continue
		}
		if s.conds[name] != want {
			return false
		}
	}
	return true
}

// pick returns the price of dir for one modality ("" = the bare rates) and
// the key of the line that set it.
func (s tokenSelector) pick(dir, modality string) (int64, string, bool) {
	bestN, value, key, ok := -1, int64(0), "", false
	for _, l := range s.lines {
		if l.dir != dir || l.modality != modality || !s.holdsExcept(l, "") {
			continue
		}
		if n := len(l.conds); n > bestN || (n == bestN && l.key < key) {
			bestN, value, key, ok = n, l.value, l.key, true
		}
	}
	return value, key, ok
}

// rates are the five rates for one slice: the modality's own lines when
// one applies, else the bare rates; keys are the lines that set them, in
// tokenDirs order (the order of the Rates fields).
func (s tokenSelector) rates(modality string) (Rates, [5]string) {
	var out Rates
	var keys [5]string
	for i, rate := range []*int64{&out.InNano, &out.OutNano, &out.CachedNano, &out.CacheWrite5mNano, &out.CacheWrite1hNano} {
		v, key, ok := s.pick(tokenDirs[i], modality)
		if !ok {
			v, key, _ = s.pick(tokenDirs[i], "")
		}
		*rate, keys[i] = v, key
	}
	return out, keys
}

// TokenCharge is one part of a request's token bill: how many tokens of
// one modality and direction were priced, at which rate (nano-USD per 1M
// tokens) and by which line. What TokenPriceDetail returns beside the
// total, so the request log can say what was billed.
type TokenCharge struct {
	// Modality is "text", SliceAudio, SliceImage or SliceVideo.
	Modality string `json:"modality"`
	// Kind is the token direction: "in" (fresh input), "out", "cached",
	// "cache_write_5m" or "cache_write_1h".
	Kind     string `json:"kind"`
	Tokens   int64  `json:"tokens"`
	RateNano int64  `json:"rate_nanousd"`
	// Line is the price line's key (rate_in_audio_nanousd@tier=flex, …).
	Line string `json:"line"`
}

// charges lists the non-zero parts of one slice priced at rates/keys.
func charges(modality string, t TokenSlice, r Rates, keys [5]string) []TokenCharge {
	in := max(0, t.In)
	w5m := min(max(0, t.CacheWrite5m), in)
	w1h := min(max(0, t.CacheWrite1h), in-w5m)
	cached := min(max(0, t.Cached), in-w5m-w1h)
	fresh := in - w5m - w1h - cached
	var out []TokenCharge
	for i, part := range []struct {
		n, rate int64
	}{{fresh, r.InNano}, {max(0, t.Out), r.OutNano}, {cached, r.CachedNano}, {w5m, r.CacheWrite5mNano}, {w1h, r.CacheWrite1hNano}} {
		if part.n > 0 {
			out = append(out, TokenCharge{Modality: modality, Kind: tokenDirs[i], Tokens: part.n, RateNano: part.rate, Line: keys[i]})
		}
	}
	return out
}

// TokenPrice is what Janus charges for a request's tokens at these rates.
// The text part (everything t.Modalities does not claim) bills at the text
// rates, each modality slice at that modality's rates with the bare rates
// standing in for any it lacks; every rate is the one for the prompt's size
// (a provider that charges more for long prompts charges the whole request
// at the higher rates once the whole prompt passes the threshold) and the
// request's billing conditions. The proxy bills with it, and it prices
// Janus's own estimate of a call whose cost the provider quoted, so the two
// can never be computed differently.
//
// Without slices, conditions or such lines it equals
// ComputeCostAll(t, r.ForPrompt(t.In)) to the nano-dollar: every slice's
// products are summed before the one truncating division.
func TokenPrice(t TokenCounts, r Rates) int64 {
	total, _ := tokenPrice(t, r, false)
	return total
}

// TokenPriceDetail is TokenPrice and the charges it is made of (only the
// non-zero ones), in slice order with text last.
func TokenPriceDetail(t TokenCounts, r Rates) (int64, []TokenCharge) {
	return tokenPrice(t, r, true)
}

func tokenPrice(t TokenCounts, r Rates, detail bool) (int64, []TokenCharge) {
	var lines []TokenCharge
	sel := r.tokenSelector(t.In, t.Conditions)
	text := TokenSlice{In: t.In, Out: t.Out, Cached: t.Cached, CacheWrite5m: t.CacheWrite5m, CacheWrite1h: t.CacheWrite1h}
	var total int64
	for _, m := range sliceOrder {
		s, ok := t.Modalities[m]
		if !ok {
			continue
		}
		// A slice never claims more than is left: bad data cannot bill a
		// token twice.
		part := TokenSlice{
			In:           min(max(0, s.In), max(0, text.In)),
			Out:          min(max(0, s.Out), max(0, text.Out)),
			Cached:       min(max(0, s.Cached), max(0, text.Cached)),
			CacheWrite5m: min(max(0, s.CacheWrite5m), max(0, text.CacheWrite5m)),
			CacheWrite1h: min(max(0, s.CacheWrite1h), max(0, text.CacheWrite1h)),
		}
		text.In, text.Out, text.Cached = text.In-part.In, text.Out-part.Out, text.Cached-part.Cached
		text.CacheWrite5m, text.CacheWrite1h = text.CacheWrite5m-part.CacheWrite5m, text.CacheWrite1h-part.CacheWrite1h
		rates, keys := sel.rates(m)
		total += costNumerator(part, rates)
		if detail {
			lines = append(lines, charges(m, part, rates, keys)...)
		}
	}
	rates, keys := sel.rates("text")
	if detail {
		lines = append(lines, charges("text", text, rates, keys)...)
	}
	return (total + costNumerator(text, rates)) / TokensPerRateUnit, lines
}

// Modifier multiplies a model's prices when a request meets its
// conditions: a surcharge or discount a provider states as a percentage
// (OpenAI private inference +40%: When tier=private, Multiply 1.4).
// When names CondTier and/or CondGeo (ModifierConditions).
type Modifier struct {
	When     map[string]string
	Multiply float64
}

// MaxModifiers is how many modifiers one model's prices combine; a price
// catalog skips (and counts) any beyond it.
const MaxModifiers = 8

// ApplyModifiers writes modifiers out as explicit lines, so billing,
// the model editor and price history see ordinary lines. For every price
// (the five bare rates included) and every combination of modifiers whose
// conditions the price does not already name, it adds the price with
// those conditions at the price times every modifier the combination
// meets. An explicit line always wins: a key the input already has is
// never written, and a line derived from a more specific price (one with
// more conditions of its own) beats one derived from a plainer price.
// Keys that are not prices (context_window) pass through unchanged. The
// input is not modified.
func ApplyModifiers(lines map[string]int64, mods []Modifier) map[string]int64 {
	out := make(map[string]int64, len(lines))
	for k, v := range lines {
		out[k] = v
	}
	if len(mods) == 0 {
		return out
	}
	if len(mods) > MaxModifiers {
		mods = mods[:MaxModifiers]
	}
	type source struct {
		key  string
		line Line
		v    int64
	}
	var sources []source
	for k, v := range lines {
		if l, err := parseKey(k); err == nil {
			sources = append(sources, source{k, l, v})
		}
	}
	sort.Slice(sources, func(i, j int) bool {
		a, b := sources[i], sources[j]
		if len(a.line.Conditions) != len(b.line.Conditions) {
			return len(a.line.Conditions) > len(b.line.Conditions)
		}
		return a.key < b.key
	})
	for _, src := range sources {
		var apply []Modifier
		for _, m := range mods {
			free := len(m.When) > 0
			for name := range m.When {
				if _, named := src.line.Conditions[name]; named {
					free = false
				}
			}
			if free {
				apply = append(apply, m)
			}
		}
		for mask := 1; mask < 1<<len(apply); mask++ {
			union, consistent := map[string]string{}, true
			for i, m := range apply {
				if mask&(1<<i) == 0 {
					continue
				}
				for name, v := range m.When {
					if have, ok := union[name]; ok && have != v {
						consistent = false
					}
					union[name] = v
				}
			}
			if !consistent {
				continue
			}
			conds := make(map[string]string, len(src.line.Conditions)+len(union))
			for k, v := range src.line.Conditions {
				conds[k] = v
			}
			for k, v := range union {
				conds[k] = v
			}
			key := Line{Base: src.line.Base, Conditions: conds}.Key()
			if _, taken := out[key]; taken {
				continue
			}
			factor := 1.0
			for _, m := range apply {
				meets := true
				for name, v := range m.When {
					meets = meets && union[name] == v
				}
				if meets {
					factor *= m.Multiply
				}
			}
			price := math.Round(float64(src.v) * factor)
			if price < 0 || price >= math.MaxInt64/2 {
				continue
			}
			out[key] = int64(price)
		}
	}
	return out
}
