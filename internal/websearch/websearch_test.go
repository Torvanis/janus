package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSearchEachProvider(t *testing.T) {
	var got *http.Request
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		b := make([]byte, 4096)
		n, _ := r.Body.Read(b)
		body = string(b[:n])
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/search") && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"results":[{"title":"A","url":"https://a.test/1","content":"alpha"},{"title":"bad","url":"javascript:alert(1)","content":"x"}]}`))
		case r.URL.Path == "/brave":
			_, _ = w.Write([]byte(`{"web":{"results":[{"title":"<b>B</b>","url":"https://b.test","description":"be <strong>bold</strong>"}]}}`))
		case r.URL.Path == "/exa":
			_, _ = w.Write([]byte(`{"results":[{"title":"E","url":"https://e.test","highlights":["one","two"]}]}`))
		case r.URL.Path == "/tavily":
			_, _ = w.Write([]byte(`{"results":[{"title":"T","url":"https://t.test","content":"tee"}]}`))
		}
	}))
	defer srv.Close()
	BraveURL, ExaURL, TavilyURL = srv.URL+"/brave", srv.URL+"/exa", srv.URL+"/tavily"
	ctx := context.Background()

	r, err := Search(ctx, srv.Client(), Config{Provider: "searxng", URL: srv.URL}, "news")
	if err != nil || len(r) != 1 || r[0].URL != "https://a.test/1" || got.URL.Query().Get("format") != "json" {
		t.Fatalf("searxng = %+v %v (%s)", r, err, got.URL)
	}
	r, err = Search(ctx, srv.Client(), Config{Provider: "brave", Key: "k1"}, "news")
	if err != nil || r[0].Title != "B" || r[0].Snippet != "be bold" || got.Header.Get("X-Subscription-Token") != "k1" {
		t.Fatalf("brave = %+v %v", r, err)
	}
	r, err = Search(ctx, srv.Client(), Config{Provider: "exa", Key: "k2", MaxResults: 3}, "news")
	var eb map[string]any
	_ = json.Unmarshal([]byte(body), &eb)
	if err != nil || r[0].Snippet != "one … two" || got.Header.Get("x-api-key") != "k2" || eb["numResults"] != float64(3) {
		t.Fatalf("exa = %+v %v %s", r, err, body)
	}
	r, err = Search(ctx, srv.Client(), Config{Provider: "tavily", Key: "k3"}, "news")
	if err != nil || r[0].Snippet != "tee" || got.Header.Get("Authorization") != "Bearer k3" {
		t.Fatalf("tavily = %+v %v", r, err)
	}
	if _, err := Search(ctx, srv.Client(), Config{Provider: "brave"}, "news"); err != ErrNotConfigured {
		t.Fatalf("brave without key: %v", err)
	}
	if !strings.Contains(FormatForModel("news", r, time.Now()), "[1] T\nhttps://t.test") {
		t.Fatalf("format = %s", FormatForModel("news", r, time.Now()))
	}
}

func TestSearchNamesTheProblem(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	BraveURL = srv.URL
	_, err := Search(context.Background(), srv.Client(), Config{Provider: "brave", Key: "bad"}, "news")
	if err == nil || !strings.Contains(err.Error(), "Brave Search refused the API key") {
		t.Fatalf("err = %v", err)
	}
}

// A long query or result in another script is cut between two letters, and the
// date is the one the caller goes by.
func TestSearchTextIsCutBetweenLetters(t *testing.T) {
	var asked string
	answer, status := strings.Repeat("東", 300), http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Query().Get("q")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = w.Write([]byte(answer))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]string{{"title": "T", "url": "https://a.test", "content": answer}}})
	}))
	defer srv.Close()
	search := func(query string) ([]Result, error) {
		return Search(context.Background(), nil, Config{Provider: "searxng", URL: srv.URL, MaxResults: 1}, query)
	}
	res, err := search(strings.Repeat("東", 200))
	if err != nil {
		t.Fatal(err)
	}
	if asked != strings.Repeat("東", 133) || res[0].Snippet != strings.Repeat("東", 266)+"…" {
		t.Errorf("asked %q, snippet %q", asked, res[0].Snippet)
	}
	if out := FormatForModel("q", res, time.Date(2026, 12, 29, 20, 0, 0, 0, time.FixedZone("", -7*3600))); !strings.Contains(out, "searched 2026-12-29") {
		t.Errorf("the date: %s", out)
	}
	answer = "short 東"
	if res, _ := search("news"); asked != "news" || res[0].Snippet != answer {
		t.Errorf("asked %q, snippet %q", asked, res[0].Snippet)
	}
	answer, status = strings.Repeat("é", 200), http.StatusBadGateway
	// The answer is for the administrator's test only, not for the error's text.
	_, err = search("a" + strings.Repeat("é", 300))
	var refused *AnswerError
	if !errors.As(err, &refused) || refused.Body != strings.Repeat("é", 80)+"…" || strings.Contains(err.Error(), "é") || asked != "a"+strings.Repeat("é", 199) {
		t.Errorf("asked %q, error %v, answer %+v", asked, err, refused)
	}
}
