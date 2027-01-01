package httpapi

import (
	"strings"
	"testing"
)

func TestChatCitesSources(t *testing.T) {
	const a, b, c = "https://a.example/x", "https://b.example/y", "https://c.example/z"
	place := func(text, passage, u string) chatCite {
		i := strings.Index(text, passage)
		if i < 0 {
			t.Fatalf("%q is not in %q", passage, text)
		}
		from := len([]rune(text[:i]))
		return chatCite{url: u, start: from, end: from + len([]rune(passage))}
	}
	for _, tc := range []struct {
		name, text  string
		cites       func(text string) []chatCite
		sources     []string
		want, order string
	}{
		{
			name: "Claude and Gemini name passages",
			text: "Größe: 5 km. It is new.\nMore.",
			cites: func(s string) []chatCite {
				return []chatCite{place(s, "Größe: 5 km.", b), place(s, " It is new.\n", a), place(s, " It is new.\n", b)}
			},
			sources: []string{a, b, c},
			want:    "Größe: 5 km. [[1]](" + b + ") It is new. [[2]](" + a + ")[[1]](" + b + ")\nMore.",
			order:   b + " " + a + " " + c,
		},
		{
			name: "OpenAI writes a link",
			text: "Go 1.27.5. ([go.dev](" + a + "?utm_source=openai))",
			cites: func(s string) []chatCite {
				return []chatCite{place(s, "([go.dev]("+a+"?utm_source=openai))", a+"?utm_source=openai")}
			},
			sources: []string{a + "?utm_source=openai"},
			want:    "Go 1.27.5. [[1]](" + a + "?utm_source=openai)",
			order:   a + "?utm_source=openai",
		},
		{
			name:    "xAI numbers its own",
			text:    "One.[[7]](" + b + ") Two.[[3]](" + a + ")",
			cites:   func(s string) []chatCite { return []chatCite{place(s, "[[7]]("+b+")", b)} },
			sources: []string{a, b},
			want:    "One. [[1]](" + b + ") Two. [[2]](" + a + ")",
			order:   b + " " + a,
		},
		{
			name:    "inside bold",
			text:    "It is **new** now.",
			cites:   func(s string) []chatCite { return []chatCite{place(s, "It is **new", a)} },
			sources: []string{a},
			want:    "It is **new** [[1]](" + a + ") now.",
			order:   a,
		},
		{
			name:    "after a bracket",
			text:    "It is 4% (or 4.0%).",
			cites:   func(s string) []chatCite { return []chatCite{place(s, "It is 4% (or 4.0%)", a)} },
			sources: []string{a},
			want:    "It is 4% (or 4.0%) [[1]](" + a + ").",
			order:   a,
		},
		{
			name:    "never in code",
			text:    "Run `go version` now.",
			cites:   func(s string) []chatCite { return []chatCite{place(s, "Run `go", a)} },
			sources: []string{a},
			want:    "Run `go version` now.",
			order:   a,
		},
		{
			name: "only https, and no address that ends the link",
			text: "Fact.",
			cites: func(s string) []chatCite {
				return []chatCite{place(s, "Fact.", "javascript:alert(1)"), place(s, "Fact.", "http://a.example"), place(s, "Fact.", "https://a.example/(x)<b>")}
			},
			want:  "Fact. [[1]](https://a.example/%28x%29%3Cb%3E)",
			order: "https://a.example/(x)<b>",
		},
		{
			name:    "a place outside the text",
			text:    "Short.",
			cites:   func(string) []chatCite { return []chatCite{{url: a, start: 2, end: 900}} },
			sources: []string{a},
			want:    "Short.",
			order:   a,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e chatExtras
			for _, u := range tc.sources {
				e.Sources = append(e.Sources, chatSource{URL: u})
			}
			for _, p := range tc.cites(tc.text) {
				e.addPlace(p.url, p.start, p.end)
			}
			got := e.cite(tc.text)
			var urls []string
			for _, s := range e.Sources {
				urls = append(urls, s.URL)
			}
			if got != tc.want || strings.Join(urls, " ") != tc.order {
				t.Errorf("got  %q\n     %v\nwant %q\n     %v", got, urls, tc.want, tc.order)
			}
			if again := e.cite(got); again != got {
				t.Errorf("a second time: %q", again)
			}
		})
	}
}

// Google's addresses are for the person who asked and are not sent on.
func TestChatHistoryLeavesOutGoogleMarks(t *testing.T) {
	got := chatGoogleMarks.ReplaceAllString("Spain won. [[1]](https://vertexaisearch.cloud.google.com/grounding-api-redirect/AbC_-=) See [[2]](https://a.example/x)", "")
	if got != "Spain won. See [[2]](https://a.example/x)" {
		t.Errorf("%q", got)
	}
}
