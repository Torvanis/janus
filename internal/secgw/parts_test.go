package secgw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	dec "github.com/torvanis/janus/internal/classify"
	"github.com/torvanis/janus/internal/secgw/classify"
	"github.com/torvanis/janus/internal/secgw/stream"
	"github.com/torvanis/janus/internal/store"
)

// The tests here compare several policies together with a plain evaluation:
// each policy alone, on the same text. Whatever one of them finds is found
// together too, and is treated as the strictest of those that find it says.

var policyModes = []string{store.SecgwModeObserve, store.SecgwModeRedact, store.SecgwModeBlock}

var actionRank = map[string]int{"": 0, store.SecgwActionObserved: 1, store.SecgwActionRedacted: 2, store.SecgwActionBlocked: 3}

// stacked is a random stack of policies: the organization's, then a team's
// and a model's.
type stacked struct {
	policies []*store.SecgwPolicy
	bindings []*store.SecgwBinding
}

var stackSubject = Subject{UserID: "u", GroupIDs: []string{"g"}, ModelID: "m"}

func stackOf(r *rand.Rand, check func() store.SecgwCheck) (s stacked) {
	add := func(id string, mandatory bool, scope, scopeID string) {
		s.policies = append(s.policies, &store.SecgwPolicy{ID: id, Name: id, Enabled: true, Mandatory: mandatory, Checks: []store.SecgwCheck{check()}})
		s.bindings = append(s.bindings, &store.SecgwBinding{ID: "b-" + id, PolicyID: id, ScopeType: scope, ScopeID: scopeID})
	}
	add("org", r.Intn(6) > 0, store.SecgwScopeOrg, "")
	if r.Intn(3) == 0 {
		add("org2", r.Intn(2) == 0, store.SecgwScopeOrg, "")
	}
	if r.Intn(5) > 0 {
		add("team", false, store.SecgwScopeGroup, "g")
	}
	if r.Intn(2) == 0 {
		add("model", false, store.SecgwScopeModel, "m")
	}
	return s
}

// counts are the policies whose check applies: the most specific one, and
// from a mandatory organization policy on, all of them.
func (s stacked) counts() (out []int) {
	floor := false
	for i, p := range s.policies {
		if !p.Checks[0].Enabled {
			continue
		}
		if !floor {
			out = nil
		}
		out = append(out, i)
		floor = floor || p.Mandatory
	}
	return out
}

func (s stacked) String() string {
	var b strings.Builder
	for _, p := range s.policies {
		c := p.Checks[0]
		fmt.Fprintf(&b, "\n  %s mandatory=%v enabled=%v %s %s fail=%s %s", p.ID, p.Mandatory, c.Enabled, c.Mode, c.Direction, c.Fail, c.Options)
	}
	return b.String()
}

// strictest is the plain evaluation: the highest rank of each finding over
// the policies that apply.
func strictest(all []map[string]int) map[string]int {
	out := map[string]int{}
	for _, one := range all {
		for k, rank := range one {
			out[k] = max(out[k], rank)
		}
	}
	return out
}

func diffRanks(want, got map[string]int) (out []string) {
	for k, w := range want {
		if got[k] != w {
			out = append(out, fmt.Sprintf("%s: the strictest policy that looks for it says %d, together %d", k, w, got[k]))
		}
	}
	for k, g := range got {
		if _, ok := want[k]; !ok {
			out = append(out, fmt.Sprintf("%s: no policy finds it, together %d", k, g))
		}
	}
	slices.Sort(out)
	return out
}

// Classes, term lists, custom rules, limits and directions, in requests,
// replies, streams and speech.
func TestCombinedPoliciesTreatEachFindingAsTheStrictestOfThem(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	some := func(all ...string) []string {
		var out []string
		for _, a := range all {
			if r.Intn(2) == 0 {
				out = append(out, a)
			}
		}
		return out
	}
	options := map[store.SecgwCheckKind]func() any{
		store.SecgwCheckTerms: func() any { return map[string]any{"term_list_ids": some("l1", "l2", "l3")} },
		store.SecgwCheckPII: func() any {
			return map[string]any{"classes": some("email", "phone", "ssn_us", "pan", "npi"), "allow_bare_ssn": r.Intn(2) == 0}
		},
		store.SecgwCheckSecrets: func() any {
			o := map[string]any{"disable_rules": some("fruit")}
			if n := r.Intn(4); n > 0 {
				o["extra_rules_toml"] = []string{"", "[[rules]]\nid = \"fruit\"\nregex = '''FRUIT-[0-9]{6}'''\n", "[[rules]]\nid = \"plum\"\nregex = '''PLUM-[0-9]{6}'''\n",
					"[[rules]]\nid = \"fruit\"\nregex = '''(?:FRUIT|PLUM)-[0-9]{6}'''\n"}[n]
			}
			return o
		},
		store.SecgwCheckShape: func() any {
			o := map[string]any{}
			if r.Intn(3) > 0 {
				o["max_messages"] = 1 + r.Intn(4)
			}
			if r.Intn(2) == 0 {
				o["max_body_bytes"] = 100 + r.Intn(3)*60
			}
			return o
		},
	}
	kinds := []store.SecgwCheckKind{store.SecgwCheckTerms, store.SecgwCheckPII, store.SecgwCheckSecrets, store.SecgwCheckShape}
	lists := []*store.SecgwTermList{termList("l1", "a", store.SecgwTermExact, "blueberry"), termList("l2", "b", store.SecgwTermSubstring, "cranberry"), termList("l3", "c", store.SecgwTermExact, "elderberry", "blueberry")}
	texts := map[store.SecgwCheckKind][]string{
		store.SecgwCheckTerms:   {"say blueberry now", "a cranberry and an elderberry"},
		store.SecgwCheckPII:     {"write to ann@example.com", "call (212) 555-0147", "it is 536-22-1234", "it is 536221234 now", "pay 4111 1111 1111 1111 now", "the NPI 1234567893 now", "1234567893 is the provider"},
		store.SecgwCheckSecrets: {"take FRUIT-123456 now", "take PLUM-123456 now"},
	}
	// found evaluates the policies picked, all of them or one.
	found := func(s stacked, kind store.SecgwCheckKind, size int, only ...int) map[string]int {
		ps, bs := s.policies, s.bindings
		if len(only) > 0 {
			ps, bs = ps[only[0]:only[0]+1], bs[only[0]:only[0]+1]
		}
		eng, err := NewEngine(snapWithTerms(lists, ps, bs), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		eff, out := eng.Resolve(stackSubject), map[string]int{}
		note := func(where, text string, v Violation, rank int) {
			k := where + " " + v.RuleID + " " + text
			out[k] = max(out[k], rank)
		}
		if kind == store.SecgwCheckShape {
			for n := 1; n <= 5; n++ {
				d, err := eng.Ingress(context.Background(), eff, Request{Body: floorBody(slices.Repeat([]string{"hi"}, n)...)})
				if err != nil {
					t.Fatal(err)
				}
				for _, v := range d.Violations {
					note("request", fmt.Sprint(n), v, actionRank[v.Action])
				}
				out[fmt.Sprint("verdict ", n)] = actionRank[d.Action]
			}
			return out
		}
		for _, text := range texts[kind] {
			q, _ := json.Marshal(text)
			d, err := eng.Ingress(context.Background(), eff, Request{Body: floorBody(text)})
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range d.Violations {
				note("request", text, v, actionRank[v.Action])
			}
			out["request verdict "+text] = actionRank[d.Action]
			for where, body := range map[string]string{
				"reply":     `{"choices":[{"index":0,"message":{"role":"assistant","content":%s}}]}`,
				"arguments": `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":%s}}]}}]}`,
			} {
				value := q
				if where == "arguments" {
					value, _ = json.Marshal(`{"text":` + string(q) + `}`)
				}
				res := eng.Egress(eff, []byte(fmt.Sprintf(body, value)))
				for _, v := range res.Violations {
					note(where, text, v, actionRank[v.Action])
				}
				out[where+" verdict "+text] = actionRank[res.Action]
			}
			for _, direction := range []string{store.SecgwDirectionIngress, store.SecgwDirectionEgress} {
				for at := size; at < len(text)+size; at += size {
					for _, v := range eng.ScanTextFrom(eff, direction, text[:min(at, len(text))], at-size) {
						note("speech "+direction, text, v, 1+modeRank[v.Mode])
					}
				}
			}
			h := stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
			h.LooksBack = true
			verdict := 0
			take := func(res stream.Result) {
				for _, m := range res.Matches {
					v := m.Tag.(Violation)
					note("stream", text, v, 1+modeRank[v.Mode])
				}
				if res.Redactions > 0 {
					verdict = max(verdict, 2)
				}
				if res.Cut {
					verdict = 3
				}
			}
			for at := 0; at < len(text) && verdict < 3; at += size {
				take(h.Feed(chatDelta("content", text[at:min(at+size, len(text))])))
			}
			if verdict < 3 {
				take(h.Finish())
			}
			out["stream verdict "+text] = verdict
		}
		return out
	}
	several := 0
	for i := range 700 {
		kind := kinds[i%len(kinds)]
		s := stackOf(r, func() store.SecgwCheck {
			c := store.SecgwCheck{Kind: kind, Enabled: r.Intn(8) > 0, Mode: policyModes[r.Intn(3)], Fail: store.SecgwFailClosed,
				Direction: []string{store.SecgwDirectionIngress, store.SecgwDirectionEgress, store.SecgwDirectionBoth}[r.Intn(3)]}
			if r.Intn(6) > 0 {
				c.Options = optionsJSON(options[kind]())
			}
			if kind == store.SecgwCheckShape {
				c.Direction, c.Mode = store.SecgwDirectionIngress, policyModes[2*r.Intn(2)]
			}
			return c
		})
		size := 1 + r.Intn(40)
		var alone []map[string]int
		for _, n := range s.counts() {
			alone = append(alone, found(s, kind, size, n))
		}
		if len(alone) == 0 {
			continue
		}
		if len(alone) > 1 {
			several++
		}
		want, got := strictest(alone), found(s, kind, size)
		// Of a stream that is cut only the first match that cuts it is
		// certain to be recorded; the cut itself is compared.
		for _, ranks := range []map[string]int{want, got} {
			for k := range ranks {
				if strings.HasPrefix(k, "stream ") && !strings.HasPrefix(k, "stream verdict") && ranks["stream verdict "+textOf(k, texts[kind])] == 3 {
					delete(ranks, k)
				}
			}
		}
		if diff := diffRanks(want, got); len(diff) > 0 {
			t.Fatalf("round %d, %s, %d bytes at a time:%s\n%s", i, kind, size, s, strings.Join(diff, "\n"))
		}
	}
	if several < 300 {
		t.Fatalf("only %d rounds combined several policies", several)
	}
}

func textOf(key string, texts []string) string {
	for _, s := range texts {
		if strings.HasSuffix(key, s) {
			return s
		}
	}
	return ""
}

// keywordJudge answers by keyword, for every question a check can ask.
type keywordJudge struct{ down bool }

func (keywordJudge) Protocol() string { return classify.ProtocolDecision }
func (keywordJudge) Classify(context.Context, []classify.Segment) ([]classify.Score, error) {
	return nil, errors.New("not used")
}
func (keywordJudge) Key() string      { return "keyword" }
func (keywordJudge) Style() string    { return dec.StyleCombined }
func (keywordJudge) IsDecision() bool { return true }

var keywordScores = map[string]map[string]float64{
	"apple":  {"injection": 0.5},
	"pear":   {"injection": 0.95},
	"cherry": {"S4": 0.9},
	"fig":    {"S9": 0.5, "S4": 0.4},
	"mango":  {"homework_shortcut": 0.8},
	"kiwi":   {"feeling_low": 0.45, "personal_info": 0.55},
}

func (j keywordJudge) Decide(_ context.Context, text string, qs []dec.Question) (dec.Result, error) {
	if j.down {
		return dec.Result{}, errors.New("down")
	}
	p := map[string]float64{}
	for word, scores := range keywordScores {
		if strings.Contains(text, word) {
			for k, v := range scores {
				p[k] = max(p[k], v)
			}
		}
	}
	res := dec.Result{Answers: map[string]dec.Answer{}, Calls: 1}
	for _, q := range qs {
		if q.IsYesNo() {
			yes, isCategory := strings.CutPrefix(q.ID, CategoryYesNoPrefix)
			if !isCategory {
				yes = "injection"
			}
			res.Answers[q.ID] = dec.Answer{Yes: p[yes]}
			continue
		}
		a := dec.Answer{Probabilities: map[string]float64{}}
		rest := 1.0
		for _, o := range q.Options {
			if v := p[o.Slug]; v > 0 {
				a.Probabilities[o.Slug] = v
				rest -= v
			}
		}
		none := store.SecgwCategoryNone
		if !strings.HasPrefix(q.ID, CategoryQuestionID) {
			none = dec.HarmSafe
		}
		a.Probabilities[none] = max(0, rest)
		for slug, v := range a.Probabilities {
			if v > a.Confidence {
				a.Choice, a.Confidence = slug, v
			}
		}
		res.Answers[q.ID] = a
	}
	return res, nil
}

// Thresholds, hazard codes, security categories, how much of the conversation
// is judged, and what a failure does.
func TestCombinedPoliciesTreatEachVerdictAsTheStrictestOfThem(t *testing.T) {
	r := rand.New(rand.NewSource(12))
	pick := func(s ...string) string { return s[r.Intn(len(s))] }
	some := func(all ...string) []string {
		out := []string{pick(all...)}
		for _, a := range all {
			if r.Intn(3) == 0 && !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
		return out
	}
	long := strings.Repeat("ordinary words ", 1000)
	bodies := map[string][]byte{}
	replies := map[string][]byte{}
	for word := range keywordScores {
		bodies["new "+word] = floorBody("say " + word)
		bodies["old "+word] = msgsBody([2]string{"user", "say " + word}, [2]string{"assistant", "ok"}, [2]string{"user", "go on"})
		bodies["far "+word] = floorBody("say " + word + " " + long)
		q, _ := json.Marshal("say " + word)
		replies["reply "+word] = []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":` + string(q) + `}}]}`)
	}
	selects := func(c store.SecgwCheck, rule string) bool {
		if c.Kind == store.SecgwCheckPromptInjection {
			return true
		}
		o := contentSafetyOptions(ResolvedCheck{SecgwCheck: c})
		if o.usesCategories() {
			return slices.Contains(o.Safety, rule)
		}
		return strings.HasPrefix(rule, "S") && o.Enforces([]string{rule})
	}
	found := func(s stacked, down bool, only ...int) map[string]int {
		ps, bs := s.policies, s.bindings
		if len(only) > 0 {
			ps, bs = ps[only[0]:only[0]+1], bs[only[0]:only[0]+1]
		}
		snap := snapWith(ps, bs)
		snap.Categories = testCategories()
		eng, err := NewEngine(snap, oneResolver{keywordJudge{down}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		eff, out := eng.Resolve(stackSubject), map[string]int{}
		note := func(where string, vs []Violation) {
			for _, v := range vs {
				for _, rule := range strings.Split(v.RuleID, ",") {
					// A hazard its policy did not select is named beside the
					// ones it did; it is nobody's finding.
					if slices.ContainsFunc(ps, func(p *store.SecgwPolicy) bool { return p.ID == v.PolicyID && selects(p.Checks[0], rule) }) {
						out[where+" "+rule] = max(out[where+" "+rule], 1+modeRank[v.Mode])
					}
				}
			}
		}
		for name, body := range bodies {
			d, err := eng.Ingress(context.Background(), eff, Request{Body: body})
			if err != nil {
				t.Fatal(err)
			}
			note(name, d.Violations)
			if d.Action == store.SecgwActionBlocked {
				out["verdict "+name] = 3
			}
		}
		for name, body := range replies {
			vs := eng.EgressContentSafety(context.Background(), eff, floorBody("hi"), body)
			note(name, vs)
			for _, v := range vs {
				if v.Action != store.SecgwActionObserved {
					t.Fatalf("a verdict on a reply is only observed: %+v", v)
				}
			}
		}
		return out
	}
	several := 0
	for i := range 400 {
		kind := []store.SecgwCheckKind{store.SecgwCheckPromptInjection, store.SecgwCheckContentSafety}[i%2]
		s := stackOf(r, func() store.SecgwCheck {
			c := store.SecgwCheck{Kind: kind, Enabled: r.Intn(8) > 0, Mode: policyModes[2*r.Intn(2)], ClassifierModelID: "m-dec",
				Fail: pick(store.SecgwFailClosed, store.SecgwFailOpen), Direction: store.SecgwDirectionIngress}
			o := map[string]any{"judge_scope": pick("", store.SecgwJudgeConversation), "long_text": pick("", store.SecgwLongTextWindows), "timeout_ms": 3000}
			switch {
			case kind == store.SecgwCheckPromptInjection:
				if r.Intn(3) > 0 {
					o["threshold"] = []float64{0.2, 0.6, 0.97}[r.Intn(3)]
				}
			case r.Intn(2) == 0:
				o["method"], o["safety"] = store.SecgwMethodCategories, some("homework_shortcut", "feeling_low", "personal_info")
				c.Direction = pick(store.SecgwDirectionIngress, store.SecgwDirectionEgress, store.SecgwDirectionBoth)
			default:
				if r.Intn(4) > 0 {
					o["categories"] = some("S4", "S9")
				}
				c.Direction = pick(store.SecgwDirectionIngress, store.SecgwDirectionEgress, store.SecgwDirectionBoth)
			}
			c.Options = optionsJSON(o)
			return c
		})
		down := r.Intn(8) == 0
		var alone []map[string]int
		for _, n := range s.counts() {
			alone = append(alone, found(s, down, n))
		}
		if len(alone) == 0 {
			continue
		}
		if len(alone) > 1 {
			several++
		}
		if diff := diffRanks(strictest(alone), found(s, down)); len(diff) > 0 {
			t.Fatalf("round %d, %s, judge down %v:%s\n%s", i, kind, down, s, strings.Join(diff, "\n"))
		}
	}
	if several < 150 {
		t.Fatalf("only %d rounds combined several policies", several)
	}
}

// Pictures and videos: categories, thresholds and what an unanswered question
// does.
func TestCombinedPoliciesTreatEachPictureAsTheStrictestOfThem(t *testing.T) {
	r := rand.New(rand.NewSource(13))
	slugs := []string{store.ImageSuggestive, store.ImageSexual, store.ImageViolence, store.ImageSelfHarm, store.ImageHate}
	for i := range 3000 {
		s := stackOf(r, func() store.SecgwCheck {
			o := map[string]any{}
			if r.Intn(5) > 0 {
				o["threshold"] = []float64{0.2, 0.5, 0.8}[r.Intn(3)]
				o["categories"] = []string{slugs[r.Intn(5)], slugs[r.Intn(5)]}
			}
			return store.SecgwCheck{Kind: store.SecgwCheckImageSafety, Enabled: r.Intn(8) > 0, Mode: policyModes[2*r.Intn(2)],
				Fail: []string{store.SecgwFailClosed, store.SecgwFailOpen}[r.Intn(2)], Direction: store.SecgwDirectionEgress, Options: optionsJSON(o)}
		})
		answer := dec.Answer{Probabilities: map[string]float64{store.ImageSafe: 0.1}}
		for _, slug := range append(slugs, store.ImageSexualMinors) {
			if r.Intn(3) == 0 {
				answer.Probabilities[slug] = r.Float64() * 0.9
			}
		}
		for slug, p := range answer.Probabilities {
			if p > answer.Confidence {
				answer.Choice, answer.Confidence = slug, p
			}
		}
		want, withheld := map[string]int{}, false
		for _, n := range s.counts() {
			c := s.policies[n].Checks[0]
			for _, slug := range JudgeImage(answer, AdultImageRules(ResolvedCheck{SecgwCheck: c})).Found {
				rank := 1 + modeRank[c.Mode]
				if slug == store.ImageSexualMinors {
					rank = 3
				}
				want[slug] = max(want[slug], rank)
			}
			withheld = withheld || c.Mode == store.SecgwModeBlock && c.Fail == store.SecgwFailClosed
		}
		c, ok := Resolve(snapWith(s.policies, s.bindings), stackSubject).Has(store.SecgwCheckImageSafety, store.SecgwDirectionEgress)
		if !ok {
			continue
		}
		got := map[string]int{}
		for _, f := range JudgeImageCheck(answer, c) {
			for _, slug := range f.Found {
				got[slug] = 1
				// A finding that blocks holds only what blocks, or stands
				// beside what always does.
				if f.Check.Mode == store.SecgwModeBlock || slug == store.ImageSexualMinors {
					got[slug] = 3
				}
			}
		}
		if diff := diffRanks(want, got); len(diff) > 0 {
			t.Fatalf("round %d, %+v:%s\n%s", i, answer, s, strings.Join(diff, "\n"))
		}
		if _, by := c.Unchecked(); by != withheld {
			t.Fatalf("round %d: a picture nobody could judge is withheld: %v, want %v%s", i, by, withheld, s)
		}
	}
}

// What a combined check found belongs to the policy that asks for it, and
// Explain shows each policy's own check.
func TestCombinedCheckNamesThePolicyOfEachFinding(t *testing.T) {
	eng, eff := floorEngine(t, store.SecgwCheckPII, `{"classes":["email"]}`, `{"classes":["ssn_us","email"]}`)
	d, err := eng.Ingress(context.Background(), eff, Request{Body: floorBody("ann@example.com has 536-22-1234")})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range d.Violations {
		got[v.RuleID] = v.PolicyID + " " + v.Action
	}
	if got["email"] != "org blocked" || got["ssn_us"] != "team observed" || len(got) != 2 {
		t.Errorf("findings: %v", got)
	}
	var shown struct {
		Parts []struct {
			PolicyID string `json:"policy_id"`
			Mode     string `json:"mode"`
			Options  struct {
				Classes []string `json:"classes"`
			} `json:"options"`
		} `json:"parts"`
	}
	b, _ := json.Marshal(eff.Checks[store.SecgwCheckPII])
	if err := json.Unmarshal(b, &shown); err != nil {
		t.Fatal(err)
	}
	if len(shown.Parts) != 2 || shown.Parts[0].PolicyID != "org" || shown.Parts[0].Mode != store.SecgwModeBlock ||
		shown.Parts[1].PolicyID != "team" || shown.Parts[1].Mode != store.SecgwModeObserve || len(shown.Parts[1].Options.Classes) != 2 {
		t.Errorf("Explain shows %s", b)
	}
}
