package customengine

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// Media is one produced result: bytes, or a URL Janus still has to fetch
// (subject to the upstream-host / fetch_hosts rule).
type Media struct {
	Bytes       []byte
	URL         string
	ContentType string
}

// DecodeJSON decodes an engine answer, keeping numbers exact.
func DecodeJSON(body []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("the engine's answer is not JSON: %v", err)
	}
	return doc, nil
}

// ExtractResult reads the media out of an answer. For raw the whole body is
// the result. Otherwise the body is JSON: many (a result_many path, may use
// [*]) selects every result when set, else r.Path selects one; a selected
// array of strings counts as that many results.
func ExtractResult(body []byte, contentType string, r Result, many string) ([]Media, error) {
	if r.Type == ResultRaw {
		if len(body) == 0 {
			return nil, fmt.Errorf("the engine's answer is empty")
		}
		ct := mediaType(contentType)
		if ct == "" || ct == "application/octet-stream" {
			ct = http.DetectContentType(body)
		}
		return []Media{{Bytes: body, ContentType: ct}}, nil
	}
	doc, err := DecodeJSON(body)
	if err != nil {
		return nil, err
	}
	return ExtractResultFrom(doc, r, many)
}

// ExtractResultFrom is ExtractResult on an already decoded answer.
func ExtractResultFrom(doc any, r Result, many string) ([]Media, error) {
	where := many
	if where == "" {
		where = r.Path
	}
	p, err := Compile(where)
	if err != nil {
		return nil, err
	}
	var vals []any
	for _, v := range p.Get(doc) {
		if arr, ok := v.([]any); ok {
			vals = append(vals, arr...)
		} else {
			vals = append(vals, v)
		}
	}
	if len(vals) == 0 {
		return nil, fmt.Errorf("the engine's answer has no result at %s", where)
	}
	out := make([]Media, 0, len(vals))
	for _, v := range vals {
		s, ok := v.(string)
		if !ok || s == "" {
			return nil, fmt.Errorf("the result at %s is not a string", where)
		}
		m, err := decodeMedia(s, r.Type)
		if err != nil {
			return nil, fmt.Errorf("the result at %s: %w", where, err)
		}
		out = append(out, m)
	}
	return out, nil
}

func decodeMedia(s, typ string) (Media, error) {
	if strings.HasPrefix(s, "data:") {
		return ParseDataURL(s)
	}
	switch typ {
	case ResultURL:
		return Media{URL: s}, nil
	case ResultBase64:
		b, err := decodeBase64(s)
		if err != nil {
			return Media{}, err
		}
		return Media{Bytes: b, ContentType: http.DetectContentType(b)}, nil
	case ResultDataURL:
		return Media{}, fmt.Errorf("it is not a data: URL")
	}
	return Media{}, fmt.Errorf("unknown result type %q", typ)
}

func decodeBase64(s string) ([]byte, error) {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) > 0 {
			return b, nil
		}
	}
	return nil, fmt.Errorf("it is not base64")
}

// ParseDataURL reads a base64 data: URL.
func ParseDataURL(s string) (Media, error) {
	rest, ok := strings.CutPrefix(s, "data:")
	if !ok {
		return Media{}, fmt.Errorf("it is not a data: URL")
	}
	meta, data, ok := strings.Cut(rest, ",")
	if !ok {
		return Media{}, fmt.Errorf("the data: URL has no data")
	}
	ct, isB64 := strings.CutSuffix(meta, ";base64")
	if !isB64 {
		return Media{}, fmt.Errorf("only base64 data: URLs are supported")
	}
	b, err := decodeBase64(data)
	if err != nil {
		return Media{}, err
	}
	if ct == "" {
		ct = http.DetectContentType(b)
	}
	return Media{Bytes: b, ContentType: ct}, nil
}

func mediaType(ct string) string {
	if ct == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return ""
	}
	return mt
}

// ExtractString reads a string at a JSONPath (numbers and booleans as
// text). False when the path is empty, invalid or selects nothing usable.
func ExtractString(doc any, path string) (string, bool) {
	if path == "" {
		return "", false
	}
	p, err := Compile(path)
	if err != nil {
		return "", false
	}
	v, ok := p.GetOne(doc)
	if !ok {
		return "", false
	}
	switch x := v.(type) {
	case string:
		return x, x != ""
	case json.Number, float64, bool:
		return stringify(x), true
	case map[string]any, []any:
		// An error object: prefer its message.
		if m, ok := x.(map[string]any); ok {
			for _, k := range []string{"message", "detail", "error"} {
				if s, ok := m[k].(string); ok && s != "" {
					return s, true
				}
			}
		}
		b, _ := json.Marshal(x)
		return string(b), true
	}
	return "", false
}

// ExtractNumber reads a number at a JSONPath (numeric strings too).
func ExtractNumber(doc any, path string) (float64, bool) {
	if path == "" {
		return 0, false
	}
	p, err := Compile(path)
	if err != nil {
		return 0, false
	}
	v, ok := p.GetOne(doc)
	if !ok {
		return 0, false
	}
	return toFloat(v)
}

// ErrorMessage reads the engine's error message from an answer body using
// the section's error path; falls back to common shapes, then the body text
// (trimmed to 500 bytes).
func ErrorMessage(body []byte, path string) string {
	doc, err := DecodeJSON(body)
	if err == nil {
		for _, p := range []string{path, "$.error.message", "$.error", "$.detail", "$.message"} {
			if s, ok := ExtractString(doc, p); ok {
				return truncate(s, 500)
			}
		}
	}
	return truncate(strings.TrimSpace(string(body)), 500)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Usage reads the metered units the section's usage paths point at.
func Usage(doc any, usage map[string]string) map[string]float64 {
	out := map[string]float64{}
	for unit, path := range usage {
		if f, ok := ExtractNumber(doc, path); ok {
			out[unit] = f
		}
	}
	return out
}

// Job states.
const (
	JobRunning = "running"
	JobDone    = "done"
	JobFailed  = "failed"
)

// JobID reads the engine's job id from the create answer.
func JobID(doc any, j *Job) (string, error) {
	id, ok := ExtractString(doc, j.ID)
	if !ok || strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("the engine's answer has no job id at %s", j.ID)
	}
	return id, nil
}

// JobStatus is one poll answer read through the job template.
type JobStatus struct {
	State string
	// Raw is the engine's status text.
	Raw string
	// Progress is 0-100, -1 when unknown.
	Progress float64
	// Error is the engine's message when the job failed.
	Error string
}

// ReadJobStatus reads a poll answer. Status matching ignores case. Progress
// values up to 1 are read as a fraction.
func ReadJobStatus(doc any, j *Job) JobStatus {
	st := JobStatus{State: JobRunning, Progress: -1}
	st.Raw, _ = ExtractString(doc, j.Status)
	for _, d := range j.Done {
		if strings.EqualFold(st.Raw, d) {
			st.State = JobDone
		}
	}
	for _, f := range j.Failed {
		if strings.EqualFold(st.Raw, f) {
			st.State = JobFailed
		}
	}
	if p, ok := ExtractNumber(doc, j.Progress); ok && p >= 0 {
		if p <= 1 {
			p *= 100
		}
		st.Progress = min(p, 100)
	}
	if st.State == JobFailed {
		st.Error, _ = ExtractString(doc, j.Error)
		if st.Error == "" {
			st.Error = "the engine reports the job " + strconv.Quote(st.Raw)
		}
	}
	return st
}
