package secgw

import (
	"strings"

	"github.com/torvanis/janus/internal/store"
)

// A vendor coding client signed in with its own account writes context about
// that account into the conversation itself. Claude Code (seen in 2.1.322 and
// 2.1.327) opens the first user turn with a text block like
//
//	<system-reminder>
//	As you answer the user's questions, you can use the following context:
//	# claudeMd            (only when there is one)
//	...
//	# userEmail
//	The user's email address is someone@example.com. Use it only to identify the user, ...
//	...
//	Claude Code attached this context automatically; it isn't part of the user's message. ...
//	</system-reminder>
//
// and later turns may re-send the section under "The session context has
// changed; these values replace the earlier ones:" or "The session context
// was re-read …; these values replace the earlier ones:". The address is the
// signed-in claude.ai account's (oauthAccount.emailAddress), so an
// observe-mode PII check matched it on every call through the inspecting
// proxy. It is the requester's own identity, written by the client, not
// something the person shared.
//
// Only that one value, at that one place, is exempt, and only from the PII
// check: the secrets, terms and model-backed checks read the same text as
// before, and the same address anywhere else (typed in the prompt, in a file
// a tool read, in the system prompt) is still a finding. Someone hand-crafting
// a request in this shape can keep one address per block out of the PII
// findings; that is the most this exemption gives away.

// The first line of Claude Code's account-context reminder is one of these.
const (
	clientContextFirstTurn = "As you answer the user's questions, you can use the following context:"
	clientContextChanged   = "The session context has changed; these values replace the earlier ones:"
	clientContextReread    = "The session context was re-read " // + why
	clientContextReplace   = "; these values replace the earlier ones:"
)

const (
	clientContextOpen  = "<system-reminder>\n"
	clientContextClose = "</system-reminder>"
	clientEmailSection = "\n# userEmail\nThe user's email address is "
)

// declaredAccountEmails returns the byte spans, within one user message's
// flattened text, of the account address Claude Code declares in its own
// context reminder. A reminder counts only where a text part starts with it
// (offset 0, or right after the "\n" that joins parts).
func declaredAccountEmails(text string) [][2]int {
	var out [][2]int
	for from := 0; ; {
		i := strings.Index(text[from:], clientContextOpen)
		if i < 0 {
			return out
		}
		start := from + i
		from = start + len(clientContextOpen)
		if start > 0 && text[start-1] != '\n' {
			continue
		}
		end := strings.Index(text[from:], clientContextClose)
		if end < 0 {
			return out
		}
		block := text[from : from+end]
		if !hasContextLead(block) {
			continue
		}
		// The email section is a "# userEmail" line followed by one
		// sentence: take the first one, as Claude Code writes it once.
		j := strings.Index(block, clientEmailSection)
		if j < 0 {
			continue
		}
		valStart := from + j + len(clientEmailSection)
		rest := text[valStart : from+end]
		k := strings.Index(rest, ". ")
		if nl := strings.IndexByte(rest, '\n'); k < 0 || (nl >= 0 && nl < k) {
			continue
		}
		val := rest[:k]
		if val == "" || strings.ContainsAny(val, " \t") || !strings.Contains(val, "@") {
			continue
		}
		out = append(out, [2]int{valStart, valStart + k})
	}
}

func hasContextLead(block string) bool {
	first, _, _ := strings.Cut(block, "\n")
	switch {
	case first == clientContextFirstTurn, first == clientContextChanged:
		return true
	case strings.HasPrefix(first, clientContextReread) && strings.HasSuffix(first, clientContextReplace):
		return true
	}
	return false
}

// dropDeclaredAccountEmail removes the PII email findings that fall inside a
// declared account address in text. Every other finding is kept.
func dropDeclaredAccountEmail(vs []Violation, text string) []Violation {
	spans := declaredAccountEmails(text)
	if len(spans) == 0 {
		return vs
	}
	out := vs[:0]
	for _, v := range vs {
		if v.Kind == store.SecgwCheckPII && v.RuleID == "email" && insideAny(v.Offset, v.Offset+v.Length, spans) {
			continue
		}
		out = append(out, v)
	}
	return out
}

func insideAny(start, end int, spans [][2]int) bool {
	for _, s := range spans {
		if start >= s[0] && end <= s[1] {
			return true
		}
	}
	return false
}
