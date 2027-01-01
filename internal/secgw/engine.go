package secgw

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/torvanis/janus/internal/secgw/jsontext"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/secgw/classify"
	"github.com/torvanis/janus/internal/secgw/detect"
	"github.com/torvanis/janus/internal/store"
)

// Engine owns the compiled detectors for one policy snapshot and runs
// checks against requests and responses. It is rebuilt whenever the
// snapshot changes (the config-cache cadence) and is safe for concurrent use.
type Engine struct {
	snap *store.SecgwSnapshot
	// secrets and pii are compiled once per distinct set of options (extra
	// rules, nine-digit SSNs), so one policy's options never reach the
	// traffic of another.
	secrets  map[string]*detect.SecretsDetector
	pii      map[bool]*detect.PIIDetector
	terms    *detect.TermsDetector
	classify classify.Resolver
	logger   *slog.Logger

	// verdictCache memoises per-message deterministic scans keyed on
	// sha256(direction|policy set|role|content). Chat clients resend the
	// whole history every turn; without this a 40-turn conversation rescans
	// turn 1 forty times. Bounded LRU: an unbounded map here grew by one
	// entry per distinct message ever proxied and was only freed by a
	// restart. VerdictCacheSize entries at a few hundred bytes each is a
	// few tens of megabytes at most, and holds the working set of every
	// live conversation comfortably.
	verdictCache *lru.Cache[string, []Violation]
	maxSpan      int
}

// uncachedBelow is the length under which a document value is scanned
// without consulting the verdict cache.
const uncachedBelow = 64

// VerdictCacheSize bounds verdictCache. 65,536 entries ≈ the last few
// thousand active conversations' worth of message history.
const VerdictCacheSize = 1 << 16

// Violation is one matched check with the metadata the store and the
// capture matrix need. Text is populated in memory for redaction and is
// dropped before persistence unless the kind is capture-eligible.
type Violation struct {
	Kind           store.SecgwCheckKind
	RuleID         string
	Severity       string
	Direction      string
	Action         string
	Offset, Length int
	// Until is where the text ends that the match needed, when that is
	// behind it (the label after a provider number); 0 otherwise.
	Until       int
	Text        string
	Replacement string
	// Mode is the mode of the policy it is attributed to: the strictest one
	// that looks for it.
	Mode string
	// beside are the rules in RuleID that no policy asked for.
	beside       []string
	MessageIndex int
	// Record is false for a hit in a message the client is REPLAYING
	// (everything before the final user turn). Chat clients resend the
	// whole history every turn, so a term in turn 1 is matched again on
	// every later request; it is still enforced (blocked/redacted) but
	// was recorded when it was new, and recording it again on every turn
	// buries the violations list under one message's echoes.
	Record          bool
	PolicyID        string
	BindingID       string
	ClassifierScore float64
	ClassifierModel string
}

// End is how far the text had to go for the match to be found.
func (v Violation) End() int { return max(v.Offset+v.Length, v.Until) }

// MatchHashPrefix marks a keyed match hash. Rows written before the hash
// was keyed carry a bare SHA-256 and do not link to these.
const MatchHashPrefix = "hmac-sha256:"

// KeyedHash identifies the matched text without storing it: the same text
// always gives the same value on this deployment, so "this again?" can be
// answered and every request that carried it found. It is an HMAC under a
// key derived from the gateway's encryption key. A plain hash would not do:
// what gets matched is often short and guessable (a card number, a phone
// number, a word from a term list), and a plain hash of that can be reversed
// by hashing every candidate. Without the key, this cannot.
//
// Empty when there is no matched text (model-backed findings) or no key.
func (v Violation) KeyedHash(key []byte) string {
	if v.Text == "" || len(key) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(v.Text))
	return MatchHashPrefix + hex.EncodeToString(mac.Sum(nil))
}

// CaptureText reports whether the capture matrix allows this violation's
// text to be persisted: only prompt_injection (the attack IS the
// intelligence) and PII (stored as the redacted marker, never the value).
func (v Violation) CaptureText(cfg store.SecgwCaptureConfig) (string, bool) {
	switch v.Kind {
	case store.SecgwCheckPromptInjection, store.SecgwCheckContentSafety:
		// Both model-backed kinds keep the judged text: for injection the
		// attack is the intelligence; for content safety the admin needs
		// to see WHAT the guard called S9 to tune the category set.
		if cfg.PromptInjectionBodiesEnabled() {
			return v.Text, true
		}
	case store.SecgwCheckPII:
		return v.Replacement, true
	}
	return "", false
}

// ToStore converts a violation for persistence, applying the capture matrix.
func (v Violation) ToStore(cfg store.SecgwCaptureConfig, encrypt func(string) (string, error), hashKey []byte) *store.SecgwViolation {
	out := &store.SecgwViolation{
		Kind: string(v.Kind), RuleID: v.RuleID, Severity: v.Severity, Direction: v.Direction, Action: v.Action,
		MatchOffset: v.Offset, MatchLength: v.Length, MatchHash: v.KeyedHash(hashKey), PolicyID: v.PolicyID, BindingID: v.BindingID,
		ClassifierScore: v.ClassifierScore, ClassifierModel: v.ClassifierModel,
	}
	if text, ok := v.CaptureText(cfg); ok && text != "" && encrypt != nil {
		if env, err := encrypt(text); err == nil {
			out.SetMatchTextEnvelope(env)
		}
	}
	return out
}

// secretsOptions and piiOptions are the options of the two checks that
// change what their detector looks for, and those applied to what it found.
type secretsOptions struct {
	DisableRules   []string `json:"disable_rules"`
	ExtraRulesTOML string   `json:"extra_rules_toml"`
}

type termsOptions struct {
	TermListIDs []string `json:"term_list_ids"`
}

type piiOptions struct {
	AllowBareSSN bool     `json:"allow_bare_ssn"`
	Classes      []string `json:"classes"`
}

// readOptions decodes a check's options; missing or unreadable ones are the
// defaults.
func readOptions[T any](c store.SecgwCheck) (o T) {
	if len(c.Options) > 0 && json.Unmarshal(c.Options, &o) != nil {
		var none T
		return none
	}
	return o
}

// NewEngine compiles detectors for every check an enabled, bound policy of
// the snapshot switches on. A policy that is switched off or not bound
// anywhere affects nothing.
func NewEngine(snap *store.SecgwSnapshot, resolver classify.Resolver, logger *slog.Logger) (*Engine, error) {
	if logger == nil {
		logger = slog.Default()
	}
	cache, err := lru.New[string, []Violation](VerdictCacheSize)
	if err != nil {
		return nil, fmt.Errorf("verdict cache: %w", err)
	}
	e := &Engine{snap: snap, classify: resolver, logger: logger, verdictCache: cache,
		secrets: map[string]*detect.SecretsDetector{}, pii: map[bool]*detect.PIIDetector{}}
	if snap.Empty() {
		return e, nil
	}
	needs := map[store.SecgwCheckKind]bool{}
	for _, b := range snap.Bindings {
		p := snap.Policies[b.PolicyID]
		if p == nil || !p.Enabled {
			continue
		}
		for _, c := range p.Checks {
			if !c.Enabled {
				continue
			}
			needs[c.Kind] = true
			switch c.Kind {
			case store.SecgwCheckSecrets:
				extra := readOptions[secretsOptions](c).ExtraRulesTOML
				if e.secrets[extra] == nil {
					// Disabled rules are left out at scan time.
					d, err := detect.NewSecretsDetector(detect.SecretsOptions{ExtraRulesTOML: extra})
					if err != nil {
						return nil, fmt.Errorf("secrets detector: %w", err)
					}
					e.secrets[extra] = d
					e.maxSpan = max(e.maxSpan, d.MaxSpan())
				}
			case store.SecgwCheckPII:
				bare := readOptions[piiOptions](c).AllowBareSSN
				if e.pii[bare] == nil {
					e.pii[bare] = detect.NewPIIDetector(detect.PIIOptions{AllowBareSSN: bare})
					e.maxSpan = max(e.maxSpan, e.pii[bare].MaxSpan())
				}
			}
		}
	}
	if needs[store.SecgwCheckTerms] && len(snap.TermLists) > 0 {
		lists := make([]detect.TermList, 0, len(snap.TermLists))
		for _, l := range snap.TermLists {
			lists = append(lists, detect.TermList{ID: l.ID, Name: l.Name, Mode: detect.TermMatchMode(l.MatchMode),
				Severity: detect.Severity(l.Severity), Terms: l.Terms, Allow: l.Allow})
		}
		if e.terms, err = detect.NewTermsDetector(lists); err != nil {
			return nil, fmt.Errorf("terms detector: %w", err)
		}
		e.maxSpan = max(e.maxSpan, e.terms.MaxSpan())
	}
	return e, nil
}

// Snapshot returns the snapshot this engine was built from.
func (e *Engine) Snapshot() *store.SecgwSnapshot { return e.snap }

// MaxSpan is the longest match any compiled detector can produce; the
// streaming hold-back sizes its rescan overlap from it.
func (e *Engine) MaxSpan() int { return e.maxSpan }

// Resolve is a convenience over the package-level Resolve for this snapshot.
func (e *Engine) Resolve(sub Subject) *Effective { return Resolve(e.snap, sub) }

// scanText runs the deterministic detectors named by eff over one text in
// the given direction. It never runs classifiers. around is what stands
// before and after the text where it came from.
func (e *Engine) scanText(eff *Effective, direction, text string, around detect.Around) []Violation {
	return e.scanNew(eff, direction, text, 0, around)
}

// scanNew is scanText for a text that was scanned before up to from. Each
// check begins as far before that as its own longest match, and a little
// more, so that it sees what stands before a match and does not take the cut
// for the start of a word.
//
// Where policies are combined, each match belongs to the strictest one that
// looks for it.
func (e *Engine) scanNew(eff *Effective, direction, full string, from int, around detect.Around) []Violation {
	var out []Violation
	add := func(check ResolvedCheck, at int, find func(ResolvedCheck) []detect.Match) {
		parts, first := check.Each(), len(out)
		var seen map[detect.Match]bool
		if len(parts) > 1 {
			seen = map[detect.Match]bool{}
		}
		for _, p := range parts {
			for _, m := range find(p) {
				if seen != nil {
					if seen[m] {
						continue
					}
					seen[m] = true
				}
				v := Violation{Kind: p.Kind, RuleID: m.RuleID, Severity: string(m.Severity), Direction: direction, Mode: p.Mode,
					Offset: at + m.Offset, Length: m.Length, Text: m.Text, Replacement: m.Replacement,
					PolicyID: p.PolicyID, BindingID: p.BindingID}
				if m.Until > 0 {
					v.Until = at + m.Until
				}
				out = append(out, v)
			}
		}
		if seen != nil {
			slices.SortStableFunc(out[first:], func(a, b Violation) int { return a.Offset - b.Offset })
		}
	}
	if c, ok := eff.Has(store.SecgwCheckSecrets, direction); ok {
		at := scanStart(full, from, e.maxSpan)
		found := map[string][]detect.Match{}
		add(c, at, func(p ResolvedCheck) []detect.Match {
			o := readOptions[secretsOptions](p.SecgwCheck)
			d := e.secrets[o.ExtraRulesTOML]
			if d == nil {
				return nil
			}
			ms, done := found[o.ExtraRulesTOML]
			if !done {
				ms = d.Detect(full[at:])
				found[o.ExtraRulesTOML] = ms
			}
			return filterRules(ms, o.DisableRules)
		})
	}
	if c, ok := eff.Has(store.SecgwCheckPII, direction); ok {
		span := 0
		for _, p := range c.Each() {
			if d := e.pii[readOptions[piiOptions](p.SecgwCheck).AllowBareSSN]; d != nil {
				span = max(span, d.MaxSpan())
			}
		}
		// Not from the middle of a row of numbers: where it begins
		// decides which of them are read together.
		at := scanStart(full, from, span)
		for least := scanStart(full, from, e.maxSpan); at > least && inNumbers(full[at-1]); {
			at--
		}
		if at > 0 {
			around.Before = full[:at]
		}
		found := map[bool][]detect.Match{}
		add(c, at, func(p ResolvedCheck) []detect.Match {
			o := readOptions[piiOptions](p.SecgwCheck)
			d := e.pii[o.AllowBareSSN]
			if d == nil {
				return nil
			}
			ms, done := found[o.AllowBareSSN]
			if !done {
				ms = d.DetectIn(full[at:], around)
				found[o.AllowBareSSN] = ms
			}
			return keepRules(ms, o.Classes)
		})
	}
	if c, ok := eff.Has(store.SecgwCheckTerms, direction); ok && e.terms != nil {
		span := e.maxSpan
		if n, ok := e.terms.LookBack(); ok {
			span = min(span, n)
		}
		at := scanStart(full, from, span)
		ms := e.terms.Detect(full[at:])
		add(c, at, func(p ResolvedCheck) []detect.Match {
			return keepRules(ms, readOptions[termsOptions](p.SecgwCheck).TermListIDs)
		})
	}
	return out
}

// scanStart is where a check whose longest match is span begins to read text
// that was scanned up to from: at a character, never inside one.
func scanStart(text string, from, span int) int {
	at := max(0, from-span-utf8.UTFMax)
	for at > 0 && !utf8.RuneStart(text[at]) {
		at--
	}
	return at
}

func inNumbers(c byte) bool { return c >= '0' && c <= '9' || c == ' ' || c == '-' }

// filterRules leaves out the matches of the rules in drop.
func filterRules(ms []detect.Match, drop []string) []detect.Match {
	if len(drop) == 0 || len(ms) == 0 {
		return ms
	}
	out := make([]detect.Match, 0, len(ms))
	for _, m := range ms {
		if !slices.Contains(drop, m.RuleID) {
			out = append(out, m)
		}
	}
	return out
}

// keepRules leaves only the matches of the rules in keep; none named is all.
func keepRules(ms []detect.Match, keep []string) []detect.Match {
	if len(keep) == 0 || len(ms) == 0 {
		return ms
	}
	out := make([]detect.Match, 0, len(ms))
	for _, m := range ms {
		if slices.Contains(keep, m.RuleID) {
			out = append(out, m)
		}
	}
	return out
}

// ScanCached memoises scanText per (role, content, direction, policy set).
func (e *Engine) scanCached(eff *Effective, direction, role, text string, around detect.Around) []Violation {
	key := cacheKey(eff, direction, role, text, around)
	if v, ok := e.verdictCache.Get(key); ok {
		return cloneViolations(v)
	}
	vs := e.scanText(eff, direction, text, around)
	e.verdictCache.Add(key, cloneViolations(vs))
	return vs
}

func cacheKey(eff *Effective, direction, role, text string, around detect.Around) string {
	h := sha256.New()
	h.Write([]byte(direction))
	h.Write([]byte{0})
	h.Write([]byte(role))
	h.Write([]byte{0})
	// The policy identity matters: the same text under a different check
	// set yields a different verdict.
	for _, k := range store.SecgwCheckKinds() {
		if check, ok := eff.Checks[k]; ok {
			for _, c := range check.Each() {
				h.Write([]byte(c.PolicyID))
				h.Write([]byte(c.Mode))
				h.Write([]byte{0})
				h.Write([]byte(c.Direction))
				h.Write([]byte{0})
				h.Write(c.Options)
				h.Write([]byte{0})
			}
		}
		h.Write([]byte{0})
	}
	h.Write([]byte(around.Before))
	h.Write([]byte{0})
	h.Write([]byte(around.After))
	h.Write([]byte{0})
	h.Write([]byte(text))
	return hex.EncodeToString(h.Sum(nil))
}

func cloneViolations(in []Violation) []Violation {
	if in == nil {
		return nil
	}
	out := make([]Violation, len(in))
	copy(out, in)
	return out
}

// --- ingress ------------------------------------------------------------------

// Message is one chat message with its text flattened.
type Message struct {
	Index int
	Role  string
	Text  string
	// Tool marks tool output (role "tool"/"function"): what a tool fed
	// the model, not what the person wrote.
	Tool bool
	// refs are the document values Text is made of, in order (none when the
	// body is not JSON). key is the place of a fixed text.
	refs []*jsontext.Text
	key  *jsontext.Text
	// outside marks text that is not part of a conversation turn.
	outside bool
	// fixed marks text no redaction can be written to (a key): where one
	// would be, the request is stopped. unjudged text is not anyone's words
	// (a key, a number), so only the pattern checks read it.
	fixed, unjudged bool
}

// Request is a downstream call awaiting inspection.
type Request struct {
	Body []byte
	// ContentType is the request's Content-Type. It names the boundary of a
	// form; without it the form's first line is taken for it.
	ContentType    string
	IsServiceToken bool
	Subject        Subject
	// Extra is another feature's questions that may share a decision-model
	// call the guards are making anyway (Usage insights). Optional; the
	// engine reports on it in place.
	Extra *Extra
	// Extras are further features' questions offered the same way
	// (auto-routing).
	Extras []*Extra
	// ClientAccountContext marks a request a vendor client sent with its
	// own account login (the inspecting proxy). The account address such a
	// client writes into its own context reminder is then not a PII
	// finding (declaredAccountEmails); nothing else changes.
	ClientAccountContext bool
}

// Recorded counts the violations that will be persisted (Record == true).
// The usage event carries this so its "N violations" badge joins to the
// rows actually written.
func Recorded(vs []Violation) int {
	n := 0
	for _, v := range vs {
		if v.Record {
			n++
		}
	}
	return n
}

// newTurnStart returns the message index from which this request's NEW
// content begins: everything after the last assistant message. On the first
// turn that is 0 (whole request is new). Non-chat bodies have one message
// at index 0, also new.
func newTurnStart(msgs []Message) int {
	from := 0
	for _, m := range msgs {
		if !m.outside && (m.Role == "assistant" || strings.HasPrefix(m.Role, "assistant.")) && m.Index+1 > from {
			from = m.Index + 1
		}
	}
	return from
}

// Decision is the ingress outcome.
type Decision struct {
	Action     string // "" (nothing matched) | observed | redacted | blocked
	Body       []byte // rewritten body when Action == redacted
	Violations []Violation
	Redactions int
	// BlockKind names the check that blocked, for the error param.
	BlockKind store.SecgwCheckKind
	// ClassifierFailed reports a fail-closed classifier outage: the
	// request is blocked because the judge was unavailable, not because
	// anything matched. Distinguishable in the audit trail.
	ClassifierFailed bool
	// RepeatedKey is set on a request that was refused because one of its
	// objects has this key twice (see jsontext.Doc.Repeated).
	RepeatedKey string
	// Tokens is set on a request that was refused because its text was sent
	// as token numbers, which no check can read.
	Tokens bool
	// Model is what the model-backed checks cost this request.
	Model ModelStats
}

// Ingress evaluates a request against its effective checks.
func (e *Engine) Ingress(ctx context.Context, eff *Effective, req Request) (Decision, error) {
	dec := Decision{}
	if eff.Empty() {
		return dec, nil
	}
	direction := store.SecgwDirectionIngress

	// 1. shape — cheapest, no text scan.
	if c, ok := eff.Has(store.SecgwCheckShape, direction); ok {
		seen, stop := map[string]bool{}, false
		for _, p := range c.Each() {
			var lim detect.ShapeLimits
			_ = json.Unmarshal(p.Options, &shapeOptions{&lim})
			for _, m := range detect.CheckShape(detect.ShapeInput{Body: req.Body, IsServiceToken: req.IsServiceToken}, lim) {
				if seen[m.RuleID] {
					continue // over the limit of a stricter policy already
				}
				seen[m.RuleID] = true
				v := Violation{Kind: p.Kind, RuleID: m.RuleID, Severity: string(m.Severity), Record: true, Mode: p.Mode, Action: store.SecgwActionObserved,
					Direction: direction, Text: m.Text, PolicyID: p.PolicyID, BindingID: p.BindingID, MessageIndex: -1}
				if p.Mode == store.SecgwModeBlock {
					v.Action, stop = store.SecgwActionBlocked, true
				}
				dec.Violations = append(dec.Violations, v)
			}
		}
		if stop {
			return e.block(dec, c.Kind), nil
		}
	}

	// 2. deterministic text checks, per message.
	// Every string of the body is read, whatever its layout (readRequest).
	read := readBody(req.Body, req.ContentType)
	if key := read.repeatedKey(); key != "" {
		// Every copy is read below, but which one the provider reads is
		// unknown: the limits above may have counted the other one, and a
		// redaction could leave it in place.
		if c, stop := eff.refusesUnclear(direction); c.Kind != "" {
			v := Violation{Kind: store.SecgwCheckShape, RuleID: RuleRepeatedKey, Mode: c.Mode, Severity: string(detect.SeverityMedium), Record: true,
				Direction: direction, Action: store.SecgwActionObserved, PolicyID: c.PolicyID, BindingID: c.BindingID, MessageIndex: -1}
			if stop {
				v.Action = store.SecgwActionBlocked
			}
			dec.Violations = append(dec.Violations, v)
			if stop {
				dec.RepeatedKey = key
				return e.block(dec, store.SecgwCheckShape), nil
			}
		}
	}
	if read.doc != nil && read.doc.Tokens != "" {
		if c, stop := eff.refusesUnread(direction); c.Kind != "" {
			v := Violation{Kind: c.Kind, RuleID: RuleTokenNumbers, Mode: c.Mode, Severity: string(detect.SeverityMedium), Record: true,
				Direction: direction, Action: store.SecgwActionObserved, PolicyID: c.PolicyID, BindingID: c.BindingID, MessageIndex: -1}
			if stop {
				v.Action = store.SecgwActionBlocked
			}
			dec.Violations = append(dec.Violations, v)
			if stop {
				dec.Tokens = true
				return e.block(dec, c.Kind), nil
			}
		}
	}
	msgs := read.msgs
	var blockKind store.SecgwCheckKind
	redacted := false
	newFrom := newTurnStart(msgs)
	for i := range msgs {
		var vs []Violation
		text, locate := msgs[i].plain()
		around := msgs[i].around(read.doc)
		if read.doc != nil && i >= read.chat && len(text) < uncachedBelow {
			// A document has many short values (names, enum values); they
			// cost nothing to scan and would crowd the verdict cache.
			vs = e.scanText(eff, direction, text, around)
		} else {
			vs = e.scanCached(eff, direction, msgs[i].Role, text, around)
		}
		if locate != nil {
			locate(vs)
		}
		if req.ClientAccountContext && i < read.chat && msgs[i].Role == "user" && !msgs[i].Tool {
			// The client's own declaration of its signed-in account,
			// not something the person shared.
			vs = dropDeclaredAccountEmail(vs, msgs[i].Text)
		}
		if len(vs) == 0 {
			continue
		}
		var spans []detect.Match
		for j := range vs {
			vs[j].MessageIndex = msgs[i].Index
			vs[j].Record = msgs[i].Index >= newFrom
			if msgs[i].outside {
				vs[j].MessageIndex = -1
			}
			if msgs[i].Tool {
				// Found in what a tool fed the model, not in what the
				// person wrote: say so on the record.
				vs[j].Direction = store.SecgwDirectionToolOutput
			}
			switch mode := vs[j].Mode; {
			case mode == store.SecgwModeBlock, msgs[i].fixed && mode == store.SecgwModeRedact:
				vs[j].Action = store.SecgwActionBlocked
				if blockKind == "" {
					blockKind = vs[j].Kind
				}
			case mode == store.SecgwModeRedact:
				vs[j].Action = store.SecgwActionRedacted
				spans = append(spans, detect.Match{Offset: vs[j].Offset, Length: vs[j].Length, RuleID: vs[j].RuleID, Replacement: vs[j].Replacement})
			default:
				vs[j].Action = store.SecgwActionObserved
			}
		}
		dec.Violations = append(dec.Violations, vs...)
		if len(spans) > 0 && blockKind == "" {
			msgs[i].redact(read.doc, spans)
			dec.Redactions += len(spans)
			redacted = true
		}
	}
	if blockKind != "" {
		return e.block(dec, blockKind), nil
	}

	// 3–4. model-backed checks (prompt injection, content safety), only
	// over what survived. They run in parallel; their failures, findings
	// and fail stances are applied in the fixed order injection, then
	// content safety, so a request both checks flag reports injection.
	extras := req.Extras
	if req.Extra != nil {
		extras = append([]*Extra{req.Extra}, extras...)
	}
	modelMsgs := read.judged()
	if ToolOutputJudged(ctx) {
		// The caller (Chat) judged each tool result when the tool made
		// it, against this same policy, and withheld what was flagged.
		// Judging it again here would read the page as the person's own
		// message and stop the whole reply.
		modelMsgs = userWordsOnly(modelMsgs, JudgedText(ctx))
	}
	// A body that is not JSON has no message to judge for content safety.
	inj, safe, stats := e.runModelChecks(ctx, eff, modelMsgs, read.canRewrite(), extras)
	dec.Model = stats
	if inj.ran {
		c, _ := eff.Has(store.SecgwCheckPromptInjection, direction)
		if inj.err != nil {
			e.logger.WarnContext(ctx, "secgw: classifier call failed", "error", inj.err.Error(), "model", c.ClassifierModelID, "fail", c.Fail)
		}
		// Fail-closed applies to blocking checks only: an observe-mode
		// check never blocks, whatever its fail setting says.
		if inj.stop {
			dec.ClassifierFailed = true
			return e.block(dec, c.Kind), nil
		}
		vs, stop := inj.vs, false
		for j := range vs {
			vs[j].Action = store.SecgwActionObserved
			if vs[j].Mode == store.SecgwModeBlock {
				vs[j].Action, stop = store.SecgwActionBlocked, true
			}
		}
		dec.Violations = append(dec.Violations, vs...)
		if stop {
			return e.block(dec, c.Kind), nil
		}
	}
	if safe.ran {
		c, _ := eff.Has(store.SecgwCheckContentSafety, direction)
		if safe.err != nil {
			e.logger.WarnContext(ctx, "secgw: content guard call failed", "error", safe.err.Error(), "model", c.ClassifierModelID, "fail", c.Fail)
		}
		if safe.stop {
			dec.ClassifierFailed = true
			return e.block(dec, c.Kind), nil
		}
		dec.Violations = append(dec.Violations, safe.vs...)
		for _, v := range safe.vs {
			if v.Action == store.SecgwActionBlocked {
				return e.block(dec, c.Kind), nil
			}
		}
	}

	if redacted && read.canRewrite() {
		body, err := read.rewrite(req.Body)
		if err != nil {
			return dec, fmt.Errorf("rewrite redacted body: %w", err)
		}
		dec.Body = body
		dec.Action = store.SecgwActionRedacted
	} else if len(dec.Violations) > 0 {
		dec.Action = store.SecgwActionObserved
		if redacted {
			// A redact-mode check matched, but this body is not JSON (an
			// upload), so the original bytes go to the provider.
			// Say what happened: nothing was removed. Recording "redacted"
			// here (and counting redactions in the response header) would
			// tell the administrator a secret was withheld when it was sent.
			dec.Redactions = 0
			for i := range dec.Violations {
				if dec.Violations[i].Action == store.SecgwActionRedacted {
					dec.Violations[i].Action = store.SecgwActionObserved
				}
			}
		}
	}
	return dec, nil
}

// FailsClosed reports whether a check's classifier failure blocks the
// request: only a blocking check set to fail closed. An observe-mode check
// only reports, so it must never block, even when its stored fail stance
// is "closed" (the default written for every model-backed check). Of combined
// policies, one that says both is enough.
func FailsClosed(c ResolvedCheck) bool {
	return slices.ContainsFunc(c.Each(), func(p ResolvedCheck) bool {
		return p.Mode == store.SecgwModeBlock && p.Fail == store.SecgwFailClosed
	})
}

// RuleRepeatedKey is the rule id of a request that has a key twice.
const RuleRepeatedKey = "repeated_key"

// RuleTokenNumbers is the rule id of a request whose text is token numbers.
const RuleTokenNumbers = "token_numbers"

// refusesUnclear is the check that speaks for a request whose content cannot
// be known for sure, and whether it stops it: one that blocks or redacts
// does; checks that only observe never stop anything.
func (e *Effective) refusesUnclear(direction string) (check ResolvedCheck, stop bool) {
	for _, kind := range store.SecgwCheckKinds() {
		c, ok := e.Has(kind, direction)
		if !ok {
			continue
		}
		if c.Mode == store.SecgwModeBlock || c.Mode == store.SecgwModeRedact {
			return c, true
		}
		if check.Kind == "" {
			check = c
		}
	}
	return check, false
}

// refusesUnread is the check that speaks for text no check can read, and
// whether it stops the request: one that reads text and blocks or redacts.
func (e *Effective) refusesUnread(direction string) (check ResolvedCheck, stop bool) {
	for _, kind := range []store.SecgwCheckKind{store.SecgwCheckSecrets, store.SecgwCheckPII, store.SecgwCheckTerms, store.SecgwCheckPromptInjection, store.SecgwCheckContentSafety} {
		c, ok := e.Has(kind, direction)
		if ok && c.Mode != store.SecgwModeObserve {
			return c, true
		}
		if ok && check.Kind == "" {
			check = c
		}
	}
	return check, false
}

func (e *Engine) block(dec Decision, kind store.SecgwCheckKind) Decision {
	dec.Action = store.SecgwActionBlocked
	dec.BlockKind = kind
	dec.Body = nil
	dec.Redactions = 0
	return dec
}

// shapeOptions adapts the JSON option names to detect.ShapeLimits.
type shapeOptions struct{ l *detect.ShapeLimits }

func (o *shapeOptions) UnmarshalJSON(b []byte) error {
	var raw struct {
		MaxMessages                 int  `json:"max_messages"`
		MaxBodyBytes                int  `json:"max_body_bytes"`
		MaxImageParts               int  `json:"max_image_parts"`
		MaxTools                    int  `json:"max_tools"`
		DenySystemFromServiceTokens bool `json:"deny_system_from_service_tokens"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*o.l = detect.ShapeLimits{MaxMessages: raw.MaxMessages, MaxBodyBytes: raw.MaxBodyBytes, MaxImageParts: raw.MaxImageParts,
		MaxTools: raw.MaxTools, DenySystemFromServiceTokens: raw.DenySystemFromServiceTokens}
	return nil
}

// classifyInjection chunks each message to the classifier's window, scores
// the chunks in one batched call, and reports one violation per message
// whose max score crosses the threshold.
func (e *Engine) classifyInjection(ctx context.Context, c ResolvedCheck, msgs []Message) (vs []Violation, failed bool, err error) {
	if e.classify == nil {
		return nil, true, fmt.Errorf("no classifier resolver configured")
	}
	opts := classify.InjectionOptions{Threshold: 0.9, ChunkChars: 1500, OverlapChars: 200, Timeout: 250 * time.Millisecond}
	if len(c.Options) > 0 {
		var o struct {
			ChunkChars int `json:"chunk_chars"`
			TimeoutMs  int `json:"timeout_ms"`
		}
		if json.Unmarshal(c.Options, &o) == nil {
			if o.ChunkChars > 0 {
				opts.ChunkChars = o.ChunkChars
			}
			if o.TimeoutMs > 0 {
				opts.Timeout = time.Duration(o.TimeoutMs) * time.Millisecond
			}
		}
	}
	cl, err := e.classify.For(ctx, c.ClassifierModelID)
	if err != nil {
		return nil, true, err
	}
	var segs []classify.Segment
	owner := []int{}
	for i, m := range msgs {
		if strings.TrimSpace(m.Text) == "" {
			continue
		}
		for _, chunk := range classify.Chunk(m.Text, opts.ChunkChars, opts.OverlapChars) {
			segs = append(segs, classify.Segment{Index: len(segs), Text: chunk})
			owner = append(owner, i)
		}
	}
	if len(segs) == 0 {
		return nil, false, nil
	}
	cctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	scores, err := cl.Classify(cctx, segs)
	if err != nil {
		return nil, true, err
	}
	best := map[int]classify.Score{}
	for _, s := range scores {
		if s.Index < 0 || s.Index >= len(owner) {
			continue
		}
		if !s.Malicious {
			continue
		}
		mi := owner[s.Index]
		if prev, ok := best[mi]; !ok || s.Score > prev.Score {
			best[mi] = s
		}
	}
	for mi, s := range best {
		p, over := c.reachedBy(s.Score, opts.Threshold)
		if !over {
			continue
		}
		vs = append(vs, Violation{Kind: c.Kind, RuleID: s.Label, Mode: p.Mode, Severity: string(detect.SeverityHigh), Direction: ingressDirection(msgs[mi]),
			MessageIndex: msgs[mi].Index, Text: msgs[mi].Text, Length: len(msgs[mi].Text), PolicyID: p.PolicyID, BindingID: p.BindingID,
			Record:          msgs[mi].Index >= newTurnStart(msgs),
			ClassifierScore: s.Score, ClassifierModel: c.ClassifierModelID})
	}
	return vs, false, nil
}

// --- egress (buffered) --------------------------------------------------------

// judgeContentSafety hands the conversation to a generative guard with
// the last message as the turn under judgment, and maps the verdict onto
// the policy's selected categories.
//
// Direction decides the action. On ingress the check may block. On egress
// the v1 ruling is observe-only: a generative verdict cannot be produced
// inside a streaming hold-back window, so a buffered response is judged
// and LOGGED — never withheld — and the action is always observed
// regardless of mode. Validate refuses mode=block on egress at save time
// so an admin is told, rather than discovering it in a violations page
// full of "observed".
func (e *Engine) judgeContentSafety(ctx context.Context, c ResolvedCheck, direction string, msgs []Message) (vs []Violation, failed bool, err error) {
	if e.classify == nil {
		return nil, true, fmt.Errorf("no classifier resolver configured")
	}
	timeout := safetyTimeout(c)
	cl, err := e.classify.For(ctx, c.ClassifierModelID)
	if err != nil {
		return nil, true, err
	}
	guard, ok := cl.(interface {
		Judge(context.Context, []classify.Turn) (classify.Verdict, error)
	})
	if !ok {
		return nil, true, classify.ErrNotConversationGuard
	}
	var turns []classify.Turn
	last := -1
	for i, m := range msgs {
		if strings.TrimSpace(m.Text) == "" {
			continue
		}
		turns = append(turns, classify.Turn{Role: m.Role, Content: m.Text})
		last = i
	}
	if len(turns) == 0 {
		return nil, false, nil
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	v, err := guard.Judge(cctx, turns)
	if err != nil {
		return nil, true, err
	}
	if v.Safe {
		return nil, false, nil
	}
	// Always recorded: the guard judges the NEW turn (the last message),
	// never a replayed one, so the replay de-duplication that applies to
	// span matches does not apply here.
	return harmViolations(c, direction, v.Categories, Violation{
		Direction: direction, MessageIndex: msgs[last].Index, Text: msgs[last].Text, Length: len(msgs[last].Text),
		ClassifierScore: 1, ClassifierModel: c.ClassifierModelID,
	}), false, nil
}

// EgressContentSafety judges a buffered response in the context of the
// request that produced it. Observe-only by ruling (see
// judgeContentSafety); the caller appends the violations to its sink and
// never changes the response. reqBody is the ORIGINAL request so the
// guard sees the user prompt the answer responds to — Llama Guard
// moderates an assistant turn differently with that context.
func (e *Engine) EgressContentSafety(ctx context.Context, eff *Effective, reqBody, respBody []byte) []Violation {
	c, ok := eff.Has(store.SecgwCheckContentSafety, store.SecgwDirectionEgress)
	if !ok {
		return nil
	}
	// The answer under judgment, in the context of the request that
	// produced it, whatever API either came through. Reasoning and tool
	// calls are not moderated here: the taxonomy is about what a user is
	// shown.
	answer := replyText(respBody)
	if strings.TrimSpace(answer) == "" {
		return nil
	}
	msgs := readRequest(reqBody).judged()
	if len(msgs) == 1 && msgs[0].Role == "body" {
		msgs = nil // the request was not JSON: no prompt to show the guard
	}
	next := 0
	for _, m := range msgs {
		if m.Index >= next {
			next = m.Index + 1
		}
	}
	msgs = append(msgs, Message{Index: next, Role: "assistant", Text: answer})
	var vs []Violation
	for _, m := range c.ModelChecks() {
		vs = append(vs, e.judgeReply(ctx, m, msgs)...)
	}
	return strictestPerItem(vs)
}

// judgeReply asks one content-safety check about the last message, a reply.
func (e *Engine) judgeReply(ctx context.Context, c ResolvedCheck, msgs []Message) []Violation {
	failed := func(err error) {
		e.logger.WarnContext(ctx, "secgw: egress content guard call failed", "error", err.Error(), "model", c.ClassifierModelID)
	}
	categories := contentSafetyOptions(c).usesCategories()
	if e.classify != nil {
		// A decision model is asked the harm question about the reply;
		// a generative guard judges the conversation (below).
		if cl, err := e.classify.For(ctx, c.ClassifierModelID); err == nil {
			if d, ok := cl.(decisionClassifier); ok && d.IsDecision() {
				var out []Violation
				for _, p := range c.byCoverage(true) {
					ask := e.egressSafetyFromDecision
					if categories {
						ask = e.egressCategoriesFromDecision
					}
					vs, err := ask(ctx, p, d, msgs, safetyTimeout(c))
					if err != nil {
						failed(err)
					}
					out = append(out, vs...)
				}
				return out
			}
		}
	}
	if categories {
		// Security categories are asked of decision models only; the
		// policy API refuses anything else, so this is a model whose role
		// changed after the policy was saved.
		failed(errCategoriesNeedDecision)
		return nil
	}
	vs, _, err := e.judgeContentSafety(ctx, c, store.SecgwDirectionEgress, msgs)
	if err != nil {
		failed(err)
	}
	return vs
}

// ScanEgressText runs the deterministic egress detectors over the tail of a
// streaming channel's accumulated text. from is where the text not scanned
// before begins; each check looks back from there as far as it needs, so a
// match that lies wholly before it (End) can be returned again. Offsets in the
// returned violations are into the full text.
func (e *Engine) ScanEgressText(eff *Effective, full string, from int) []Violation {
	return e.ScanTextFrom(eff, store.SecgwDirectionEgress, full, from)
}

// ScanEgressValue is ScanEgressText for one value of a streamed frame, with
// what stands around it there.
func (e *Engine) ScanEgressValue(eff *Effective, value, before, after string) []Violation {
	vs := e.scanText(eff, store.SecgwDirectionEgress, value, detect.Around{Before: before, After: after})
	for i := range vs {
		vs[i].Record = true
	}
	return vs
}

// ScanTextFrom is ScanEgressText for either direction: what someone says on
// a voice call arrives in pieces too.
func (e *Engine) ScanTextFrom(eff *Effective, direction, full string, from int) []Violation {
	if from > len(full) {
		return nil
	}
	vs := e.scanNew(eff, direction, full, from, detect.Around{})
	for i := range vs {
		vs[i].Record = true
	}
	return vs
}

// EgressResult is the buffered-egress outcome.
type EgressResult struct {
	Action     string
	Body       []byte
	Violations []Violation
	Redactions int
	BlockKind  store.SecgwCheckKind
	// Unread reports a part of the reply that holds no text a check can read
	// (a picture, sound, a binary file). Such a reply is not "checked".
	Unread bool
}

// Egress scans a non-streaming response body. Every string of a JSON reply
// is read, whatever API it came from (a chat completion, a Responses output,
// a provider's own format); a file of JSON lines (a batch's output) is read
// line by line; any other text (a transcript as text or subtitles) as one
// text.
func (e *Engine) Egress(eff *Effective, body []byte) EgressResult {
	res := EgressResult{Body: body}
	if eff.Empty() {
		return res
	}
	var blockKind store.SecgwCheckKind
	// scan applies the checks to one text and returns the spans a
	// redact-mode check matched. A match in a fixed text, which cannot be
	// rewritten, blocks instead.
	scan := func(m Message, doc *jsontext.Doc) []detect.Match {
		text, locate := m.plain()
		vs := e.scanText(eff, store.SecgwDirectionEgress, text, m.around(doc))
		if locate != nil {
			locate(vs)
		}
		var spans []detect.Match
		for j := range vs {
			vs[j].Record = true // a response is always new content
			switch mode := vs[j].Mode; {
			case mode == store.SecgwModeBlock, m.fixed && mode == store.SecgwModeRedact:
				vs[j].Action = store.SecgwActionBlocked
				if blockKind == "" {
					blockKind = vs[j].Kind
				}
			case mode == store.SecgwModeRedact:
				vs[j].Action = store.SecgwActionRedacted
				spans = append(spans, detect.Match{Offset: vs[j].Offset, Length: vs[j].Length, RuleID: vs[j].RuleID, Replacement: vs[j].Replacement})
			default:
				vs[j].Action = store.SecgwActionObserved
			}
		}
		res.Violations = append(res.Violations, vs...)
		if blockKind != "" {
			return nil
		}
		res.Redactions += len(spans)
		return spans
	}
	changed, failed := false, false
	// read scans one piece of the body and returns it as it may be sent.
	read := func(raw []byte) []byte {
		doc, ok := jsontext.Parse(raw)
		if !ok {
			text, ok := decodeText(raw)
			if !ok {
				res.Unread = true
				return raw
			}
			spans := scan(Message{Text: text}, nil)
			if len(spans) == 0 {
				return raw
			}
			changed = true
			failed = failed || !utf8.Valid(raw) // offsets are not the body's
			return []byte(redactText(text, spans))
		}
		for _, t := range doc.Media {
			res.Unread = res.Unread || t.At(len(t.Path)-1) != "embedding" // numbers, not text
		}
		texts := replyTexts(doc)
		for i := range texts {
			if spans := scan(texts[i], doc); len(spans) > 0 {
				texts[i].redact(doc, spans)
			}
		}
		for _, t := range doc.Fixed {
			scan(Message{Text: t.Value, fixed: true, key: t}, doc)
		}
		if !doc.Changed() {
			return raw
		}
		changed = true
		out, err := doc.Marshal()
		failed = failed || err != nil
		return out
	}
	out := body
	if lines, ok := jsonLines(body); ok {
		out = nil
		for _, line := range lines {
			out = append(out, read(line)...)
		}
	} else if len(bytes.TrimSpace(body)) > 0 {
		out = read(body)
	}
	switch {
	case blockKind != "":
		res.Action = store.SecgwActionBlocked
		res.BlockKind = blockKind
	case failed:
		// The reply could not be rewritten: withhold it rather than send
		// what a redact-mode check matched.
		res.Action = store.SecgwActionBlocked
		for _, v := range res.Violations {
			if v.Action == store.SecgwActionRedacted {
				res.BlockKind = v.Kind
				break
			}
		}
	case changed:
		res.Body = out
		res.Action = store.SecgwActionRedacted
	case len(res.Violations) > 0:
		res.Action = store.SecgwActionObserved
	}
	return res
}

// jsonLines splits a file of JSON lines, each with its line end. ok is false
// for one JSON document and for a text that does not begin with a JSON line.
// A line that is not JSON is kept: it is read as text.
func jsonLines(body []byte) (lines [][]byte, ok bool) {
	first, rest, more := bytes.Cut(bytes.TrimLeft(body, " \t\r\n"), []byte("\n"))
	if !more || len(bytes.TrimSpace(rest)) == 0 {
		return nil, false
	}
	if _, isJSON := jsontext.Parse(first); !isJSON {
		return nil, false
	}
	return bytes.SplitAfter(body, []byte("\n")), true
}

// BuiltinSecretRules lists the embedded secret rules for the admin UI.
func BuiltinSecretRules() ([]detect.RuleInfo, error) {
	d, err := detect.NewSecretsDetector(detect.SecretsOptions{})
	if err != nil {
		return nil, err
	}
	return d.Rules(), nil
}

// PIIClasses lists the PII classes a policy may select.
func PIIClasses() []string {
	return []string{string(detect.ClassPAN), string(detect.ClassIBAN), string(detect.ClassSSNUS), string(detect.ClassNPI), string(detect.ClassEmail), string(detect.ClassPhone)}
}
