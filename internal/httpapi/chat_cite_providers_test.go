package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/adapter"
)

// Where the source numbers of a finished answer stand, for each provider's way
// of citing: OpenAI writes a link and gives its characters, xAI writes
// numbers of its own, Claude cites the text block it writes, Google gives bytes.

var citeSpot = regexp.MustCompile(`‹(\d)›`)

// citeSource is the page behind ‹n›. The second one has brackets in it.
func citeSource(id int) string {
	if id == 2 {
		return "https://en.wikipedia.org/wiki/Mercury_(planet)"
	}
	return fmt.Sprintf("https://s%d.example/p", id)
}

// citeWant replaces the spots with the numbers a reader sees.
func citeWant(marked string) string {
	numbers := map[string]int{}
	last := 0
	var out strings.Builder
	for _, loc := range citeSpot.FindAllStringSubmatchIndex(marked, -1) {
		out.WriteString(marked[last:loc[0]])
		id := marked[loc[2]:loc[3]]
		if numbers[id] == 0 {
			numbers[id] = len(numbers) + 1
		}
		n, _ := strconv.Atoi(id)
		fmt.Fprintf(&out, " [[%d]](%s)", numbers[id], chatCiteURL(citeSource(n)))
		last = loc[1]
	}
	return out.String() + marked[last:]
}

type citePassage struct {
	text string
	id   int // 0 = not cited
}

func citePassages(marked string) (all []citePassage) {
	last := 0
	for _, loc := range citeSpot.FindAllStringSubmatchIndex(marked, -1) {
		id, _ := strconv.Atoi(marked[loc[2]:loc[3]])
		all = append(all, citePassage{marked[last:loc[0]], id})
		last = loc[1]
	}
	if last < len(marked) {
		all = append(all, citePassage{text: marked[last:]})
	}
	return all
}

// responsesCites is an OpenAI or xAI stream: write is what the provider puts
// into the text for a source, which its citation then covers. The answer is
// the second part of the reply, and positions count from its beginning.
func responsesCites(marked string, write func(id int) (before, mark string)) (adapter.StreamTransformer, []string) {
	lines := []string{`data: {"type":"response.created","response":{"id":"resp_1"}}`,
		`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"👍 Ich sehe nach.\n\n"}`}
	var cites []string
	at := 0
	say := func(text string) {
		at += utf8.RuneCountInString(text)
		lines = append(lines, fmt.Sprintf(`data: {"type":"response.output_text.delta","output_index":2,"content_index":0,"delta":%s}`, citeJSON(text)))
	}
	for _, p := range citePassages(marked) {
		say(p.text)
		if p.id > 0 {
			before, mark := write(p.id)
			say(before)
			from := at
			say(mark)
			cites = append(cites, fmt.Sprintf(`data: {"type":"response.output_text.annotation.added","output_index":2,"content_index":0,"annotation":{"type":"url_citation","url":%q,"title":"T","start_index":%d,"end_index":%d}}`, citeSource(p.id), from, at))
		}
	}
	return adapter.ResponsesFallback().NewStreamTransformer(&adapter.Request{Path: "/v1/chat/completions", Streaming: true}, nil), append(lines, cites...)
}

func claudeCites(marked string) (adapter.StreamTransformer, []string) {
	lines := []string{`data: {"type":"message_start","message":{"id":"m","model":"claude","usage":{"input_tokens":1}}}`}
	for i, p := range citePassages("👍 Ich sehe nach.\n\n‹9›" + marked) {
		lines = append(lines, fmt.Sprintf(`data: {"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, i))
		if p.id > 0 && p.id < 9 {
			lines = append(lines, fmt.Sprintf(`data: {"type":"content_block_delta","index":%d,"delta":{"type":"citations_delta","citation":{"type":"web_search_result_location","url":%q,"title":"T"}}}`, i, citeSource(p.id)))
		}
		lines = append(lines, fmt.Sprintf(`data: {"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%s}}`, i, citeJSON(p.text)),
			fmt.Sprintf(`data: {"type":"content_block_stop","index":%d}`, i))
	}
	return (&adapter.Anthropic{}).NewStreamTransformer(&adapter.Request{Path: "/v1/chat/completions"}, nil), lines
}

func googleCites(marked string) (adapter.StreamTransformer, []string) {
	const intro = "👍 Ich sehe nach.\n\n"
	said := intro
	var chunks, supports []string
	for _, p := range citePassages(marked) {
		if p.id > 0 {
			supports = append(supports, fmt.Sprintf(`{"segment":{"startIndex":%d,"endIndex":%d,"text":%s},"groundingChunkIndices":[%d]}`, len(said), len(said)+len(p.text), citeJSON(p.text), len(chunks)))
			chunks = append(chunks, fmt.Sprintf(`{"web":{"uri":%q,"title":"T"}}`, citeSource(p.id)))
		}
		said += p.text
	}
	return (&adapter.Gemini{}).NewStreamTransformer(&adapter.Request{Path: "/v1/chat/completions", Body: []byte(`{"model":"gemini-3.8-flash","tools":[{"type":"web_search"}]}`)}, nil), []string{
		fmt.Sprintf(`data: {"candidates":[{"content":{"parts":[{"text":%s}]}}]}`, citeJSON(said)),
		fmt.Sprintf(`data: {"candidates":[{"content":{"parts":[{"text":""}]},"finishReason":"STOP","groundingMetadata":{"webSearchQueries":["q"],"groundingChunks":[%s],"groundingSupports":[%s]}}]}`,
			strings.Join(chunks, ","), strings.Join(supports, ",")),
	}
}

func citeJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestChatSourceNumbersStandBehindTheirPassage(t *testing.T) {
	for _, c := range []struct {
		name string
		// said marks where a provider that names passages ends one, and want
		// where the number belongs ("" = there).
		said, want string
	}{
		{"English", "Talks resume today.‹1› The harbor is closed‹2›, says the ministry.‹3›\nMore.", ""},
		{"no space behind the stop", "Talks resume today.‹1›The harbor is closed.‹2›", ""},
		{"cut inside a word", "The har‹1›bor is closed.", "The harbor‹1› is closed."},
		{"accents", "Das Cafe\u0301‹1› öffnet größe‹2›r.", "Das Cafe\u0301‹1› öffnet größer‹2›."},
		{"Chinese", "东京是日本的首都。‹1›人口约为一千四百万‹2›，是最大的城市。‹3›", ""},
		{"Chinese with a Latin word", "它使用Go‹1›语言编写。‹2›完成。", ""},
		{"Japanese", "東京タワー‹1›は高さ333‹2›メートルです。1958年に完成しました。‹3›ほか", ""},
		{"Thai", "กรุงเทพเป็นเมืองหลวง‹1›ของประเทศไทย‹2›", ""},
		{"Korean", "서울은 수도‹1›입니다. 크다.‹2›", "서울은 수도입니다‹1›. 크다.‹2›"},
		{"emoji", "Great 👍‹1›🏽 work. A day for all 👩‍👩‍👧‹2› here 🎉.‹3›", "Great 👍🏽‹1› work. A day for all 👩‍👩‍👧‹2› here 🎉.‹3›"},
		{"bold", "It is **new‹1›** now.‹2› 这是**新‹3›**的。", "It is **new**‹1› now.‹2› 这是**新**‹3›的。"},
		{"code", "Run `go version`.‹1›\n\n```sh\ngo‹2› version\n```\n\nDone.‹3›", "Run `go version`.‹1›\n\n```sh\ngo version\n```\n\nDone.‹3›"},
		{"list", "- First\n‹1›- 第二\n‹2›  1. Third.‹3›\n", "- First‹1›\n- 第二‹2›\n  1. Third.‹3›\n"},
		{"table", "| City | People |\n| --- | ---: |\n‹1›| Oslo | 700,000 |‹2›\n| 東京 |‹3› 一千四百万 |\n\n‹4›More.",
			"| City | People‹1› |\n| --- | ---: |\n| Oslo | 700,000‹2› |\n| 東京‹3› | 一千四百万‹4› |\n\nMore."},
		{"table without bars outside", "City | People\n--- | ---\nOslo | 700,000‹1›\nBergen | 290,000\n‹2›", "City | People\n--- | ---\nOslo | 700,000‹1›\nBergen | 290,000‹2›\n"},
		{"table that begins the answer with an empty cell", "| | A |\n|---|---|\n|‹1› x | |\n‹2›", "| | A‹1› |\n|---|---|\n| x‹2› | |\n"},
		{"bars that are no table", "The norm |x|‹1› is never negative.\n|y|‹2›", ""},
	} {
		want := c.want
		if want == "" {
			want = c.said
		}
		links := func(id int) (string, string) { return " ", "([s.example](" + citeSource(id) + "))" }
		numbers := func(id int) (string, string) { return "", "[[7]](" + citeSource(id) + ")" }
		for provider, stream := range map[string]func() (adapter.StreamTransformer, []string){
			"OpenAI": func() (adapter.StreamTransformer, []string) { return responsesCites(want, links) },
			"xAI":    func() (adapter.StreamTransformer, []string) { return responsesCites(want, numbers) },
			"Claude": func() (adapter.StreamTransformer, []string) { return claudeCites(c.said) },
			"Google": func() (adapter.StreamTransformer, []string) { return googleCites(c.said) },
		} {
			t.Run(c.name+"/"+provider, func(t *testing.T) {
				live := &chatLiveRun{}
				sink := &chatSink{header: http.Header{"Content-Type": {"text/event-stream"}}, live: live}
				tr, lines := stream()
				for _, l := range lines {
					out, err := tr.TransformStreamLine([]byte(l + "\n"))
					if err != nil {
						t.Fatal(err)
					}
					_, _ = sink.Write(out)
				}
				content, _, _ := live.snapshot()
				got := live.extras.cite(content)
				_, answer, _ := strings.Cut(got, "Ich sehe nach.\n\n")
				if answer != citeWant(want) {
					t.Errorf("got  %q\nwant %q\nfrom %q", answer, citeWant(want), content)
				}
				if again := live.extras.cite(got); again != got {
					t.Errorf("a second time: %q", again)
				}
			})
		}
	}
}
