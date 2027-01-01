package secgw

import (
	"slices"
	"strings"

	"github.com/torvanis/janus/internal/secgw/detect"
	"github.com/torvanis/janus/internal/store"
)

// A mandatory organization policy is combined with the more specific ones
// that switch on the same check, and each of them only adds: every class,
// term list, rule, category, limit and direction keeps the mode of the policy
// that brought it. So a combined check keeps the policies' own checks
// (Parts), and what is found is treated as the strictest part that looks for
// it says: never milder than one policy alone, never stricter than the
// strictest one that covers it. The fields of the combined check itself are
// the union, with the strictest mode, for what cannot be told apart by item:
// what a classifier is asked, and whether anything can be stopped at all.

// strictestFirst orders parts by mode. Among equals the less specific policy
// comes first, so a finding both cover is the organization's.
func strictestFirst(parts []ResolvedCheck) []ResolvedCheck {
	out := slices.Clone(parts)
	slices.SortStableFunc(out, func(a, b ResolvedCheck) int {
		if d := modeRank[b.Mode] - modeRank[a.Mode]; d != 0 {
			return d
		}
		return a.nth - b.nth
	})
	return out
}

// combine is several policies' checks of one kind as one check.
func combine(parts []ResolvedCheck) ResolvedCheck {
	out := combineAll(parts)
	if len(parts) > 1 {
		out.requests = combineFor(parts, store.SecgwDirectionIngress)
		out.replies = combineFor(parts, store.SecgwDirectionEgress)
	}
	return out
}

func combineAll(parts []ResolvedCheck) ResolvedCheck {
	parts = slices.Clone(parts)
	slices.SortStableFunc(parts, func(a, b ResolvedCheck) int { return a.nth - b.nth })
	out := parts[0]
	for _, p := range parts[1:] {
		out, _ = tighten(out, p)
	}
	if len(parts) > 1 {
		out.Parts = strictestFirst(parts)
	}
	return out
}

// combineFor combines the parts that look at one direction; nil when none
// does.
func combineFor(parts []ResolvedCheck, direction string) *ResolvedCheck {
	var own []ResolvedCheck
	for _, p := range parts {
		if p.covers(direction) {
			own = append(own, p)
		}
	}
	if len(own) == 0 {
		return nil
	}
	out := combineAll(own)
	out.Direction = direction
	return &out
}

func (c ResolvedCheck) covers(direction string) bool {
	return c.Direction == store.SecgwDirectionBoth || c.Direction == direction
}

// Each lists the policies' own checks this one is made of, the strictest
// first: the first one that looks for something decides what happens to it.
func (c ResolvedCheck) Each() []ResolvedCheck {
	if len(c.Parts) == 0 {
		return []ResolvedCheck{c}
	}
	return c.Parts
}

// Beyond is the part of c that ran did not contain: the policies that have
// not looked yet. ok is false when there is none.
func (c ResolvedCheck) Beyond(ran ResolvedCheck) (rest ResolvedCheck, ok bool) {
	var left []ResolvedCheck
	for _, p := range c.Each() {
		if !slices.ContainsFunc(ran.Each(), func(r ResolvedCheck) bool { return r.BindingID == p.BindingID && r.PolicyID == p.PolicyID }) {
			left = append(left, p)
		}
	}
	switch len(left) {
	case 0:
		return ResolvedCheck{}, false
	case len(c.Each()):
		return c, true
	}
	return combine(left), true
}

// ModelChecks is c as a classifier has to be asked: once, unless policies ask
// by different methods.
func (c ResolvedCheck) ModelChecks() []ResolvedCheck {
	return c.splitBy(func(p ResolvedCheck) string { return methodOf(contentSafetyOptions(p)) })
}

// byCoverage splits c by the text its parts have a decision model judge. The
// parts share c's classifier.
func (c ResolvedCheck) byCoverage(replies bool) []ResolvedCheck {
	out := c.splitBy(func(p ResolvedCheck) string {
		cov, key := coverageOf(p), ""
		if cov.JudgeScope == store.SecgwJudgeConversation && !replies {
			key = "conversation"
		}
		if cov.LongText == store.SecgwLongTextWindows {
			key += " windows"
		}
		return key
	})
	for i := range out {
		out[i].ClassifierModelID = c.ClassifierModelID
	}
	return out
}

func (c ResolvedCheck) splitBy(key func(ResolvedCheck) string) []ResolvedCheck {
	var order []string
	groups := map[string][]ResolvedCheck{}
	for _, p := range c.Parts {
		k := key(p)
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], p)
	}
	if len(order) < 2 {
		return []ResolvedCheck{c}
	}
	out := make([]ResolvedCheck, len(order))
	for i, k := range order {
		out[i] = combineAll(groups[k])
	}
	return out
}

// reachedBy is the strictest part whose threshold a classifier's score
// reaches. def is the classifier's default threshold.
func (c ResolvedCheck) reachedBy(score, def float64) (ResolvedCheck, bool) {
	for _, p := range c.Each() {
		if score >= thresholdIn(p.Options, def) {
			return p, true
		}
	}
	return ResolvedCheck{}, false
}

// categoryViolations records the categories a classifier found, each with the
// strictest part that selects it: one violation for each such part, its rule
// id the list of categories ("S9,S2") so the violations page can show each as
// a chip. base holds what they have in common. Replies are only observed.
func categoryViolations(c ResolvedCheck, direction string, found []string, selects func(ResolvedCheck, string) bool, base Violation) []Violation {
	add := func(p ResolvedCheck, rules []string, mode string) Violation {
		v := base
		v.Kind, v.Severity, v.Record = p.Kind, string(detect.SeverityHigh), true
		v.RuleID, v.Mode, v.PolicyID, v.BindingID = strings.Join(rules, ","), mode, p.PolicyID, p.BindingID
		v.Action = store.SecgwActionObserved
		if direction == store.SecgwDirectionIngress && mode == store.SecgwModeBlock {
			v.Action = store.SecgwActionBlocked
		}
		return v
	}
	parts := c.Each()
	owner := make([]int, len(found))
	first := -1 // the strictest part that selects one of them
	for i, f := range found {
		if owner[i] = slices.IndexFunc(parts, func(p ResolvedCheck) bool { return selects(p, f) }); owner[i] >= 0 && (first < 0 || owner[i] < first) {
			first = owner[i]
		}
	}
	if first < 0 { // no policy selects any: seen all the same
		v := add(parts[0], found, store.SecgwModeObserve)
		v.beside = found
		return []Violation{v}
	}
	var out []Violation
	for n, p := range parts {
		var own, beside []string
		for i, f := range found {
			// What no policy selects is named beside what one does.
			if owner[i] < 0 && n == first {
				beside = append(beside, f)
			}
			if owner[i] == n || (owner[i] < 0 && n == first) {
				own = append(own, f)
			}
		}
		if len(own) > 0 {
			v := add(p, own, p.Mode)
			v.beside = beside
			out = append(out, v)
		}
	}
	return out
}

// harmViolations records the hazard codes of a verdict.
func harmViolations(c ResolvedCheck, direction string, codes []string, base Violation) []Violation {
	return categoryViolations(c, direction, codes, func(p ResolvedCheck, code string) bool {
		return contentSafetyOptions(p).Enforces([]string{code})
	}, base)
}

// strictestPerItem joins what several questions about one text found: an item
// found twice keeps the strictest mode of the policies that select it.
func strictestPerItem(vs []Violation) []Violation {
	if len(vs) < 2 {
		return vs
	}
	vs = slices.Clone(vs)
	slices.SortStableFunc(vs, func(a, b Violation) int { return modeRank[b.Mode] - modeRank[a.Mode] })
	type item struct {
		message int
		rule    string
	}
	selected, seen := map[item]bool{}, map[item]bool{}
	for _, v := range vs {
		for _, r := range strings.Split(v.RuleID, ",") {
			if !slices.Contains(v.beside, r) {
				selected[item{v.MessageIndex, r}] = true
			}
		}
	}
	out := vs[:0]
	for _, v := range vs {
		var rules []string
		for _, r := range strings.Split(v.RuleID, ",") {
			k := item{v.MessageIndex, r}
			if selected[k] && slices.Contains(v.beside, r) {
				continue
			}
			if !seen[k] {
				seen[k] = true
				rules = append(rules, r)
			}
		}
		if len(rules) > 0 {
			v.RuleID = strings.Join(rules, ",")
			out = append(out, v)
		}
	}
	return out
}
