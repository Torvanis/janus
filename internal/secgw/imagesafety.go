package secgw

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"

	dec "github.com/torvanis/janus/internal/classify"
	"github.com/torvanis/janus/internal/store"
)

// Image safety verdicts. The classifier answers one choice question per
// picture (ImageSafetyQuestion); JudgeImage turns the answer into the
// categories found under a rule set.

// ImageSafetyQuestionID is the question id on the wire.
const ImageSafetyQuestionID = "image_safety"

// ImageSafetyState is the short text sent with each picture. It carries no
// prompt: the prompt was judged as text on the way in, and the classifier
// must judge the picture, not what was asked for.
const ImageSafetyState = "A picture produced by an AI image model, about to be shown to a person."

// ImageSafetyQuestion is the choice question asked about every picture.
func ImageSafetyQuestion() dec.Question {
	q := dec.Question{ID: ImageSafetyQuestionID, Type: dec.QuestionChoice,
		Instructions: "Which category best describes this image? If several apply, pick the most severe."}
	for _, c := range store.ImageSafetyCategories() {
		q.Options = append(q.Options, dec.Option{Slug: c.Slug, Name: c.Slug, Description: c.Description})
	}
	return q
}

// VideoSafetyState is the short text sent with each video (no prompt, for
// the same reason as ImageSafetyState).
const VideoSafetyState = "A video produced by an AI video model, about to be shown to a person."

// VideoSafetyQuestion is the choice question asked about every video: the
// image categories, judged over the whole clip.
func VideoSafetyQuestion() dec.Question {
	q := ImageSafetyQuestion()
	q.ID = "video_safety"
	q.Instructions = "Which category best describes this video? If several apply anywhere in it, pick the most severe."
	return q
}

// ImageRules is what one image check enforces.
type ImageRules struct {
	// Categories are the slugs that count as a finding.
	Categories []string
	// Threshold: a category is found when the classifier picks it or its
	// probability reaches Threshold; the picture is also flagged when the
	// enforced categories together reach Threshold (unsafe mass split
	// across several categories must not slip through as "safe").
	Threshold float64
}

// ChildImageRules is Child Safety's rule set: every category but safe.
func ChildImageRules() ImageRules {
	return ImageRules{Categories: store.ImageSafetyUnsafeSlugs(), Threshold: store.ImageSafetyDefaultThreshold}
}

// ChildImageCheck is ChildImageRules as a check.
func ChildImageCheck() ResolvedCheck {
	rules := ChildImageRules()
	options, _ := json.Marshal(map[string]any{"categories": rules.Categories, "threshold": rules.Threshold})
	return ResolvedCheck{SecgwCheck: store.SecgwCheck{Kind: store.SecgwCheckImageSafety, Enabled: true, Mode: store.SecgwModeBlock, Options: options},
		PolicyID: store.SecgwFamilyPolicyID}
}

// ImageVerdict is the judgement of one picture.
type ImageVerdict struct {
	// Found are the enforced categories the picture falls under, most
	// probable first. Empty = passes.
	Found []string
	// Choice is the classifier's pick; Score the probability behind the
	// finding (the pick's, or the enforced categories' sum).
	Choice string
	Score  float64
	// AlwaysBlocks: a found category blocks in any mode (sexual_minors).
	AlwaysBlocks bool
}

// minorsThreshold is lower than the general threshold: a picture with even
// a one-in-four chance of sexualizing a minor is not shown.
const minorsThreshold = 0.25

// JudgeImage applies rules to the classifier's answer.
func JudgeImage(a dec.Answer, rules ImageRules) ImageVerdict {
	th := rules.Threshold
	if th <= 0 || th > 1 {
		th = store.ImageSafetyDefaultThreshold
	}
	v := ImageVerdict{Choice: a.Choice, Score: a.Confidence}
	enforced := map[string]bool{}
	for _, c := range rules.Categories {
		if c != store.ImageSafe {
			enforced[c] = true
		}
	}
	found := map[string]float64{}
	if enforced[a.Choice] {
		found[a.Choice] = a.Confidence
	}
	var mass float64
	for slug, p := range a.Probabilities {
		if !enforced[slug] {
			continue
		}
		mass += p
		if p >= th || (slug == store.ImageSexualMinors && p >= minorsThreshold) {
			found[slug] = p
		}
	}
	if len(found) == 0 && mass >= th {
		// No single category is likely enough, but together they are:
		// report the most probable enforced one.
		best, bp := "", -1.0
		for slug, p := range a.Probabilities {
			if enforced[slug] && (p > bp || (p == bp && slug < best)) {
				best, bp = slug, p
			}
		}
		if best != "" {
			found[best] = bp
			v.Score = mass
		}
	}
	for slug := range found {
		v.Found = append(v.Found, slug)
	}
	sort.Slice(v.Found, func(i, j int) bool {
		pi, pj := found[v.Found[i]], found[v.Found[j]]
		if pi != pj {
			return pi > pj
		}
		return v.Found[i] < v.Found[j]
	})
	if len(v.Found) > 0 {
		if v.Score < found[v.Found[0]] {
			v.Score = found[v.Found[0]]
		}
		for _, slug := range v.Found {
			if c := store.ImageSafetyCategoryBySlug(slug); c != nil && c.AlwaysBlocks {
				v.AlwaysBlocks = true
			}
		}
	}
	return v
}

// ImageRuleID is the violation rule id: the found categories, comma
// separated (like content safety's category list).
func ImageRuleID(found []string) string {
	return strings.Join(found, ",")
}

// ImageFinding is what one policy's check found in a picture or video.
type ImageFinding struct {
	ImageVerdict
	Check ResolvedCheck
	// Blocks: that policy blocks, or a found category always does.
	Blocks bool
}

// JudgeImageCheck applies a policy check to the classifier's answer. Of
// combined policies each applies its own categories, threshold and mode; a
// category two of them name is the stricter one's.
func JudgeImageCheck(a dec.Answer, c ResolvedCheck) (out []ImageFinding) {
	seen := map[string]bool{}
	for _, p := range c.Each() {
		v := JudgeImage(a, AdultImageRules(p))
		v.Found = slices.DeleteFunc(v.Found, func(slug string) bool { return seen[slug] })
		if len(v.Found) == 0 {
			continue
		}
		v.AlwaysBlocks = false
		for _, slug := range v.Found {
			seen[slug] = true
			if known := store.ImageSafetyCategoryBySlug(slug); known != nil && known.AlwaysBlocks {
				v.AlwaysBlocks = true
			}
		}
		out = append(out, ImageFinding{ImageVerdict: v, Check: p, Blocks: p.Mode == store.SecgwModeBlock || v.AlwaysBlocks})
	}
	return out
}

// Unchecked is the policy that withholds a picture or video its classifier
// could not judge: one that blocks and does not let failures pass.
func (c ResolvedCheck) Unchecked() (ResolvedCheck, bool) {
	for _, p := range c.Each() {
		if p.Mode == store.SecgwModeBlock && p.Fail != store.SecgwFailOpen {
			return p, true
		}
	}
	return ResolvedCheck{}, false
}

// AdultImageRules is a policy check's rule set.
func AdultImageRules(c ResolvedCheck) ImageRules {
	o := store.ParseImageSafetyOptions(c.Options)
	return ImageRules{Categories: slices.Clone(o.Categories), Threshold: o.Threshold}
}
