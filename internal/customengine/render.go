package customengine

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"mime/multipart"
	"net/textproto"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// File is an input file (image, mask) given as a placeholder value.
type File struct {
	Data        []byte
	ContentType string
	Filename    string
}

// DataURL renders the file as a data: URL.
func (f File) DataURL() string {
	ct := f.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	return "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(f.Data)
}

// Part is one multipart field or file part of a rendered request.
type Part struct {
	Field       string
	Value       string
	IsFile      bool
	Filename    string
	ContentType string
	Data        []byte
}

// Rendered is a filled-in request ready to send.
type Rendered struct {
	Method string
	// Path is relative to the upstream base URL (placeholders filled and
	// URL-escaped).
	Path string
	// ContentType is the full MIME type for the Content-Type header
	// (empty when there is no body).
	ContentType string
	Headers     map[string]string
	Body        []byte
	// Parts are the multipart parts (also encoded into Body).
	Parts []Part
	// Values are the resolved values (defaults applied, size/frames
	// derived) for metering and replies.
	Values map[string]any
}

// InputError is a request value the template refuses; Param names the
// standard parameter.
type InputError struct {
	Param   string
	Message string
}

func (e *InputError) Error() string { return e.Message }

func inputErr(param, format string, args ...any) error {
	return &InputError{Param: param, Message: fmt.Sprintf(format, args...)}
}

// placeholderRE matches {{name}} and {{name|transform|…}}.
var placeholderRE = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*((?:\|\s*[A-Za-z_][A-Za-z0-9_]*\s*)*)\}\}`)

// Ref is one placeholder use.
type Ref struct {
	Name       string
	Transforms []string
}

// parseRefs finds the placeholders in s. whole reports that s is exactly
// one placeholder (typed substitution). malformed reports "{{" without a
// valid placeholder.
func parseRefs(s string) (refs []Ref, whole, malformed bool) {
	matches := placeholderRE.FindAllStringSubmatchIndex(s, -1)
	for _, m := range matches {
		r := Ref{Name: s[m[2]:m[3]]}
		if m[4] < m[5] {
			for _, t := range strings.Split(s[m[4]:m[5]], "|") {
				if t = strings.TrimSpace(t); t != "" {
					r.Transforms = append(r.Transforms, t)
				}
			}
		}
		refs = append(refs, r)
	}
	whole = len(matches) == 1 && matches[0][0] == 0 && matches[0][1] == len(s)
	malformed = strings.Count(s, "{{") != len(matches)
	return refs, whole, malformed
}

// RefsIn returns every placeholder used in a string.
func RefsIn(s string) []Ref {
	refs, _, _ := parseRefs(s)
	return refs
}

// Placed returns the placeholders a section places anywhere (path, headers,
// body, files).
func (s *Section) Placed() map[string]bool {
	out := map[string]bool{}
	add := func(str string) {
		for _, r := range RefsIn(str) {
			out[r.Name] = true
		}
	}
	add(s.Request.Path)
	for _, v := range s.Request.Headers {
		add(v)
	}
	walkStrings(s.Request.Body, "body", func(_ string, v string) { add(v) })
	for name := range s.Request.Files {
		out[name] = true
	}
	return out
}

// walkStrings calls fn for every string leaf (and object key) of a JSON
// tree with a dotted location.
func walkStrings(node any, at string, fn func(at, v string)) {
	switch n := node.(type) {
	case string:
		fn(at, n)
	case map[string]any:
		for _, k := range sortedKeys(n) {
			walkStrings(n[k], at+"."+k, fn)
		}
	case []any:
		for i, v := range n {
			walkStrings(v, fmt.Sprintf("%s[%d]", at, i), fn)
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// required reports whether a parameter must have a value: the
// operation's own required placeholders (prompt when the operation is
// unknown) and parameters marked required.
func (s *Section) required(name string) bool {
	return slices.Contains(s.requiredBase(), name) || s.Params[name].Required
}

func (s *Section) requiredBase() []string {
	if base, ok := requiredPlaceholders[s.op]; ok {
		return base
	}
	return []string{PhPrompt}
}

// CheckUnmapped sorts the standard parameters a caller sent that the
// section does not place: refused ones are an InputError, the rest are
// returned (for the Janus-Ignored-Params header). Derived parameters count
// as placed when the section places what they derive into (size ↔
// width/height, seconds ↔ frames).
func (s *Section) CheckUnmapped(sent []string) ([]string, error) {
	placed := s.Placed()
	covered := func(p string) bool {
		switch p {
		case PhSize:
			return placed[PhSize] || placed[PhWidth] || placed[PhHeight]
		case PhWidth, PhHeight:
			return placed[p] || placed[PhSize]
		case PhSeconds:
			return placed[PhSeconds] || placed[PhFrames]
		case PhFrames:
			return placed[PhFrames] || placed[PhSeconds]
		}
		return placed[p]
	}
	var ignored []string
	for _, p := range sent {
		if covered(p) || slices.Contains(ignored, p) {
			continue
		}
		if s.Params[p].Unmapped == "refuse" {
			return nil, inputErr(p, "This model does not take %s; leave it out", p)
		}
		ignored = append(ignored, p)
	}
	return ignored, nil
}

// Resolve applies defaults, derives size ↔ width/height and seconds ↔
// frames, rounds sizes and enforces the section's limits and parameter
// bounds. The input map is not changed.
func (s *Section) Resolve(values map[string]any) (map[string]any, error) {
	v := make(map[string]any, len(values)+4)
	for k, x := range values {
		if !missing(x) {
			v[k] = x
		}
	}
	for _, name := range sortedKeys(s.Params) {
		if p := s.Params[name]; p.Default != nil {
			if _, ok := v[name]; !ok {
				v[name] = p.Default
			}
		}
	}
	l := s.Limits

	// Size.
	if sz, ok := v[PhSize]; ok {
		if _, hasW := v[PhWidth]; !hasW {
			w, h, err := ParseSize(stringify(sz))
			if err != nil {
				return nil, inputErr("size", "%v", err)
			}
			v[PhWidth], v[PhHeight] = w, h
		}
	}
	w, wok := toFloat(v[PhWidth])
	h, hok := toFloat(v[PhHeight])
	if wok && hok {
		wi, hi := int(w), int(h)
		if m := l.SizeMultiple; m > 1 {
			if wi < m || hi < m {
				return nil, inputErr("size", "The width and height must be at least %d pixels", m)
			}
			wi -= wi % m
			hi -= hi % m
		}
		if wi < 1 || hi < 1 {
			return nil, inputErr("size", "The size must be positive")
		}
		v[PhWidth], v[PhHeight] = wi, hi
		v[PhSize] = fmt.Sprintf("%dx%d", wi, hi)
	}

	// n.
	if n, ok := toFloat(v[PhN]); ok {
		if n < 1 || n != math.Trunc(n) {
			return nil, inputErr("n", "n must be a whole number of at least 1")
		}
		if l.MaxN > 0 && int(n) > l.MaxN {
			return nil, inputErr("n", "n = %d is more than this model makes at once (%d)", int(n), l.MaxN)
		}
		v[PhN] = int(n)
	}

	// Length.
	fps, fpsOK := toFloat(v[PhFPS])
	if !fpsOK && l.DefaultFPS > 0 {
		fps, fpsOK = l.DefaultFPS, true
	}
	if fpsOK && (fps <= 0 || fps > 240) {
		return nil, inputErr("fps", "fps must be between 1 and 240")
	}
	if _, ok := v[PhFrames]; !ok {
		if secs, ok := toFloat(v[PhSeconds]); ok && fpsOK {
			if secs <= 0 {
				return nil, inputErr("seconds", "seconds must be more than 0")
			}
			v[PhFrames] = l.FramesFor(secs, fps)
			v[PhFPS] = fps
		}
	} else if f, ok := toFloat(v[PhFrames]); ok {
		v[PhFrames] = int(f)
		if _, ok := v[PhSeconds]; !ok && fpsOK {
			v[PhSeconds] = l.SecondsFor(int(f), fps)
			v[PhFPS] = fps
		}
	}
	if f, ok := toFloat(v[PhFrames]); ok {
		if f < 1 || (l.MaxFrames > 0 && int(f) > l.MaxFrames) {
			limit := l.MaxFrames
			if limit <= 0 {
				limit = math.MaxInt32
			}
			return nil, inputErr(lengthParam(values), "This model makes between 1 and %d frames; the request asks for %d", limit, int(f))
		}
	}

	// Bounds and required values.
	for _, name := range sortedKeys(s.Params) {
		p := s.Params[name]
		x, ok := v[name]
		if !ok {
			continue
		}
		if p.Min == nil && p.Max == nil {
			continue
		}
		f, isNum := toFloat(x)
		if !isNum {
			return nil, inputErr(name, "%s must be a number", name)
		}
		if p.Min != nil && f < *p.Min || p.Max != nil && f > *p.Max {
			return nil, inputErr(name, "%s must be between %s and %s for this model", name, bound(p.Min, "-∞"), bound(p.Max, "∞"))
		}
	}
	for _, name := range append(slices.Clone(s.requiredBase()), sortedKeys(s.Params)...) {
		if _, ok := v[name]; !ok && s.required(name) && s.Placed()[name] {
			if name == PhPrompt {
				return nil, inputErr(name, "A prompt is required")
			}
			return nil, inputErr(name, "%s is required by this model", name)
		}
	}
	return v, nil
}

func bound(p *float64, none string) string {
	if p == nil {
		return none
	}
	return strconv.FormatFloat(*p, 'f', -1, 64)
}

func lengthParam(values map[string]any) string {
	if _, ok := values[PhFrames]; ok {
		return "num_frames"
	}
	return "seconds"
}

// ParseSize reads "WxH" (also "W*H" and "W×H").
func ParseSize(s string) (int, int, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	for _, sep := range []string{"x", "*", "×"} {
		if a, b, ok := strings.Cut(s, sep); ok {
			w, err1 := strconv.Atoi(strings.TrimSpace(a))
			h, err2 := strconv.Atoi(strings.TrimSpace(b))
			if err1 == nil && err2 == nil && w > 0 && h > 0 {
				return w, h, nil
			}
		}
	}
	return 0, 0, fmt.Errorf("size %q is not of the form WIDTHxHEIGHT, for example 1024x1024", s)
}

func missing(x any) bool {
	switch v := x.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case *File:
		return v == nil
	}
	return false
}

// Render fills a section in with request values (standard parameter name →
// value; files as File). It resolves the values first (Resolve), then
// builds the path, headers and body. A whole-leaf placeholder without a
// value removes its key (or array element); a required one is an
// InputError.
func Render(s *Section, values map[string]any) (*Rendered, error) {
	vals, err := s.Resolve(values)
	if err != nil {
		return nil, err
	}
	out := &Rendered{Method: strings.ToUpper(strings.TrimSpace(s.Request.Method)), Values: vals, Headers: map[string]string{}}
	if out.Method == "" {
		out.Method = "POST"
	}
	if out.Path, err = fillPath(s.Request.Path, vals); err != nil {
		return nil, err
	}
	for _, k := range sortedKeys(s.Request.Headers) {
		hv, err := s.fillString(s.Request.Headers[k], vals)
		if err != nil {
			return nil, err
		}
		if strings.ContainsAny(hv, "\r\n") {
			return nil, inputErr("", "header %s would contain a line break", k)
		}
		out.Headers[k] = hv
	}

	var body any
	keep := false
	if s.Request.Body != nil {
		if body, keep, err = s.fill(s.Request.Body, vals); err != nil {
			return nil, err
		}
	}
	if !keep {
		body = nil
	}
	ct := s.Request.ContentType
	if ct == "" {
		ct = ContentJSON
	}

	// Files.
	var fileParts []Part
	for _, name := range sortedKeys(s.Request.Files) {
		spec := s.Request.Files[name]
		f, ok := fileValue(vals[name])
		if !ok {
			if s.required(name) {
				return nil, inputErr(name, "%s is required by this model", name)
			}
			continue
		}
		as := spec.As
		if as == "" {
			as = FileBase64
			if ct == ContentMultipart {
				as = FilePart
			}
		}
		switch as {
		case FilePart:
			fn := f.Filename
			if fn == "" {
				fn = name + extFor(f.ContentType)
			}
			fileParts = append(fileParts, Part{Field: spec.Field, IsFile: true, Filename: fn, ContentType: f.ContentType, Data: f.Data})
		default:
			enc := base64.StdEncoding.EncodeToString(f.Data)
			if as == FileDataURL {
				enc = f.DataURL()
			}
			m, ok := body.(map[string]any)
			if body == nil {
				m, ok = map[string]any{}, true
			}
			if !ok {
				return nil, fmt.Errorf("the body is not an object, so file %s cannot be placed in field %s", name, spec.Field)
			}
			if ct == ContentJSON {
				setDotted(m, spec.Field, enc)
			} else {
				m[spec.Field] = enc
			}
			body = m
		}
	}

	switch ct {
	case ContentJSON:
		if len(fileParts) > 0 {
			return nil, fmt.Errorf("file parts need content_type multipart")
		}
		if body != nil {
			if out.Body, err = json.Marshal(body); err != nil {
				return nil, fmt.Errorf("encode body: %w", err)
			}
			out.ContentType = "application/json"
		}
	case ContentForm:
		if len(fileParts) > 0 {
			return nil, fmt.Errorf("file parts need content_type multipart")
		}
		fields, err := flatFields(body)
		if err != nil {
			return nil, err
		}
		form := url.Values{}
		for _, p := range fields {
			form.Add(p.Field, p.Value)
		}
		out.Body = []byte(form.Encode())
		out.ContentType = "application/x-www-form-urlencoded"
	case ContentMultipart:
		fields, err := flatFields(body)
		if err != nil {
			return nil, err
		}
		out.Parts = append(fields, fileParts...)
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for _, p := range out.Parts {
			if !p.IsFile {
				if err := mw.WriteField(p.Field, p.Value); err != nil {
					return nil, err
				}
				continue
			}
			h := textproto.MIMEHeader{}
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, quoteEscape(p.Field), quoteEscape(p.Filename)))
			pct := p.ContentType
			if pct == "" {
				pct = "application/octet-stream"
			}
			h.Set("Content-Type", pct)
			w, err := mw.CreatePart(h)
			if err != nil {
				return nil, err
			}
			if _, err := w.Write(p.Data); err != nil {
				return nil, err
			}
		}
		if err := mw.Close(); err != nil {
			return nil, err
		}
		out.Body = buf.Bytes()
		out.ContentType = mw.FormDataContentType()
	default:
		return nil, fmt.Errorf("unknown content_type %q", ct)
	}
	return out, nil
}

var quoteEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func quoteEscape(s string) string { return quoteEscaper.Replace(s) }

func extFor(ct string) string {
	switch strings.ToLower(ct) {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "video/mp4":
		return ".mp4"
	case "audio/wav", "audio/wave", "audio/x-wav", "audio/vnd.wave":
		return ".wav"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	case "audio/ogg", "application/ogg":
		return ".ogg"
	case "audio/webm", "video/webm":
		return ".webm"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return ".m4a"
	}
	return ""
}

// RenderCall fills a job call (poll, fetch, cancel): values usually carry
// job_id and model.
func RenderCall(c Call, values map[string]any) (method, path string, err error) {
	method = strings.ToUpper(strings.TrimSpace(c.Method))
	if method == "" {
		method = "GET"
	}
	path, err = fillPath(c.Path, values)
	return method, path, err
}

// fillPath substitutes placeholders in a path, URL-escaping each value.
func fillPath(p string, vals map[string]any) (string, error) {
	var ferr error
	out := placeholderRE.ReplaceAllStringFunc(p, func(m string) string {
		refs, _, _ := parseRefs(m)
		if len(refs) != 1 {
			return m
		}
		x, ok := vals[refs[0].Name]
		if !ok || missing(x) {
			if ferr == nil {
				ferr = inputErr(refs[0].Name, "%s is needed for the engine's path", refs[0].Name)
			}
			return ""
		}
		x, err := applyTransforms(x, refs[0].Transforms)
		if err != nil && ferr == nil {
			ferr = inputErr(refs[0].Name, "%v", err)
		}
		return url.PathEscape(stringify(x))
	})
	return out, ferr
}

// fillString does string substitution: every placeholder becomes its
// value's text; a missing optional one becomes "".
func (s *Section) fillString(str string, vals map[string]any) (string, error) {
	var ferr error
	out := placeholderRE.ReplaceAllStringFunc(str, func(m string) string {
		refs, _, _ := parseRefs(m)
		if len(refs) != 1 {
			return m
		}
		r := refs[0]
		x, ok := vals[r.Name]
		if !ok {
			if s.required(r.Name) && ferr == nil {
				ferr = inputErr(r.Name, "%s is required by this model", r.Name)
			}
			return ""
		}
		x, err := applyTransforms(x, r.Transforms)
		if err != nil && ferr == nil {
			ferr = inputErr(r.Name, "%v", err)
		}
		return stringify(x)
	})
	return out, ferr
}

// fill walks the body tree. keep=false removes the node from its parent.
func (s *Section) fill(node any, vals map[string]any) (any, bool, error) {
	switch n := node.(type) {
	case map[string]any:
		m := make(map[string]any, len(n))
		for _, k := range sortedKeys(n) {
			v, keep, err := s.fill(n[k], vals)
			if err != nil {
				return nil, false, err
			}
			if keep {
				m[k] = v
			}
		}
		return m, true, nil
	case []any:
		a := make([]any, 0, len(n))
		for _, x := range n {
			v, keep, err := s.fill(x, vals)
			if err != nil {
				return nil, false, err
			}
			if keep {
				a = append(a, v)
			}
		}
		return a, true, nil
	case string:
		refs, whole, _ := parseRefs(n)
		if len(refs) == 0 {
			return n, true, nil
		}
		if !whole {
			str, err := s.fillString(n, vals)
			return str, err == nil, err
		}
		r := refs[0]
		x, ok := vals[r.Name]
		if !ok {
			if s.required(r.Name) {
				if r.Name == PhPrompt {
					return nil, false, inputErr(r.Name, "A prompt is required")
				}
				return nil, false, inputErr(r.Name, "%s is required by this model", r.Name)
			}
			return nil, false, nil
		}
		x, err := applyTransforms(x, r.Transforms)
		if err != nil {
			return nil, false, inputErr(r.Name, "%v", err)
		}
		return jsonValue(x), true, nil
	default:
		return n, true, nil
	}
}

// jsonValue turns a value into something json.Marshal writes the way an
// engine expects (files as base64).
func jsonValue(x any) any {
	switch v := x.(type) {
	case File:
		return base64.StdEncoding.EncodeToString(v.Data)
	case *File:
		return base64.StdEncoding.EncodeToString(v.Data)
	case []byte:
		return base64.StdEncoding.EncodeToString(v)
	}
	return x
}

func fileValue(x any) (File, bool) {
	switch v := x.(type) {
	case File:
		return v, len(v.Data) > 0
	case *File:
		if v != nil && len(v.Data) > 0 {
			return *v, true
		}
	}
	return File{}, false
}

// applyTransforms runs {{p|t1|t2}} transforms left to right.
func applyTransforms(x any, ts []string) (any, error) {
	for _, t := range ts {
		var err error
		if x, err = applyTransform(x, t); err != nil {
			return nil, err
		}
	}
	return x, nil
}

func applyTransform(x any, t string) (any, error) {
	switch t {
	case "string":
		return stringify(x), nil
	case "number":
		f, ok := toFloat(x)
		if !ok {
			return nil, fmt.Errorf("%v is not a number", stringify(x))
		}
		return f, nil
	case "int":
		f, ok := toFloat(x)
		if !ok {
			return nil, fmt.Errorf("%v is not a number", stringify(x))
		}
		return int64(math.Round(f)), nil
	case "base64":
		if f, ok := fileValue(x); ok {
			return base64.StdEncoding.EncodeToString(f.Data), nil
		}
		if b, ok := x.([]byte); ok {
			return base64.StdEncoding.EncodeToString(b), nil
		}
		return base64.StdEncoding.EncodeToString([]byte(stringify(x))), nil
	case "data_url":
		if f, ok := fileValue(x); ok {
			return f.DataURL(), nil
		}
		if str, ok := x.(string); ok && strings.HasPrefix(str, "data:") {
			return str, nil
		}
		return nil, fmt.Errorf("data_url needs a file")
	case "json":
		b, err := json.Marshal(jsonValue(x))
		if err != nil {
			return nil, err
		}
		return string(b), nil
	case "first":
		switch v := x.(type) {
		case []any:
			if len(v) == 0 {
				return nil, fmt.Errorf("the list is empty")
			}
			return v[0], nil
		case []string:
			if len(v) == 0 {
				return nil, fmt.Errorf("the list is empty")
			}
			return v[0], nil
		}
		return x, nil
	case "list":
		// A list even when the caller sent one value: engines that only take
		// a list (texts: [...]) still work when OpenAI clients send a string.
		switch x.(type) {
		case []any, []string:
			return x, nil
		}
		return []any{x}, nil
	case "join":
		switch v := x.(type) {
		case []any:
			parts := make([]string, len(v))
			for i, e := range v {
				parts[i] = stringify(e)
			}
			return strings.Join(parts, ","), nil
		case []string:
			return strings.Join(v, ","), nil
		}
		return stringify(x), nil
	}
	return nil, fmt.Errorf("unknown transform %q", t)
}

// stringify writes a value as text.
func stringify(x any) string {
	switch v := x.(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	case []string:
		return strings.Join(v, ",")
	case File, *File, []byte:
		return jsonValue(v).(string)
	}
	b, err := json.Marshal(x)
	if err != nil {
		return fmt.Sprint(x)
	}
	return string(b)
}

// toFloat reads a number from any numeric value or numeric string.
func toFloat(x any) (float64, bool) {
	switch v := x.(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		return v, !math.IsNaN(v) && !math.IsInf(v, 0)
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return 0, false
}

// setDotted sets a value at a dotted key path, creating objects.
func setDotted(m map[string]any, field string, v any) {
	keys := strings.Split(field, ".")
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	m[keys[len(keys)-1]] = v
}

// flatFields turns a multipart/form body (a flat object) into fields.
// Non-string values are written as text (objects and arrays as JSON).
func flatFields(body any) ([]Part, error) {
	if body == nil {
		return nil, nil
	}
	m, ok := body.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("a multipart or form body must be an object of fields")
	}
	var out []Part
	for _, k := range sortedKeys(m) {
		out = append(out, Part{Field: k, Value: stringify(m[k])})
	}
	return out, nil
}
