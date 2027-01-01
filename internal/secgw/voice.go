package secgw

import (
	"strings"

	"github.com/torvanis/janus/internal/secgw/detect"
	"github.com/torvanis/janus/internal/store"
)

// Real-time voice. What people say is checked while they say it, so a policy
// can end a call but cannot hold back or rewrite speech. The text of it can
// wait: Unfinished says how much.

// spokenKinds are the checks that read words, whoever said them.
var spokenKinds = []store.SecgwCheckKind{store.SecgwCheckSecrets, store.SecgwCheckPII, store.SecgwCheckTerms,
	store.SecgwCheckPromptInjection, store.SecgwCheckContentSafety}

// VoiceRefusal says why a voice call may not take place under these checks,
// or "" when it may: a policy that must check before release cannot be kept
// on a live call.
func (e *Engine) VoiceRefusal(eff *Effective) string {
	if eff == nil {
		return ""
	}
	// The switch counts in every policy that applies, also one with no check
	// switched on.
	for _, t := range eff.Trace {
		if p := e.snap.Policies[t.PolicyID]; t.Outcome == "applied" && p != nil && p.RefuseVoice {
			return "The security policy \"" + p.Name + "\" does not allow live voice calls: everything must be checked before it is released, and speech is heard as it is spoken."
		}
	}
	for _, kind := range spokenKinds {
		c, ok := eff.Checks[kind]
		if !ok || !c.Enabled {
			continue
		}
		for _, p := range c.Each() {
			if p.Mode == store.SecgwModeRedact {
				return "The security policy \"" + p.PolicyName + "\" removes matched text before it is released, which cannot be done to live speech."
			}
		}
	}
	return ""
}

// ReadsCaller reports whether a check reads what the caller says, which needs
// the caller's words as text. Blocking is set when one of them blocks.
func (e *Effective) ReadsCaller() (reads, blocking bool) {
	for _, kind := range spokenKinds {
		if c, ok := e.Has(kind, store.SecgwDirectionIngress); ok {
			reads = true
			blocking = blocking || c.Mode == store.SecgwModeBlock
		}
	}
	return reads, blocking
}

// JudgesCaller is the part of e that asks a model about what the caller says.
// Empty when no check does.
func (e *Effective) JudgesCaller() *Effective {
	return e.onIngress(store.SecgwCheckPromptInjection, store.SecgwCheckContentSafety)
}

// ReadsText is the part of e that looks at a caller's text by itself, without
// asking a model.
func (e *Effective) ReadsText() *Effective {
	return e.onIngress(store.SecgwCheckSecrets, store.SecgwCheckPII, store.SecgwCheckTerms)
}

// SentText is ReadsText for text on its way to a model that says it: only as
// something that is sent. The answer is sound, which these checks cannot read.
func (e *Effective) SentText() *Effective {
	out := e.ReadsText()
	for kind, c := range out.Checks {
		c.Direction = store.SecgwDirectionIngress
		out.Checks[kind] = c
	}
	return out
}

func (e *Effective) onIngress(kinds ...store.SecgwCheckKind) *Effective {
	out := &Effective{Checks: map[store.SecgwCheckKind]ResolvedCheck{}}
	if e == nil {
		return out
	}
	out.Policy = e.Policy
	for _, kind := range kinds {
		if c, ok := e.Has(kind, store.SecgwDirectionIngress); ok {
			out.Checks[kind] = c
		}
	}
	return out
}

// blockingText are the checks that read text by themselves, block, and look
// at this direction.
func (e *Effective) blockingText(direction string) (secrets, pii, terms bool) {
	blocks := func(kind store.SecgwCheckKind) bool {
		c, ok := e.Has(kind, direction)
		return ok && c.Mode == store.SecgwModeBlock
	}
	return blocks(store.SecgwCheckSecrets), blocks(store.SecgwCheckPII), blocks(store.SecgwCheckTerms)
}

// BlocksText reports whether one of those checks applies.
func (e *Effective) BlocksText(direction string) bool {
	secrets, pii, terms := e.blockingText(direction)
	return secrets || pii || terms
}

// maxUnbroken is the longest run without a space that Unfinished counts.
const maxUnbroken = 64

// Unfinished is how many bytes at the end of a growing text may turn into a
// match of a blocking check once more words arrive: the word being written,
// the beginning of a term of several words, a number written in groups, and a
// provider number whose label may still follow.
// It looks no further back than the longest possible match. Not covered: the
// first words of a match of a regular expression, and the start of an
// unbroken run longer than maxUnbroken.
func (e *Engine) Unfinished(eff *Effective, direction, text string) int {
	secrets, pii, terms := eff.blockingText(direction)
	if !secrets && !pii && !terms {
		return 0
	}
	if over := len(text) - max(e.maxSpan, maxUnbroken); over > 0 {
		text = text[over:]
	}
	open := min(len(text)-(strings.LastIndexAny(text, " \t\r\n")+1), maxUnbroken)
	if pii {
		open = max(open, numberRun(text), detect.Unlabeled(text))
	}
	if terms {
		open = max(open, e.terms.Begun(text))
	}
	return open
}

// numberRun is the length of the groups with digits at the end of text.
func numberRun(text string) int {
	end := len(strings.TrimRight(text, " "))
	start := len(text)
	for end > 0 {
		from := strings.LastIndexByte(text[:end], ' ') + 1
		if !strings.ContainsAny(text[from:end], "0123456789") {
			break
		}
		start = from
		end = len(strings.TrimRight(text[:from], " "))
	}
	return len(text) - start
}
