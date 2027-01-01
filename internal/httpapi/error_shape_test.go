package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// Report and team errors have the fields the documentation promises for every
// error: message, code, type, request_id and docs_url.
func TestReportErrorsHaveTheDocumentedFields(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	bizLicense(t, h)
	for _, c := range []struct {
		method, path string
		body         any
		status       int
		code, kind   string
	}{
		{http.MethodPost, "/api/v1/reports/runs", map[string]any{"nonsense": 1}, 400, "invalid_request_error", "invalid_request_error"},
		{http.MethodGet, "/api/v1/reports/runs?limit=x", nil, 400, "invalid_limit", "invalid_request_error"},
		{http.MethodGet, "/api/v1/reports/runs/nobody", nil, 404, "not_found_error", "invalid_request_error"},
	} {
		rec := h.do(c.method, c.path, c.body)
		e, _ := decodeBody(t, rec)["error"].(map[string]any)
		if rec.Code != c.status || e["code"] != c.code || e["type"] != c.kind || e["message"] == "" ||
			e["docs_url"] != "/docs/api/errors#"+c.code || e["request_id"] == nil || e["request_id"] != rec.Header().Get("X-Janus-Request-ID") {
			t.Errorf("%s %s: %d %v", c.method, c.path, rec.Code, e)
		}
	}
	rec := httptest.NewRecorder()
	teamHTTPError(rec, httptest.NewRequest(http.MethodPost, "/", nil), store.ErrLastTeamLeader)
	if e, _ := decodeBody(t, rec)["error"].(map[string]any); rec.Code != http.StatusConflict || e["type"] == nil || e["docs_url"] != "/docs/api/errors#team_action_failed" {
		t.Errorf("team error: %d %v", rec.Code, e)
	}
}

// docs_url leads somewhere: every code written in this package is in the
// documentation's error catalog.
func TestEveryErrorCodeIsInTheCatalog(t *testing.T) {
	docs, err := os.ReadFile("../../web/src/routes/docs/content.ts")
	if err != nil {
		t.Fatal(err)
	}
	catalog, _, _ := strings.Cut(string(docs), "export const GLOSSARY")
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	written := regexp.MustCompile(`(?:newError\(|(?:reportHTTPErrorCode|errorBody)\(w, |reportValidationError\(w, )[^,\n]+, "([a-z_.]+)"`)
	constant := regexp.MustCompile(`(?m)^\s+Code[A-Za-z]+\s*=\s*"([^"]+)"`)
	codes := map[string]string{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, re := range []*regexp.Regexp{written, constant} {
			for _, m := range re.FindAllStringSubmatch(string(src), -1) {
				codes[m[1]] = f
			}
		}
	}
	if len(codes) < 60 {
		t.Fatalf("only %d codes found", len(codes))
	}
	for code, file := range codes {
		if !strings.Contains(catalog, "code: '"+code+"'") {
			t.Errorf("%s (%s) is not in ERROR_CATALOG", code, file)
		}
	}
}
