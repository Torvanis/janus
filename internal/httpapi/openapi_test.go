package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/config"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/telemetry"
)

// openapiSpecPath is the published spec the docs site offers for download.
const openapiSpecPath = "../../web/public/openapi.json"

func loadSpecPaths(t *testing.T) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(openapiSpecPath)
	if err != nil {
		t.Fatalf("read %s: %v", openapiSpecPath, err)
	}
	var spec struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse %s: %v", openapiSpecPath, err)
	}
	if len(spec.Paths) == 0 {
		t.Fatalf("%s documents no paths", openapiSpecPath)
	}
	out := map[string][]string{}
	for path, ops := range spec.Paths {
		for method := range ops {
			switch method {
			case "get", "post", "put", "patch", "delete", "head", "options":
				out[path] = append(out[path], strings.ToUpper(method))
			}
		}
		sort.Strings(out[path])
	}
	return out
}

func specTestRouter(t *testing.T) *chi.Mux {
	t.Helper()
	s := &Server{
		Config:  &config.Config{},
		Metrics: telemetry.New("test", "test"),
		Logger:  slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	s.RateLimits = nil
	mux, ok := s.Handler().(*chi.Mux)
	if !ok {
		t.Fatal("Handler() no longer returns a *chi.Mux; update this test's route enumeration")
	}
	return mux
}

var pathParamPattern = regexp.MustCompile(`\{[^}]+\}`)

// TestOpenAPISpecMatchesRouter guards the published spec against router drift
// in both directions: everything documented must route, and every application
// API route must be documented. It exists because the spec is a maintained
// artifact, not generated output — without this test a handler change silently
// diverges from the contract the docs site publishes.
func TestOpenAPISpecMatchesRouter(t *testing.T) {
	specPaths := loadSpecPaths(t)
	mux := specTestRouter(t)

	// Direction 1: every documented operation resolves to a route.
	for path, methods := range specPaths {
		concrete := pathParamPattern.ReplaceAllString(path, "test-value")
		for _, method := range methods {
			rctx := chi.NewRouteContext()
			if !mux.Match(rctx, method, concrete) {
				t.Errorf("documented operation %s %s does not resolve in the router", method, path)
			}
		}
	}

	// Direction 2: every routed application-API endpoint is documented. The
	// proxy catch-all (/v1/*), SPA fallback, and operational endpoints are
	// checked in direction 1 via their documented forms.
	err := chi.Walk(mux, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(route, "/")
		if !strings.HasPrefix(route, "/api/v1") {
			return nil
		}
		documented := false
		for _, m := range specPaths[route] {
			if m == method {
				documented = true
			}
		}
		if !documented {
			t.Errorf("router serves %s %s but %s does not document it", method, route, openapiSpecPath)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk router: %v", err)
	}
}

type specParam struct {
	Ref  string `json:"$ref"`
	Name string `json:"name"`
	In   string `json:"in"`
}

type specOperation struct {
	Parameters  []specParam       `json:"parameters"`
	Security    []json.RawMessage `json:"security"`
	RequestBody struct {
		Content map[string]struct {
			Schema map[string]json.RawMessage `json:"schema"`
		} `json:"content"`
	} `json:"requestBody"`
}

// loadSpecOperations returns every documented call as "post /path", with the
// parameters of its path and any referenced ones filled in.
func loadSpecOperations(t *testing.T) map[string]specOperation {
	t.Helper()
	raw, err := os.ReadFile(openapiSpecPath)
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Parameters map[string]specParam `json:"parameters"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	out := map[string]specOperation{}
	for path, ops := range spec.Paths {
		var shared []specParam
		if v, ok := ops["parameters"]; ok {
			if err := json.Unmarshal(v, &shared); err != nil {
				t.Fatalf("%s parameters: %v", path, err)
			}
		}
		for _, method := range []string{"get", "post", "put", "patch", "delete"} {
			if ops[method] == nil {
				continue
			}
			var op specOperation
			if err := json.Unmarshal(ops[method], &op); err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
			op.Parameters = append(op.Parameters, shared...)
			for i, p := range op.Parameters {
				if p.Ref != "" {
					op.Parameters[i] = spec.Components.Parameters[strings.TrimPrefix(p.Ref, "#/components/parameters/")]
				}
			}
			out[method+" "+path] = op
		}
	}
	return out
}

// TestOpenAPISpecIsUsableByGeneratedClients checks what a client generator
// needs and the router cannot prove: every {name} in a path is declared,
// every call that needs sign-in says so, and a JSON body says what to send.
func TestOpenAPISpecIsUsableByGeneratedClients(t *testing.T) {
	public := map[string]bool{"get /api/v1/config": true, "post /api/v1/docs/feedback": true}
	for call, op := range loadSpecOperations(t) {
		_, path, _ := strings.Cut(call, " ")
		for _, name := range pathParamPattern.FindAllString(path, -1) {
			declared := false
			for _, p := range op.Parameters {
				declared = declared || (p.In == "path" && "{"+p.Name+"}" == name)
			}
			if !declared {
				t.Errorf("%s does not declare its path parameter %s", call, name)
			}
		}
		// The hooks pass on whatever a coding tool sends.
		if !strings.HasPrefix(path, "/api/v1/") || strings.HasPrefix(path, "/api/v1/hooks/") {
			continue
		}
		if len(op.Security) == 0 && !public[call] {
			t.Errorf("%s lists no security, so it reads as public", call)
		}
		schema := op.RequestBody.Content["application/json"].Schema
		if schema == nil {
			continue
		}
		described := false
		for _, k := range []string{"properties", "additionalProperties", "$ref", "allOf", "oneOf", "anyOf"} {
			described = described || schema[k] != nil
		}
		if !described {
			t.Errorf("%s has a JSON body without fields", call)
		}
	}
}

// TestOpenAPISpecBodiesNameTheHandlersFields holds the larger hand-written
// bodies against the structs their handlers decode.
func TestOpenAPISpecBodiesNameTheHandlersFields(t *testing.T) {
	ops := loadSpecOperations(t)
	for call, body := range map[string]any{
		"post /api/v1/admin/upstreams":                         upstreamPayload{},
		"put /api/v1/admin/upstreams/{id}":                     upstreamPayload{},
		"put /api/v1/admin/identity-providers/{id}":            identityProviderBody{},
		"put /api/v1/admin/directory":                          directoryBody{},
		"put /api/v1/admin/quotas/{id}":                        quotaPayload{},
		"post /api/v1/admin/rate-limits":                       rateLimitPayload{},
		"post /api/v1/admin/upstreams/{id}/custom-engine/test": customEngineTestPayload{},
		"post /api/v1/admin/upstreams/{id}/comfyui/workflows":  comfyWorkflowPayload{},
		"post /api/v1/chat/conversations/{id}/messages":        chatSendBody{},
	} {
		var documented map[string]any
		if raw := ops[call].RequestBody.Content["application/json"].Schema["properties"]; raw != nil {
			if err := json.Unmarshal(raw, &documented); err != nil {
				t.Fatalf("%s: %v", call, err)
			}
		}
		typ := reflect.TypeOf(body)
		if len(documented) != typ.NumField() {
			t.Errorf("%s documents %d fields, %s has %d", call, len(documented), typ.Name(), typ.NumField())
		}
		for i := range typ.NumField() {
			name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
			if documented[name] == nil {
				t.Errorf("%s does not document %s", call, name)
			}
		}
	}
}

// TestOpenAPISpecSettingsBodiesNameTheHandlersFields does the same for the
// settings, whose handlers decode stored documents: some of their fields sit in
// an embedded struct, one level down, or are only ever read.
func TestOpenAPISpecSettingsBodiesNameTheHandlersFields(t *testing.T) {
	ops := loadSpecOperations(t)
	for _, c := range []struct {
		call     string
		at       []string
		body     any
		readOnly []string
	}{
		{call: "put /api/v1/admin/chat", body: chatAdminView{}, readOnly: []string{"updated_at", "access_licensed", "search_keys_set",
			"web_page_policy", "web_page_locks", "web_page_proxy", "voice_choices"}},
		{call: "put /api/v1/admin/chat", at: []string{"web_pages"}, body: store.ChatWebPages{}, readOnly: []string{"proxy_enc"}},
		{call: "put /api/v1/admin/voice", body: store.VoiceSetting{}},
		{call: "put /api/v1/chat/settings", body: chatSettingsBody{}},
		{call: "put /api/v1/admin/troubleshooting", body: troubleshootingRequest{}},
		{call: "put /api/v1/admin/troubleshooting", at: []string{"config", "filter"}, body: store.TroubleshootingFilter{}},
		{call: "put /api/v1/admin/troubleshooting", at: []string{"config", "filter", "require"}, body: store.TroubleshootingCriteria{}},
		{call: "put /api/v1/admin/troubleshooting", at: []string{"config", "filter", "exclude"}, body: store.TroubleshootingCriteria{}},
	} {
		where := strings.Join(append([]string{c.call}, c.at...), " ")
		documented := map[string]json.RawMessage{}
		raw := ops[c.call].RequestBody.Content["application/json"].Schema["properties"]
		for _, field := range c.at {
			var props map[string]struct {
				Properties json.RawMessage `json:"properties"`
			}
			if err := json.Unmarshal(raw, &props); err != nil {
				t.Fatalf("%s: %v", where, err)
			}
			if raw = props[field].Properties; raw == nil {
				break
			}
		}
		if raw != nil {
			if err := json.Unmarshal(raw, &documented); err != nil {
				t.Fatalf("%s: %v", where, err)
			}
		}
		fields := map[string]bool{}
		for _, f := range reflect.VisibleFields(reflect.TypeOf(c.body)) {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() || name == "" || name == "-" || slices.Contains(c.readOnly, name) {
				continue
			}
			fields[name] = true
			if documented[name] == nil {
				t.Errorf("%s does not document %s", where, name)
			}
		}
		for name := range documented {
			if !fields[name] {
				t.Errorf("%s documents %s, which the handler does not take", where, name)
			}
		}
	}
}

// TestOpenAPISpecProxySurface pins the OpenAI-compatible surface: the four
// documented proxy operations must stay documented (SDK users download this
// spec), and the proxy catch-all must actually serve them.
func TestOpenAPISpecProxySurface(t *testing.T) {
	specPaths := loadSpecPaths(t)
	mux := specTestRouter(t)
	for path, method := range map[string]string{
		"/v1/chat/completions": http.MethodPost,
		"/v1/completions":      http.MethodPost,
		"/v1/embeddings":       http.MethodPost,
		"/v1/models":           http.MethodGet,
	} {
		found := false
		for _, m := range specPaths[path] {
			if m == method {
				found = true
			}
		}
		if !found {
			t.Errorf("%s %s missing from %s", method, path, openapiSpecPath)
		}
		rctx := chi.NewRouteContext()
		if !mux.Match(rctx, method, path) {
			t.Errorf("proxy surface %s %s does not resolve in the router", method, path)
		}
	}
}
