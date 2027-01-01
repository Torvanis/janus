package websearch

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The error of a failed search is logged and stored, so it never repeats what
// the person searched for, whether the service is away, its address is wrong or
// it quotes the question in its answer.
func TestSearchErrorsLeaveOutTheSearchWords(t *testing.T) {
	brave, exa, tavily := BraveURL, ExaURL, TavilyURL
	defer func() { BraveURL, ExaURL, TavilyURL = brave, exa, tavily }()
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"detail":"cannot search for blueberry"}`))
	}))
	defer echo.Close()
	for name, base := range map[string]string{"away": dead.URL, "not an address": "http://a b", "quotes the question": echo.URL} {
		BraveURL, ExaURL, TavilyURL = base, base, base
		for _, provider := range []string{"searxng", "brave", "exa", "tavily"} {
			_, err := Search(t.Context(), nil, Config{Provider: provider, URL: base, Key: "k"}, "blueberry")
			if err == nil || strings.Contains(err.Error(), "blueberry") || !strings.Contains(err.Error(), Label(provider)) {
				t.Errorf("%s, %s: %v", provider, name, err)
			}
			var answer *AnswerError
			if errors.As(err, &answer) != (base == echo.URL) || (answer != nil && !strings.Contains(answer.Body, "blueberry")) {
				t.Errorf("%s, %s: the administrator's test does not see the answer: %+v", provider, name, answer)
			}
		}
	}
}
