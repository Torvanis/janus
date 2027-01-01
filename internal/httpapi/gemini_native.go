package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/telemetry"
	"github.com/torvanis/janus/internal/usage"
)

// Native Gemini API (Gemini CLI, the google-genai SDKs).
//
//	GOOGLE_GEMINI_BASE_URL=https://<janus>  GEMINI_API_KEY=<Janus key>
//
// Served on /v1beta and /v1alpha:
//
//	POST models/{model}:generateContent
//	POST models/{model}:streamGenerateContent   (?alt=sse, or the JSON-array stream)
//	POST models/{model}:countTokens
//	GET  models, models/{model}                 (the caller's granted chat models)
//
// The key is read from x-goog-api-key, ?key= or Authorization: Bearer, and
// resolved exactly like a /v1 key (resolvePrincipal). A generate call runs
// the whole /v1 pipeline (handleProxy): grants, rules, rate limits, quotas,
// the Security Gateway on the native body, routing, metering. The model
// comes from the path. On a "gemini" upstream the body is relayed natively;
// on any other upstream adapter.GeminiFront translates it to a chat
// completion and the reply back. Every error is in Google's shape.

// geminiCall is a native Gemini request riding on the context.
type geminiCall struct {
	model  string
	method string
	// sse: the caller asked for ?alt=sse (otherwise a stream is a JSON
	// array, Google's default).
	sse bool
}

type geminiCallKey struct{}

func geminiCallFrom(ctx context.Context) *geminiCall {
	c, _ := ctx.Value(geminiCallKey{}).(*geminiCall)
	return c
}

// isGeminiNativePath reports Google's native Generative Language API paths
// (/v1beta/models/<model>:generateContent and friends).
func isGeminiNativePath(p string) bool {
	return strings.HasPrefix(p, "/v1beta/") || strings.HasPrefix(p, "/v1alpha/") || p == "/v1beta" || p == "/v1alpha"
}

// geminiKey is the credential a Gemini client presents: x-goog-api-key
// (Gemini CLI, google-genai) or ?key= (REST samples). Both are removed from
// the request so the Janus key can never be relayed upstream or logged
// with the URL.
func geminiKey(r *http.Request) string {
	key := strings.TrimSpace(r.Header.Get("X-Goog-Api-Key"))
	r.Header.Del("X-Goog-Api-Key")
	if q := r.URL.Query(); q.Has("key") {
		if key == "" {
			key = strings.TrimSpace(q.Get("key"))
		}
		q.Del("key")
		r.URL.RawQuery = q.Encode()
	}
	return key
}

// googleStatus is the google.rpc code name for an HTTP status.
func googleStatus(code int) string {
	switch code {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden, http.StatusUnavailableForLegalReasons:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return "UNIMPLEMENTED"
	case http.StatusConflict:
		return "ABORTED"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case http.StatusServiceUnavailable, http.StatusBadGateway:
		return "UNAVAILABLE"
	case http.StatusGatewayTimeout:
		return "DEADLINE_EXCEEDED"
	}
	if code >= 500 {
		return "INTERNAL"
	}
	return "FAILED_PRECONDITION"
}

// googleError is Google's error envelope. reason is Janus's error code,
// carried as an ErrorInfo detail with the request id.
func googleError(code int, message, reason, requestID string) map[string]any {
	e := map[string]any{"code": code, "message": message, "status": googleStatus(code)}
	if reason != "" || requestID != "" {
		info := map[string]any{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "domain": "janus"}
		if reason != "" {
			info["reason"] = reason
		}
		if requestID != "" {
			info["metadata"] = map[string]string{"request_id": requestID}
		}
		e["details"] = []any{info}
	}
	return map[string]any{"error": e}
}

func writeGoogleError(w http.ResponseWriter, r *http.Request, code int, message string) {
	writeJSON(w, code, googleError(code, message, "", RequestIDFrom(r.Context())))
}

// googleShaped reports a body already in Google's error shape (an object or
// a one-element array, as Google's stream errors come).
func googleShaped(body []byte) bool {
	b := bytes.TrimSpace(body)
	if len(b) > 0 && b[0] == '[' {
		var arr []json.RawMessage
		if json.Unmarshal(b, &arr) != nil || len(arr) != 1 {
			return false
		}
		b = arr[0]
	}
	var env struct {
		Error *struct {
			Code   *int   `json:"code"`
			Status string `json:"status"`
		} `json:"error"`
	}
	return json.Unmarshal(b, &env) == nil && env.Error != nil && env.Error.Code != nil && env.Error.Status != ""
}

// toGoogleError rewrites any error body (Janus's own, an OpenAI-shaped or
// Anthropic-shaped upstream refusal, plain text) in Google's shape.
func toGoogleError(code int, body []byte, requestID string) []byte {
	if googleShaped(body) {
		return body
	}
	msg, reason := "", ""
	var env struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && len(env.Error) > 0 {
		var e struct {
			Message   string          `json:"message"`
			Code      json.RawMessage `json:"code"`
			Type      string          `json:"type"`
			RequestID string          `json:"request_id"`
		}
		if json.Unmarshal(env.Error, &e) == nil {
			msg = e.Message
			var c string
			if json.Unmarshal(e.Code, &c) == nil {
				reason = c
			} else if reason == "" {
				reason = e.Type
			}
			if e.RequestID != "" {
				requestID = e.RequestID
			}
		} else {
			_ = json.Unmarshal(env.Error, &msg)
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
		if len(msg) > 2000 {
			msg = msg[:2000]
		}
	}
	if msg == "" {
		msg = http.StatusText(code)
	}
	out, _ := json.Marshal(googleError(code, msg, reason, requestID))
	return append(out, '\n')
}

// googleErrorWriter puts every error reply of a native Gemini call in
// Google's shape: refusals the shared /v1 pipeline writes, and upstream
// errors from a provider that is not Google. Success replies pass through
// untouched (and unbuffered).
type googleErrorWriter struct {
	http.ResponseWriter
	r       *http.Request
	status  int
	isError bool
	buf     bytes.Buffer
}

func (g *googleErrorWriter) WriteHeader(code int) {
	if g.status != 0 {
		return
	}
	g.status = code
	if code >= 400 {
		g.isError = true
		return
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *googleErrorWriter) Write(p []byte) (int, error) {
	if g.status == 0 {
		g.WriteHeader(http.StatusOK)
	}
	if g.isError {
		return g.buf.Write(p)
	}
	return g.ResponseWriter.Write(p)
}

func (g *googleErrorWriter) Flush() {
	if g.isError {
		return
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *googleErrorWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// finish writes a buffered error reply, reshaped.
func (g *googleErrorWriter) finish() {
	if !g.isError {
		return
	}
	out := toGoogleError(g.status, g.buf.Bytes(), RequestIDFrom(g.r.Context()))
	h := g.ResponseWriter.Header()
	h.Del("Content-Length")
	h.Del("Content-Encoding")
	h.Set("Content-Type", "application/json; charset=utf-8")
	g.ResponseWriter.WriteHeader(g.status)
	_, _ = g.ResponseWriter.Write(out)
}

// geminiArrayWriter turns the SSE stream the pipeline relays into Google's
// default stream shape (no ?alt=sse): one JSON array whose elements are the
// GenerateContentResponse chunks, written as they arrive.
type geminiArrayWriter struct {
	http.ResponseWriter
	status  int
	started bool
	pending []byte
}

func (a *geminiArrayWriter) WriteHeader(code int) {
	if a.status != 0 {
		return
	}
	a.status = code
	if code < 400 {
		a.Header().Set("Content-Type", "application/json; charset=utf-8")
		a.Header().Del("Content-Length")
	}
	a.ResponseWriter.WriteHeader(code)
}

func (a *geminiArrayWriter) Write(p []byte) (int, error) {
	if a.status == 0 {
		a.WriteHeader(http.StatusOK)
	}
	if a.status >= 400 {
		return a.ResponseWriter.Write(p)
	}
	data := append(a.pending, p...)
	a.pending = nil
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			a.pending = append([]byte(nil), data...)
			break
		}
		line := bytes.TrimSpace(data[:i])
		data = data[i+1:]
		payload, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		payload = bytes.TrimSpace(payload)
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		sep := []byte(",\r\n")
		if !a.started {
			sep, a.started = []byte("["), true
		}
		if _, err := a.ResponseWriter.Write(append(sep, payload...)); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (a *geminiArrayWriter) Flush() {
	if f, ok := a.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (a *geminiArrayWriter) Unwrap() http.ResponseWriter { return a.ResponseWriter }

func (a *geminiArrayWriter) close() {
	if a.status == 0 || a.status >= 400 {
		return
	}
	if !a.started {
		_, _ = a.ResponseWriter.Write([]byte("["))
	}
	_, _ = a.ResponseWriter.Write([]byte("]\n"))
}

// handleGeminiNative serves /v1beta/* and /v1alpha/*.
func (s *Server) handleGeminiNative(w http.ResponseWriter, r *http.Request) {
	gw := &googleErrorWriter{ResponseWriter: w, r: r}
	defer gw.finish()
	p := r.URL.Path
	rest := strings.TrimPrefix(strings.TrimPrefix(p, "/v1beta"), "/v1alpha")
	rest = strings.Trim(rest, "/")
	if r.Method == http.MethodGet && rest == "models" {
		s.geminiListModels(gw, r, "")
		return
	}
	if name, ok := strings.CutPrefix(rest, "models/"); ok && r.Method == http.MethodGet && !strings.Contains(name, ":") {
		s.geminiListModels(gw, r, name)
		return
	}
	model, method, ok := adapter.ParseGeminiPath(p)
	if !ok {
		writeGoogleError(gw, r, http.StatusNotFound, "Janus serves models/{model}:generateContent, :streamGenerateContent and :countTokens, and the models list, of the Gemini API. "+p+" is not offered.")
		return
	}
	if r.Method != http.MethodPost {
		writeGoogleError(gw, r, http.StatusMethodNotAllowed, "models/{model}:"+method+" takes POST requests.")
		return
	}
	call := &geminiCall{model: model, method: method, sse: r.URL.Query().Get("alt") == "sse"}
	// Nothing in the query is forwarded: the upstream URL is built from
	// the resolved model and method.
	r.URL.RawQuery = ""
	if r.Header.Get("Content-Type") == "" {
		r.Header.Set("Content-Type", "application/json")
	}
	r = r.WithContext(context.WithValue(r.Context(), geminiCallKey{}, call))
	var out http.ResponseWriter = gw
	if method == adapter.GeminiStreamGenerate && !call.sse {
		aw := &geminiArrayWriter{ResponseWriter: gw}
		defer aw.close()
		out = aw
	}
	s.handleProxy(out, r)
}

// geminiListModels answers GET models (name == "") or GET models/{name}
// in Google's Model shape, from the caller's granted catalog (the same one
// /v1/models lists), chat models only.
func (s *Server) geminiListModels(w http.ResponseWriter, r *http.Request, name string) {
	user := UserFrom(r.Context())
	serviceToken := ServiceTokenFrom(r.Context())
	if user == nil && serviceToken == nil {
		WriteError(w, r, ErrTokenInvalid("Provide your Janus API key as x-goog-api-key (GEMINI_API_KEY)."))
		return
	}
	if user != nil && !user.IsActive {
		WriteError(w, r, ErrUserDisabled())
		return
	}
	catalog, err := s.grantedCatalog(r.Context(), user, serviceToken)
	if err != nil {
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			apiErr = s.lookupError(r.Context(), "model catalog", err)
		}
		WriteError(w, r, apiErr)
		return
	}
	var noPersonal []map[string]any
	s.childFilterCatalog(r.Context(), user, &catalog, &noPersonal)
	methods := []string{adapter.GeminiGenerate, adapter.GeminiStreamGenerate, adapter.GeminiCountTokens}
	entry := func(id, desc string, ctxWindow int64) map[string]any {
		m := map[string]any{"name": "models/" + id, "baseModelId": id, "version": "janus", "displayName": id,
			"supportedGenerationMethods": methods}
		if desc != "" {
			m["description"] = desc
		}
		if ctxWindow > 0 {
			m["inputTokenLimit"] = ctxWindow
		}
		return m
	}
	chat := func(modalities []string) bool {
		if len(modalities) == 0 {
			return true
		}
		for _, m := range modalities {
			if m == adapter.ModalityChat {
				return true
			}
		}
		return false
	}
	models := []map[string]any{}
	seen := map[string]bool{}
	for _, m := range catalog.Models {
		if m.ClassifierRole != "" || !chat(m.Modalities) || seen[m.PublicName()] {
			continue
		}
		seen[m.PublicName()] = true
		models = append(models, entry(m.PublicName(), "Served by "+m.UpstreamName+" through Janus.", m.ContextWindow))
	}
	for _, mm := range catalog.Managed {
		if s.managedModelKind(r.Context(), mm) != "chat" || !chat(mm.Modalities) || seen[mm.Name] {
			continue
		}
		seen[mm.Name] = true
		models = append(models, entry(mm.Name, mm.Description, mm.ContextWindow))
	}
	if name == "" {
		WriteJSON(w, http.StatusOK, map[string]any{"models": models})
		return
	}
	for _, m := range models {
		if m["baseModelId"] == name {
			WriteJSON(w, http.StatusOK, m)
			return
		}
	}
	WriteError(w, r, ErrModelNotGranted(name))
}

// injectGeminiInstructions puts text first in a native body's
// systemInstruction (Child Safety, router instructions).
func injectGeminiInstructions(m map[string]json.RawMessage, text string) bool {
	part := map[string]string{"text": text}
	// Google takes system_instruction too. Both in one body would leave it to
	// the reader which one counts.
	if raw, snake := m["system_instruction"]; snake {
		if own, camel := m["systemInstruction"]; !camel || isNull(own) {
			m["systemInstruction"] = raw
		}
		delete(m, "system_instruction")
	}
	raw, has := m["systemInstruction"]
	if !has || isNull(raw) {
		m["systemInstruction"], _ = json.Marshal(map[string]any{"parts": []any{part}})
		return true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		m["systemInstruction"], _ = json.Marshal(map[string]any{"parts": []any{map[string]string{"text": prependText(text, s)}}})
		return true
	}
	var c map[string]json.RawMessage
	if json.Unmarshal(raw, &c) != nil || c == nil {
		return false
	}
	var parts []json.RawMessage
	if p, ok := c["parts"]; ok && !isNull(p) && json.Unmarshal(p, &parts) != nil {
		return false
	}
	first, _ := json.Marshal(part)
	c["parts"], _ = json.Marshal(append([]json.RawMessage{first}, parts...))
	m["systemInstruction"], _ = json.Marshal(c)
	return true
}

// answerGeminiCountTokens answers countTokens for a model whose provider
// has no counting endpoint (any upstream but Gemini): an estimate from the
// request's text, recorded like every proxied call but never billed.
func (s *Server) answerGeminiCountTokens(w http.ResponseWriter, r *http.Request, event *store.UsageEvent, body []byte, subject quota.Subject, model *store.Model, upstreamName string, started time.Time, trace *telemetry.TraceContext) {
	n := adapter.GeminiTokenEstimate(body)
	out, _ := json.Marshal(map[string]any{"totalTokens": n})
	event.HTTPStatus = http.StatusOK
	event.AccountingMode = usage.AccountingNone
	event.ResponseBytes = int64(len(out))
	event.LatencyMs = int(time.Since(started).Milliseconds())
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Janus-Token-Count", "estimated")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
	s.recordEvent(r.Context(), event, subject, model, trace)
	s.observeProxyMetrics(event, upstreamName, started)
}
