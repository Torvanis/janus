package customengine

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Problem is one reason a template is refused; Where is a dotted location
// such as "operations.video.request.path".
type Problem struct {
	Where   string `json:"where"`
	Message string `json:"message"`
}

// InvalidError lists everything wrong with a template.
type InvalidError struct {
	Problems []Problem
}

func (e *InvalidError) Error() string {
	parts := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		parts[i] = p.Where + ": " + p.Message
		if p.Where == "" {
			parts[i] = p.Message
		}
	}
	return strings.Join(parts, "; ")
}

var (
	headerNameRE = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
	hostnameRE   = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	methods      = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}
)

// SecretHeader reports whether a header name (or value) looks like a
// credential, which belongs in the upstream's key or header policy, not in
// a template.
func SecretHeader(name, value string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	switch {
	case n == "authorization", n == "proxy-authorization", n == "cookie", n == "set-cookie",
		strings.HasPrefix(n, "cf-access-"),
		strings.Contains(n, "key"), strings.Contains(n, "token"), strings.Contains(n, "secret"),
		strings.Contains(n, "password"), strings.Contains(n, "auth"):
		return true
	}
	v := strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(v, "bearer ") || strings.HasPrefix(v, "basic ") || strings.HasPrefix(v, "sk-")
}

// Validate checks a template before it is saved. It returns the problems
// that refuse it (as *InvalidError) and warnings worth showing.
func Validate(t *Template) (warnings []string, err error) {
	v := &validator{}
	if t == nil {
		return nil, &InvalidError{Problems: []Problem{{Message: "the template is empty"}}}
	}
	if b, merr := json.Marshal(t); merr == nil && len(b) > MaxTemplateBytes {
		v.fail("", "the template is %d bytes; at most %d are allowed", len(b), MaxTemplateBytes)
	}
	for _, m := range t.Modalities.In {
		if !slices.Contains(InModalities, m) {
			v.fail("modalities.in", "unknown input modality %q; use %s", m, strings.Join(InModalities, ", "))
		}
	}
	for _, m := range t.Modalities.Out {
		if !slices.Contains(OutModalities, m) {
			v.fail("modalities.out", "unknown output modality %q; use %s", m, strings.Join(OutModalities, ", "))
		}
	}
	if len(t.Modalities.Out) == 0 {
		v.fail("modalities.out", "say what the model makes (for example image or video)")
	}
	implied := OperationsFor(t.Modalities.In, t.Modalities.Out)
	if len(t.Operations) == 0 {
		v.fail("operations", "the template has no operations")
	}
	for _, h := range t.FetchHosts {
		if !hostnameRE.MatchString(h) || len(h) > 253 {
			v.fail("fetch_hosts", "%q is not a hostname (write only the host, no scheme, port or path)", h)
		}
	}
	for _, op := range Operations {
		s, ok := t.Operations[op]
		if !ok {
			if slices.Contains(implied, op) && SupportedOperations[op] {
				v.warn("the modalities imply %s but the template has no %s section; such requests will be refused", op, op)
			}
			continue
		}
		at := "operations." + op
		if s == nil {
			v.fail(at, "the section is empty")
			continue
		}
		if !SupportedOperations[op] {
			v.fail(at, "%s is not supported yet", op)
		}
		if !slices.Contains(implied, op) {
			v.fail(at, "the modalities (in %v, out %v) do not include %s", t.Modalities.In, t.Modalities.Out, op)
		}
		v.section(t, op, s, at)
	}
	if len(v.problems) > 0 {
		return v.warnings, &InvalidError{Problems: v.problems}
	}
	return v.warnings, nil
}

type validator struct {
	problems []Problem
	warnings []string
}

func (v *validator) fail(where, format string, args ...any) {
	v.problems = append(v.problems, Problem{Where: where, Message: fmt.Sprintf(format, args...)})
}

func (v *validator) warn(format string, args ...any) {
	v.warnings = append(v.warnings, fmt.Sprintf(format, args...))
}

// refs checks a string's placeholders; extra are names allowed in this spot
// beyond the operation's own (job_id in job paths).
func (v *validator) refs(op, at, s string, extra ...string) {
	refs, whole, malformed := parseRefs(s)
	if malformed {
		v.fail(at, "%q has a malformed placeholder; write {{name}} or {{name|transform}}", s)
	}
	for _, r := range refs {
		if SupportedOperations[op] && !slices.Contains(extra, r.Name) && !placeholderAllowed(op, r.Name) {
			v.fail(at, "unknown placeholder {{%s}} for %s; known: %s", r.Name, op, strings.Join(Placeholders[op], ", "))
		}
		for _, tr := range r.Transforms {
			if !slices.Contains(Transforms, tr) {
				v.fail(at, "unknown transform %q in {{%s}}; known: %s", tr, r.Name, strings.Join(Transforms, ", "))
			}
		}
		if !whole && FilePlaceholders[r.Name] && len(r.Transforms) == 0 {
			v.warn("%s: {{%s}} inside a longer string is written as base64", at, r.Name)
		}
	}
}

func (v *validator) path(op, at, p string, extra ...string) {
	switch {
	case p == "":
		v.fail(at, "the path is required (for example /v1/generate)")
		return
	case !strings.HasPrefix(p, "/"), strings.HasPrefix(p, "//"):
		v.fail(at, "the path must be relative to the upstream's address and start with a single /")
	case strings.Contains(p, "://"), strings.Contains(p, "\\"):
		v.fail(at, "the path must not contain a scheme or host; the upstream's base URL supplies them")
	case strings.ContainsAny(p, " \t\r\n#"):
		v.fail(at, "the path must not contain spaces or #")
	}
	for _, seg := range strings.Split(strings.SplitN(p, "?", 2)[0], "/") {
		if seg == ".." || seg == "." {
			v.fail(at, "the path must not contain . or .. segments")
			break
		}
	}
	v.refs(op, at, p, extra...)
}

func (v *validator) jsonPath(at, p string, wildcard bool) {
	cp, err := Compile(p)
	if err != nil {
		v.fail(at, "%v", err)
		return
	}
	if cp.HasWildcard() && !wildcard {
		v.fail(at, "[*] is only allowed in result_many and in vectors or scores results")
	}
}

func (v *validator) result(op, at string, r Result) {
	allowed := ResultTypesFor(op)
	use := strings.Join(allowed, ", ")
	if len(allowed) == 1 {
		use = allowed[0]
	}
	switch {
	case r.Type == "":
		v.fail(at+".type", "the result type is required: %s", use)
		return
	case !slices.Contains(allowed, r.Type):
		v.fail(at+".type", "unknown result type %q for %s; use %s", r.Type, op, use)
		return
	}
	switch r.Type {
	case ResultRaw:
	case ResultText:
		// No path: the whole answer is the text.
		if r.Path != "" {
			v.jsonPath(at+".path", r.Path, false)
		}
	case ResultVectors, ResultScores:
		example := "$.embeddings or $.data[*].embedding"
		if r.Type == ResultScores {
			example = "$.scores or $.results"
		}
		if r.Path == "" {
			v.fail(at+".path", "a %s result needs a JSONPath (for example %s)", r.Type, example)
		} else {
			v.jsonPath(at+".path", r.Path, true)
		}
	default:
		if r.Path == "" {
			v.fail(at+".path", "a %s result needs a JSONPath (for example $.data[0].b64_json)", r.Type)
		} else {
			v.jsonPath(at+".path", r.Path, false)
		}
	}
	for _, rel := range []struct{ name, path string }{{"index", r.Index}, {"score", r.Score}} {
		if rel.path == "" {
			continue
		}
		if r.Type != ResultScores {
			v.fail(at+"."+rel.name, "%s is only read for a scores result", rel.name)
			continue
		}
		v.jsonPath(at+"."+rel.name, rel.path, false)
	}
}

func (v *validator) call(op, at string, c *Call) {
	if c.Method != "" && !slices.Contains(methods, strings.ToUpper(c.Method)) {
		v.fail(at+".method", "unknown method %q", c.Method)
	}
	v.path(op, at+".path", c.Path, PhJobID, PhModel)
}

func (v *validator) section(t *Template, op string, s *Section, at string) {
	s.op = op
	rq := s.Request
	if rq.Method != "" && !slices.Contains(methods, strings.ToUpper(rq.Method)) {
		v.fail(at+".request.method", "unknown method %q; use %s", rq.Method, strings.Join(methods, ", "))
	}
	v.path(op, at+".request.path", rq.Path)
	ct := rq.ContentType
	switch ct {
	case "", ContentJSON, ContentMultipart, ContentForm:
	default:
		v.fail(at+".request.content_type", "unknown content_type %q; use json, multipart or form", ct)
	}
	for _, name := range sortedKeys(rq.Headers) {
		hat := at + ".request.headers." + name
		switch {
		case !headerNameRE.MatchString(name):
			v.fail(hat, "%q is not a valid header name", name)
		case SecretHeader(name, rq.Headers[name]):
			v.fail(hat, "this looks like a credential; set it in the upstream's key or header policy, not in the template")
		case strings.EqualFold(name, "Content-Type"), strings.EqualFold(name, "Host"), strings.EqualFold(name, "Content-Length"):
			v.fail(hat, "Janus sets %s itself", name)
		}
		if strings.ContainsAny(rq.Headers[name], "\r\n") {
			v.fail(hat, "the value must be one line")
		}
		v.refs(op, hat, rq.Headers[name])
	}
	if rq.Body != nil {
		if ct == ContentMultipart || ct == ContentForm {
			m, ok := rq.Body.(map[string]any)
			if !ok {
				v.fail(at+".request.body", "a %s body must be an object of fields", ct)
			}
			for k, x := range m {
				switch x.(type) {
				case map[string]any, []any:
					v.warn("%s.request.body.%s: nested values are sent as JSON text in a %s field", at, k, ct)
				}
			}
		}
		walkStrings(rq.Body, at+".request.body", func(where, str string) { v.refs(op, where, str) })
	}
	for _, name := range sortedKeys(rq.Files) {
		f := rq.Files[name]
		fat := at + ".request.files." + name
		if !FilePlaceholders[name] {
			v.fail(fat, "%q is not an input file; use image, mask or file", name)
		} else if SupportedOperations[op] && !placeholderAllowed(op, name) {
			v.fail(fat, "%s does not take %s", op, name)
		}
		if strings.TrimSpace(f.Field) == "" {
			v.fail(fat+".field", "the field the file goes in is required")
		}
		switch f.As {
		case "", FileBase64, FileDataURL:
		case FilePart:
			if ct != ContentMultipart {
				v.fail(fat+".as", "file parts need content_type multipart")
			}
		default:
			v.fail(fat+".as", "unknown file placement %q; use base64, data_url or part", f.As)
		}
	}

	// Response.
	rs := s.Response
	if rs.Error != "" {
		v.jsonPath(at+".response.error", rs.Error, false)
	}
	switch rs.Mode {
	case "", ModeSync:
		v.result(op, at+".response.result", rs.Result)
		if rs.ResultMany != "" && !MediaOperation(op) {
			v.fail(at+".response.result_many", "result_many is only for images and video")
		} else if rs.ResultMany != "" {
			v.jsonPath(at+".response.result_many", rs.ResultMany, true)
			if rs.Result.Type == ResultRaw {
				v.fail(at+".response.result_many", "result_many needs a base64, url or data_url result type")
			}
		}
		if rs.Job != nil {
			v.warn("%s.response.job is ignored in sync mode", at)
		}
	case ModeJob:
		if !MediaOperation(op) {
			v.fail(at+".response.mode", "%s answers at once; job mode is only for images and video", op)
			break
		}
		v.job(op, t, s, at+".response.job")
	default:
		v.fail(at+".response.mode", "unknown mode %q; use sync or job", rs.Mode)
	}
	for _, unit := range sortedKeys(s.Usage) {
		if units := UsageUnits[op]; !slices.Contains(units, unit) {
			v.fail(at+".usage."+unit, "unknown usage unit %q for %s; use %s", unit, op, strings.Join(units, " or "))
		}
		v.jsonPath(at+".usage."+unit, s.Usage[unit], false)
	}

	// Params.
	placed := s.Placed()
	for _, name := range sortedKeys(s.Params) {
		p := s.Params[name]
		pat := at + ".params." + name
		if SupportedOperations[op] && !placeholderAllowed(op, name) {
			v.fail(pat, "unknown parameter %q for %s; known: %s", name, op, strings.Join(Placeholders[op], ", "))
		}
		switch p.Unmapped {
		case "", "ignore", "refuse":
		default:
			v.fail(pat+".unmapped", "use ignore or refuse")
		}
		if p.Min != nil && p.Max != nil && *p.Min > *p.Max {
			v.fail(pat, "min is larger than max")
		}
		if !placed[name] && (p.Default != nil || p.Min != nil || p.Max != nil) && !derivedPlaced(name, placed) {
			v.warn("%s: %s has settings but is not placed in the request", pat, name)
		}
	}
	required := slices.Clone(s.requiredBase())
	if op == OpImageEdit {
		required = append(required, PhImage)
	}
	for _, name := range sortedKeys(s.Params) {
		if s.Params[name].Required && !slices.Contains(required, name) {
			required = append(required, name)
		}
	}
	if SupportedOperations[op] {
		for _, name := range required {
			if !placed[name] {
				v.fail(at, "%s is required but placed nowhere (body, path or files)", name)
			}
		}
	}

	// Limits.
	l := s.Limits
	if l.SizeMultiple < 0 || l.MaxN < 0 || l.MaxFrames < 0 || l.DefaultFPS < 0 || l.TimeoutSeconds < 0 || l.MaxResponseBytes < 0 || l.MaxInputChars < 0 {
		v.fail(at+".limits", "limits must not be negative")
	}
	if _, _, err := ParseFramesRule(l.FramesRule); err != nil {
		v.fail(at+".limits.frames_rule", "%v", err)
	}
	if op == OpVideo && SupportedOperations[op] {
		if !placed[PhFrames] && !placed[PhSeconds] {
			v.warn("%s: neither frames nor seconds is placed; callers cannot choose the length", at)
		}
		if placed[PhFrames] && !placed[PhSeconds] && l.DefaultFPS == 0 && !placed[PhFPS] {
			v.warn("%s: frames is placed but limits.default_fps is not set; seconds cannot be turned into frames", at)
		}
	}
	if (op == OpImage || op == OpImageEdit) && !placed[PhSize] && !placed[PhWidth] {
		v.warn("%s: neither size nor width/height is placed; the engine picks the size", at)
	}
	if l.OneInputPerCall && op != OpEmbed {
		v.fail(at+".limits.one_input_per_call", "one_input_per_call is only for embed")
	}
	if l.MaxInputChars > 0 && op != OpSpeech && op != OpEmbed && op != OpRerank {
		v.fail(at+".limits.max_input_chars", "max_input_chars is only for speech, embed and rerank")
	}
	if op == OpChat {
		v.chat(t, s, at)
	} else {
		if s.ChatFormat != "" {
			v.fail(at+".chat_format", "chat_format is only for chat")
		}
		if s.Stream != nil {
			v.fail(at+".stream", "stream is only for chat")
		}
		if s.Response.Finish != "" || len(s.Response.FinishMap) > 0 {
			v.fail(at+".response.finish", "finish and finish_map are only for chat")
		}
	}
}

func derivedPlaced(name string, placed map[string]bool) bool {
	switch name {
	case PhWidth, PhHeight:
		return placed[PhSize]
	case PhSize:
		return placed[PhWidth] || placed[PhHeight]
	case PhSeconds, PhFPS:
		return placed[PhFrames]
	case PhFrames:
		return placed[PhSeconds]
	}
	return false
}

func (v *validator) job(op string, t *Template, s *Section, at string) {
	j := s.Response.Job
	if j == nil {
		v.fail(at, "job mode needs a job section (id, poll, status, done, result)")
		return
	}
	if j.ID == "" {
		v.fail(at+".id", "the JSONPath of the engine's job id is required")
	} else {
		v.jsonPath(at+".id", j.ID, false)
	}
	if j.Poll.Path == "" {
		v.fail(at+".poll", "the poll call is required")
	} else {
		v.call(op, at+".poll", &j.Poll)
		if !slices.ContainsFunc(RefsIn(j.Poll.Path), func(r Ref) bool { return r.Name == PhJobID }) {
			v.warn("%s.poll.path does not use {{job_id}}", at)
		}
	}
	if j.Status == "" {
		v.fail(at+".status", "the JSONPath of the job status is required")
	} else {
		v.jsonPath(at+".status", j.Status, false)
	}
	if len(j.Done) == 0 {
		v.fail(at+".done", "list the status values that mean done")
	}
	if len(j.Failed) == 0 {
		v.warn("%s.failed is empty; failed jobs are noticed only by the timeout", at)
	}
	for _, p := range []struct{ name, path string }{{"progress", j.Progress}, {"error", j.Error}} {
		if p.path != "" {
			v.jsonPath(at+"."+p.name, p.path, false)
		}
	}
	v.result(op, at+".result", j.Result)
	if j.Fetch != nil {
		v.call(op, at+".fetch", j.Fetch)
	}
	if j.Cancel != nil {
		v.call(op, at+".cancel", j.Cancel)
	}
	if j.PollSeconds < 0 || j.PollSeconds > 3600 {
		v.fail(at+".poll_seconds", "poll_seconds must be between 1 and 3600")
	}
	ref := NewJobRef(t, s, strings.Repeat("x", 256), strings.Repeat("m", 120), 1<<30)
	if _, err := ref.Encode(); err != nil {
		v.fail(at, "the job part is too large to travel with the job (%v); shorten its paths and lists", err)
	}
}
