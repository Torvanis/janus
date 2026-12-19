package usage

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Price lines.
//
// A model's price is the five per-million-token rates (Rates) plus any
// number of price lines. A line is a key and a price in nano-USD:
//
//	<base>                      price_video_second_nanousd
//	<base>@<cond>=<v>,<cond>=<v> price_image_nanousd@quality=high,size=1024x1024
//	                            rate_in_nanousd@prompt_over=272000
//	                            rate_in_audio_nanousd@tier=priority
//
// A base is either a token rate (per million tokens: one of the five, or
// one of them for a single modality, rate_<dir>_<modality>_nanousd) or a
// unit price (per image, per second of video, …). Conditions say when the
// line applies. The five unconditional token rates are not lines: they
// stay where they always were, and ComputeCostAll prices them as it always
// did. A token rate for one modality is a line even without a condition.

// Unit price bases, and what one unit is.
const (
	LineImage       = "price_image_nanousd"        // per image
	LineVideoSecond = "price_video_second_nanousd" // per second of video
	LineAudioMinute = "price_audio_minute_nanousd" // per minute of audio
	LineCharacters  = "price_mchar_nanousd"        // per million characters
	LinePages       = "price_kpage_nanousd"        // per thousand pages
	LineRequest     = "price_request_nanousd"      // per request
	LineItem        = "price_item_nanousd"         // per generated item (a song, …; condition kind)
	LineAudioSecond = "price_audio_second_nanousd" // per second of audio
	LineSearches    = "price_ksearch_nanousd"      // per thousand searches or grounding calls
	LineHour        = "price_hour_nanousd"         // per hour (sessions)
)

// Conditions a line may carry.
const (
	CondPromptOver = "prompt_over" // the prompt has more than this many tokens (token rates only)
	CondQuality    = "quality"
	CondSize       = "size"
	CondResolution = "resolution"
	CondAudio      = "audio" // "yes" or "no": video with or without sound
	CondTier       = "tier"  // the service tier the provider used (priority, flex, private, …)
	CondGeo        = "geo"   // where the provider ran the request (data residency: us, eu, …)
	CondMode       = "mode"  // realtime, batch or standard (unit lines)
	CondKind       = "kind"  // what kind of item was generated (song, …; price_item_nanousd)
)

// Token directions and modalities of a token rate base
// rate_<dir>[_<modality>]_nanousd.
var (
	tokenDirs       = []string{"in", "out", "cached", "cache_write_5m", "cache_write_1h"}
	tokenModalities = []string{"text", "audio", "image", "video"}
)

var tokenRateBases = []string{"rate_in_nanousd", "rate_out_nanousd", "rate_cached_nanousd", "rate_cache_write_5m_nanousd", "rate_cache_write_1h_nanousd"}

var unitBases = []string{LineImage, LineVideoSecond, LineAudioMinute, LineCharacters, LinePages, LineRequest,
	LineItem, LineAudioSecond, LineSearches, LineHour}

var unitConditions = map[string]bool{CondQuality: true, CondSize: true, CondResolution: true, CondAudio: true, CondTier: true,
	CondGeo: true, CondMode: true, CondKind: true}

var tokenConditions = map[string]bool{CondPromptOver: true, CondTier: true, CondGeo: true}

// ModifierConditions are the conditions a modifier may name (Modifier.When).
var ModifierConditions = map[string]bool{CondTier: true, CondGeo: true}

var conditionValue = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// ValidConditionValue reports whether v may be a condition's value.
func ValidConditionValue(v string) bool { return conditionValue.MatchString(v) }

// Line is a parsed line key.
type Line struct {
	Base       string
	Conditions map[string]string
}

// IsTokenRate reports whether base is one of the five token rates.
func IsTokenRate(base string) bool {
	for _, b := range tokenRateBases {
		if b == base {
			return true
		}
	}
	return false
}

// TokenRateParts splits a token rate base into its direction (in, out,
// cached, cache_write_5m, cache_write_1h) and modality ("" for the five
// bare rates; text, audio, image or video). ok is false when base is not a
// token rate.
func TokenRateParts(base string) (dir, modality string, ok bool) {
	rest, found := strings.CutPrefix(base, "rate_")
	if !found {
		return "", "", false
	}
	rest, found = strings.CutSuffix(rest, "_nanousd")
	if !found {
		return "", "", false
	}
	for _, d := range tokenDirs {
		if rest == d {
			return d, "", true
		}
		if m, ok := strings.CutPrefix(rest, d+"_"); ok {
			for _, known := range tokenModalities {
				if m == known {
					return d, m, true
				}
			}
		}
	}
	return "", "", false
}

// TokenRateBase is the base of a token rate for a direction and modality
// ("" modality: one of the five bare rates).
func TokenRateBase(dir, modality string) string {
	if modality == "" {
		return "rate_" + dir + "_nanousd"
	}
	return "rate_" + dir + "_" + modality + "_nanousd"
}

// IsUnitBase reports whether base is a unit price base.
func IsUnitBase(base string) bool {
	for _, b := range unitBases {
		if b == base {
			return true
		}
	}
	return false
}

// ParseLine reads and validates a line key. A bare token rate (one of the
// five, no condition) is not a line and is refused here.
func ParseLine(key string) (Line, error) {
	l, err := parseKey(key)
	if err != nil {
		return l, err
	}
	if IsTokenRate(l.Base) && len(l.Conditions) == 0 {
		return l, fmt.Errorf("%q is a token rate, not a price line", l.Base)
	}
	return l, nil
}

// parseKey reads any price key, the five bare token rates included.
func parseKey(key string) (Line, error) {
	base, rest, conditional := strings.Cut(key, "@")
	l := Line{Base: base, Conditions: map[string]string{}}
	_, _, token := TokenRateParts(base)
	unit := IsUnitBase(base)
	if !token && !unit {
		return l, fmt.Errorf("unknown price unit %q", base)
	}
	if !conditional {
		return l, nil
	}
	for _, part := range strings.Split(rest, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok || !conditionValue.MatchString(v) {
			return l, fmt.Errorf("condition %q must be name=value, the value lower-case letters, digits, dot, dash or underscore", part)
		}
		if _, dup := l.Conditions[k]; dup {
			return l, fmt.Errorf("condition %q is given twice", k)
		}
		switch {
		case token && k == CondPromptOver:
			if n, err := strconv.ParseInt(v, 10, 64); err != nil || n <= 0 {
				return l, fmt.Errorf("prompt_over must be a positive number of tokens")
			}
		case token && tokenConditions[k]:
		case !token && unitConditions[k]:
		default:
			return l, fmt.Errorf("condition %q does not apply to %s", k, base)
		}
		l.Conditions[k] = v
	}
	if l.Key() != key {
		return l, fmt.Errorf("conditions must be in alphabetical order: %s", l.Key())
	}
	return l, nil
}

// Key is the canonical key: conditions in alphabetical order.
func (l Line) Key() string {
	if len(l.Conditions) == 0 {
		return l.Base
	}
	names := make([]string, 0, len(l.Conditions))
	for k := range l.Conditions {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, k := range names {
		parts[i] = k + "=" + l.Conditions[k]
	}
	return l.Base + "@" + strings.Join(parts, ",")
}

// ForPrompt returns the token rates that apply to a prompt of this size.
// The size is the whole prompt (TokenCounts.In: every input token, cached or
// not, cache writes included), which is what providers compare with their
// thresholds — Anthropic: "A request's prompt length counts all of its input
// tokens, including cache reads and cache writes"
// (platform.claude.com/docs/en/about-claude/pricing#long-context-pricing).
// Providers that charge more for long prompts charge the whole request at
// the higher rates once the prompt passes the threshold; a rate the
// threshold does not name keeps its ordinary price. With several
// thresholds the highest one passed applies. It reads only lines whose
// sole condition is prompt_over; TokenPrice also weighs service tier,
// location and modality.
func (r Rates) ForPrompt(promptTokens int64) Rates {
	best := int64(0)
	for key := range r.Lines {
		l, err := ParseLine(key)
		if err != nil || !IsTokenRate(l.Base) || len(l.Conditions) != 1 {
			continue
		}
		if n, _ := strconv.ParseInt(l.Conditions[CondPromptOver], 10, 64); promptTokens > n && n > best {
			best = n
		}
	}
	if best == 0 {
		return r
	}
	suffix := "@" + CondPromptOver + "=" + strconv.FormatInt(best, 10)
	for _, f := range []struct {
		base string
		rate *int64
	}{{"rate_in_nanousd", &r.InNano}, {"rate_out_nanousd", &r.OutNano}, {"rate_cached_nanousd", &r.CachedNano},
		{"rate_cache_write_5m_nanousd", &r.CacheWrite5mNano}, {"rate_cache_write_1h_nanousd", &r.CacheWrite1hNano}} {
		if v, ok := r.Lines[f.base+suffix]; ok {
			*f.rate = v
		}
	}
	return r
}

// UnitPrice finds the line that prices one unit of base for a request with
// these attributes: the line whose conditions all hold, the one with the
// most conditions when several do. ok is false when no line applies, which
// is "not priced", never "free".
func (r Rates) UnitPrice(base string, attrs map[string]string) (nano int64, key string, ok bool) {
	bestN := -1
	for k, v := range r.Lines {
		l, err := ParseLine(k)
		if err != nil || l.Base != base {
			continue
		}
		holds := true
		for name, want := range l.Conditions {
			holds = holds && attrs[name] == want
		}
		if !holds {
			continue
		}
		if n := len(l.Conditions); n > bestN || (n == bestN && k < key) {
			bestN, nano, key, ok = n, v, k, true
		}
	}
	return nano, key, ok
}

// Scaled multiplies every rate and line by factor (batch discounts).
func (r Rates) Scaled(factor float64) Rates {
	out := r
	out.InNano, out.OutNano, out.CachedNano = int64(float64(r.InNano)*factor), int64(float64(r.OutNano)*factor), int64(float64(r.CachedNano)*factor)
	out.CacheWrite5mNano, out.CacheWrite1hNano = int64(float64(r.CacheWrite5mNano)*factor), int64(float64(r.CacheWrite1hNano)*factor)
	if r.Lines != nil {
		out.Lines = make(map[string]int64, len(r.Lines))
		for k, v := range r.Lines {
			out.Lines[k] = int64(float64(v) * factor)
		}
	}
	return out
}
