package secgw

import (
	"encoding/json"
	"slices"

	"github.com/torvanis/janus/internal/store"
)

// floorOptions combines the options of a check a mandatory policy holds with
// those of a more specific policy, so that the second can only add: lists are
// joined, limits take the stricter value. It also names the first relaxation
// it refused ("" when none). Content safety has a rule of its own
// (mergeCategories). Options that do not decide what is caught follow the
// more specific policy.
func floorOptions(kind store.SecgwCheckKind, floor, cand json.RawMessage) (json.RawMessage, string) {
	f, c := map[string]any{}, map[string]any{}
	_ = json.Unmarshal(floor, &f)
	_ = json.Unmarshal(cand, &c)
	out := map[string]any{}
	for k, v := range f {
		out[k] = v
	}
	for k, v := range c {
		out[k] = v
	}
	m := optionMerge{floor: f, cand: c, out: out}
	switch kind {
	case store.SecgwCheckTerms:
		m.union("term_list_ids", "term list")
	case store.SecgwCheckPII:
		m.union("classes", "personal data class")
		m.either("allow_bare_ssn")
	case store.SecgwCheckSecrets:
		m.common("disable_rules")
		m.extraRules()
	case store.SecgwCheckShape:
		for _, k := range []string{"max_messages", "max_body_bytes", "max_image_parts", "max_tools"} {
			m.smallerLimit(k)
		}
		m.either("deny_system_from_service_tokens")
	case store.SecgwCheckPromptInjection:
		// The default threshold depends on the classifier, which is known
		// only when the check runs: thresholdIn compares with it there.
		if ft, ct := number(f["threshold"]), number(c["threshold"]); ft > 0 && ct > 0 {
			out["threshold"] = min(ft, ct)
			if ct > ft {
				m.refuse("cannot raise the threshold")
			}
		} else if ft > 0 || ct > 0 {
			out["threshold"], out[thresholdOrDefault] = max(ft, ct), true
		}
		if f[thresholdOrDefault] == true {
			out[thresholdOrDefault] = true
		}
		m.longerTimeout(250)
	case store.SecgwCheckImageSafety, store.SecgwCheckVideoSafety:
		fo, co := store.ParseImageSafetyOptions(floor), store.ParseImageSafetyOptions(cand)
		m.floor["categories"], m.cand["categories"] = anyList(fo.Categories), anyList(co.Categories)
		m.union("categories", "category")
		out["threshold"] = min(fo.Threshold, co.Threshold)
		if co.Threshold > fo.Threshold {
			m.refuse("cannot raise the threshold")
		}
		m.longerTimeout(0)
	}
	if len(out) == 0 {
		return nil, m.refused
	}
	merged, _ := json.Marshal(out)
	return merged, m.refused
}

// sameItems reports whether two policies' checks look for some of the same
// things, so that the milder mode of one of them is overruled there.
func sameItems(kind store.SecgwCheckKind, a, b json.RawMessage) bool {
	am, bm := map[string]any{}, map[string]any{}
	_ = json.Unmarshal(a, &am)
	_ = json.Unmarshal(b, &bm)
	meet := func(x, y []string) bool {
		return len(x) == 0 || len(y) == 0 || slices.ContainsFunc(x, func(s string) bool { return slices.Contains(y, s) })
	}
	switch kind {
	case store.SecgwCheckTerms:
		return meet(stringList(am["term_list_ids"]), stringList(bm["term_list_ids"]))
	case store.SecgwCheckPII:
		return meet(stringList(am["classes"]), stringList(bm["classes"]))
	case store.SecgwCheckShape:
		for k, v := range am {
			if v == true && bm[k] == true || number(v) > 0 && number(bm[k]) > 0 {
				return true
			}
		}
		return false
	case store.SecgwCheckContentSafety:
		var x, y ContentSafetyOptions
		_ = json.Unmarshal(a, &x)
		_ = json.Unmarshal(b, &y)
		if methodOf(x) != methodOf(y) {
			return false
		}
		if x.usesCategories() {
			return slices.ContainsFunc(x.Safety, func(s string) bool { return slices.Contains(y.Safety, s) })
		}
		return meet(x.Categories, y.Categories)
	case store.SecgwCheckImageSafety, store.SecgwCheckVideoSafety:
		// Every such check has sexual_minors, which blocks in any mode.
		return slices.ContainsFunc(store.ParseImageSafetyOptions(a).Categories, func(s string) bool {
			return s != store.ImageSexualMinors && slices.Contains(store.ParseImageSafetyOptions(b).Categories, s)
		})
	}
	return true
}

const (
	// thresholdOrDefault: the threshold in force is the smaller of the option
	// and the classifier's default, because one of the two merged policies
	// left it at the default.
	thresholdOrDefault = "threshold_or_default"
	// alsoExtraRules shows the custom secret rules of the other merged
	// policies; every policy's own set is searched for.
	alsoExtraRules = "also_extra_rules_toml"
)

// thresholdIn is an injection check's threshold, given its classifier's
// default.
func thresholdIn(options json.RawMessage, def float64) float64 {
	var o struct {
		Threshold float64 `json:"threshold"`
		OrDefault bool    `json:"threshold_or_default"`
	}
	if len(options) == 0 || json.Unmarshal(options, &o) != nil || o.Threshold <= 0 {
		return def
	}
	if o.OrDefault {
		return min(o.Threshold, def)
	}
	return o.Threshold
}

type optionMerge struct {
	floor, cand, out map[string]any
	refused          string
}

func (m *optionMerge) refuse(what string) {
	if m.refused == "" {
		m.refused = what
	}
}

// union joins two lists of what to look for. An empty list means everything.
func (m *optionMerge) union(key, noun string) {
	f, c := stringList(m.floor[key]), stringList(m.cand[key])
	if len(f) == 0 || len(c) == 0 {
		if len(c) > 0 {
			m.refuse("cannot narrow the check to one " + noun)
		}
		delete(m.out, key)
		return
	}
	joined := slices.Clone(c)
	for _, x := range f {
		if !slices.Contains(joined, x) {
			m.refuse("cannot remove mandatory " + noun + " " + x)
			joined = append(joined, x)
		}
	}
	m.out[key] = joined
}

// common keeps only the exceptions both policies make.
func (m *optionMerge) common(key string) {
	f, c := stringList(m.floor[key]), stringList(m.cand[key])
	both := []string{}
	for _, x := range c {
		if slices.Contains(f, x) {
			both = append(both, x)
		} else {
			m.refuse("cannot switch off mandatory rule " + x)
		}
	}
	if len(both) == 0 {
		delete(m.out, key)
		return
	}
	m.out[key] = both
}

// either switches on what one of the two policies switches on.
func (m *optionMerge) either(key string) {
	if m.floor[key] == true && m.cand[key] != true {
		m.out[key] = true
	}
}

// smallerLimit keeps the smaller of two limits; 0 is no limit.
func (m *optionMerge) smallerLimit(key string) {
	f, c := number(m.floor[key]), number(m.cand[key])
	if f > 0 && (c <= 0 || c > f) {
		m.out[key] = f
		if c > f {
			m.refuse("cannot raise " + key)
		}
	}
}

// longerTimeout keeps the longer time the classifier has: a shorter one could
// make a check that lets requests through on failure never finish.
func (m *optionMerge) longerTimeout(def float64) {
	const key = "timeout_ms"
	at := func(v any) float64 {
		if n := number(v); n > 0 {
			return n
		}
		return def
	}
	if f := at(m.floor[key]); f > at(m.cand[key]) {
		m.out[key] = f
		m.refuse("cannot shorten timeout_ms")
	}
}

func (m *optionMerge) extraRules() {
	const key = "extra_rules_toml"
	sets := []string{}
	add := func(v any) {
		if s, _ := v.(string); s != "" && !slices.Contains(sets, s) {
			sets = append(sets, s)
		}
	}
	add(m.cand[key])
	add(m.floor[key])
	for _, s := range stringList(m.floor[alsoExtraRules]) {
		add(s)
	}
	delete(m.out, alsoExtraRules)
	if len(sets) > 0 {
		m.out[key] = sets[0]
	}
	if len(sets) > 1 {
		m.out[alsoExtraRules] = sets[1:]
	}
}

func number(v any) float64 { n, _ := v.(float64); return n }

func stringList(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func anyList(v []string) []any {
	out := make([]any, len(v))
	for i, s := range v {
		out[i] = s
	}
	return out
}
