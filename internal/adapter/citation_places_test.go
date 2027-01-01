package adapter

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// cited reads a chat stream as a client does and returns its text and, for
// each citation with a place, the words it points at.
func cited(t *testing.T, tr StreamTransformer, lines ...string) (text string, places []string, raw string) {
	t.Helper()
	var all strings.Builder
	for _, l := range lines {
		b, err := tr.TransformStreamLine([]byte(l))
		if err != nil {
			t.Fatal(err)
		}
		all.Write(b)
	}
	type place struct {
		URL   string `json:"url"`
		Start int    `json:"start_index"`
		End   int    `json:"end_index"`
	}
	var found []place
	for _, frame := range strings.Split(all.String(), "\n") {
		var c struct {
			Choices []struct {
				Delta struct {
					Content     string `json:"content"`
					Annotations []struct {
						URLCitation place `json:"url_citation"`
					} `json:"annotations"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(frame, "data: ")), &c) != nil {
			continue
		}
		for _, ch := range c.Choices {
			text += ch.Delta.Content
			for _, a := range ch.Delta.Annotations {
				found = append(found, a.URLCitation)
			}
		}
	}
	chars := []rune(text)
	for _, p := range found {
		if p.End > len(chars) || p.Start > p.End {
			t.Fatalf("%+v points outside %q", p, text)
		}
		places = append(places, fmt.Sprintf("%s=%s", p.URL, string(chars[p.Start:p.End])))
	}
	return text, places, all.String()
}

func same(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("citations:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Claude cites a passage while it writes it; the citation is sent when the
// passage ends, with its place.
func TestClaudeCitationsHaveTheirPlace(t *testing.T) {
	block := func(i int, text, url string) []string {
		return []string{
			fmt.Sprintf(`data: {"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, i),
			fmt.Sprintf(`data: {"type":"content_block_delta","index":%d,"delta":{"type":"citations_delta","citation":{"type":"web_search_result_location","url":%q,"title":"T"}}}`, i, url),
			fmt.Sprintf(`data: {"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%q}}`, i, text),
			fmt.Sprintf(`data: {"type":"content_block_stop","index":%d}`, i),
		}
	}
	lines := append([]string{`data: {"type":"message_start","message":{"id":"m","model":"claude","usage":{"input_tokens":1}}}`},
		append(block(0, "Größe 5 km. ", "https://a.example/"), block(1, "Neu.", "https://b.example/")...)...)
	_, places, _ := cited(t, (&Anthropic{}).NewStreamTransformer(&Request{Path: "/v1/chat/completions"}, nil), lines...)
	same(t, places, "https://a.example/=Größe 5 km. ", "https://b.example/=Neu.")
}

// Claude reports a search that failed inside a normal answer.
func TestClaudeSearchThatFailed(t *testing.T) {
	_, _, raw := cited(t, (&Anthropic{}).NewStreamTransformer(&Request{Path: "/v1/chat/completions"}, nil),
		`data: {"type":"message_start","message":{"id":"m","model":"claude","usage":{"input_tokens":1}}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"web_search_tool_result","tool_use_id":"s","content":{"type":"web_search_tool_result_error","error_code":"too_many_requests"}}}`)
	if !strings.Contains(raw, `"status":"failed"`) || !strings.Contains(raw, "too many searches at the moment") {
		t.Errorf("stream: %s", raw)
	}
}

// Google counts bytes and sends its suggestions once, as it made them.
func TestGoogleCitationsHaveTheirPlace(t *testing.T) {
	tr := (&Gemini{}).NewStreamTransformer(&Request{Path: "/v1/chat/completions", Body: []byte(`{"model":"gemini-3.8-flash","tools":[{"type":"web_search"}]}`)}, nil)
	_, places, raw := cited(t, tr,
		`data: {"candidates":[{"content":{"parts":[{"text":"Größe 5 km. Neu."}]}}]}`,
		`data: {"candidates":[{"content":{"parts":[{"text":""}]},"finishReason":"STOP","groundingMetadata":{"webSearchQueries":["a","b"],"searchEntryPoint":{"renderedContent":"<div>chips</div>"},`+
			`"groundingChunks":[{"web":{"uri":"https://a.example/","title":"a"}},{"web":{"uri":"https://b.example/","title":"b"}},{"web":{"uri":"https://c.example/","title":"c"}}],`+
			`"groundingSupports":[{"segment":{"startIndex":0,"endIndex":13,"text":"Größe 5 km."},"groundingChunkIndices":[0,9]},{"segment":{"startIndex":3,"endIndex":4,"text":"Neu."},"groundingChunkIndices":[1]}]}}]}`)
	same(t, places, "https://a.example/=Größe 5 km.", "https://b.example/=Neu.", "https://c.example/=")
	if n := strings.Count(raw, "chips"); n != 1 {
		t.Errorf("the suggestions were sent %d times", n)
	}
}

// Positions of the Responses API count from the part they belong to.
func TestResponsesCitationsHaveTheirPlace(t *testing.T) {
	delta := func(out int, text string) string {
		return fmt.Sprintf(`data: {"type":"response.output_text.delta","output_index":%d,"content_index":0,"delta":%q}`, out, text)
	}
	tr := ResponsesFallback().NewStreamTransformer(&Request{Path: "/v1/chat/completions", Streaming: true}, nil)
	_, places, raw := cited(t, tr, `data: {"type":"response.created","response":{"id":"resp_1"}}`, delta(0, "Ich sehe nach. "), delta(2, "Größe 5 km."),
		`data: {"type":"response.output_text.annotation.added","output_index":2,"content_index":0,"annotation":{"type":"url_citation","url":"https://a.example/","title":"1","start_index":0,"end_index":11}}`,
		`data: {"type":"response.output_item.done","output_index":3,"item":{"type":"web_search_call","status":"failed","action":{"type":"search","query":"q"}}}`)
	same(t, places, "https://a.example/=Größe 5 km.")
	if !strings.Contains(raw, `"status":"failed"`) {
		t.Errorf("a search that failed: %s", raw)
	}
}

// xAI's address in its current documentation is the same provider.
func TestGrokHosts(t *testing.T) {
	for _, u := range []string{"https://api.x.ai/v1", "https://api.grok.com/v1", "https://us.api.grok.com/v1"} {
		if !HostedToolSupport(u)["web_search"] || !QuotesCallCost(u) || MetadataProvider("openai_compatible", u) != "xai" || SearchProvider("openai_compatible", u) != "Grok" {
			t.Errorf("%s is not known as xAI", u)
		}
	}
	if HostedToolSupport("https://api.grok.com.example.net/v1") != nil {
		t.Error("another host passes for xAI")
	}
}
