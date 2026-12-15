package httpapi

import (
	"bytes"
	"encoding/json"
	"mime"
	"mime/multipart"
	"net/http"
	"sort"
	"strings"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
)

// The OpenAI videos API takes its create as multipart/form-data
// (POST /v1/videos, platform.openai.com "Create video"), and vLLM-Omni,
// which implements it, reads form fields only: a JSON create reaches it
// as a request with no prompt (400 "body.prompt: Field required").
// Callers (Janus Chat's create_video tool among them) often send JSON,
// so a JSON create bound for a self-hosted OpenAI videos engine is sent
// as the same fields in a form. Pricing, quotas and the video checks
// read the caller's own body, unchanged.

// isSelfHostedVideoCreate: a video create bound for a self-hosted
// OpenAI-compatible engine (the engines mediaJobAdapterFor runs jobs
// for), whether or not Janus runs the job.
func isSelfHostedVideoCreate(method, path string, upstream *store.Upstream) bool {
	return method == http.MethodPost && strings.TrimRight(path, "/") == "/v1/videos" && upstream != nil &&
		selfHostedJobAdapters[upstream.AdapterType] && adapter.MetadataProvider(upstream.AdapterType, upstream.BaseURL) == ""
}

// videoCreateForm re-encodes a JSON object as multipart/form-data. Text
// stays text, numbers keep the caller's spelling, true/false stay
// true/false, null is left out, and nested values are sent as JSON text.
// It reports false (send the body as is) unless the body is a JSON object.
func videoCreateForm(contentType string, body []byte) ([]byte, string, bool) {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil || mt != "application/json" {
		return nil, "", false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var fields map[string]json.RawMessage
	if dec.Decode(&fields) != nil || len(fields) == 0 {
		return nil, "", false
	}
	// model and prompt first, then the rest in a fixed order.
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	rank := func(k string) int {
		switch k {
		case "model":
			return 0
		case "prompt":
			return 1
		}
		return 2
	}
	sort.Slice(keys, func(i, j int) bool {
		if rank(keys[i]) != rank(keys[j]) {
			return rank(keys[i]) < rank(keys[j])
		}
		return keys[i] < keys[j]
	})
	var out bytes.Buffer
	mw := multipart.NewWriter(&out)
	for _, k := range keys {
		raw := bytes.TrimSpace(fields[k])
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		value := string(raw)
		if raw[0] == '"' {
			var s string
			if json.Unmarshal(raw, &s) != nil {
				return nil, "", false
			}
			value = s
		}
		if mw.WriteField(k, value) != nil {
			return nil, "", false
		}
	}
	if mw.Close() != nil {
		return nil, "", false
	}
	return out.Bytes(), mw.FormDataContentType(), true
}
