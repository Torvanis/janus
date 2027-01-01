package secgw

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/secgw/stream"
	"github.com/torvanis/janus/internal/store"
)

func quoteJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// callStreams is a tool call as each API streams it, in pieces of size bytes.
func callStreams(args string, size int) map[string][]string {
	out := map[string][]string{}
	add := func(api, format string, piece string) {
		out[api] = append(out[api], "data: "+fmt.Sprintf(format, quoteJSON(piece))+"\n\n")
	}
	for at := 0; at < len(args); at += size {
		piece := args[at:min(at+size, len(args))]
		add("chat", `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":%s}}]}}]}`, piece)
		add("Anthropic", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%s}}`, piece)
		add("Responses", `{"type":"response.function_call_arguments.delta","item_id":"f","output_index":0,"delta":%s}`, piece)
	}
	add("Responses", `{"type":"response.function_call_arguments.done","item_id":"f","output_index":0,"arguments":%s}`, args)
	return out
}

// streamedArguments joins the pieces of a tool call again.
func streamedArguments(t *testing.T, frames [][]byte) string {
	t.Helper()
	var out strings.Builder
	for _, f := range frames {
		var v struct {
			Choices []struct {
				Delta struct {
					ToolCalls []struct{ Function struct{ Arguments string } } `json:"tool_calls"`
				}
			}
			Delta json.RawMessage
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(string(f), "data: ")), &v); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if len(v.Choices) > 0 {
			out.WriteString(v.Choices[0].Delta.ToolCalls[0].Function.Arguments)
			continue
		}
		var s string
		var block struct {
			PartialJSON string `json:"partial_json"`
		}
		if json.Unmarshal(v.Delta, &s) != nil {
			_ = json.Unmarshal(v.Delta, &block)
		}
		out.WriteString(s + block.PartialJSON)
	}
	return out.String()
}

// Tool-call arguments are JSON written as a string: what stands behind a line
// break, a tab or another escape begins a word there as it does in a message.
// This is so for every check, on every API, streamed or not.
func TestWordsBehindAnEscapeInToolArguments(t *testing.T) {
	const key = "AKIA" + "QWERTYUIOPASDFGH"
	for _, tc := range []struct {
		name, content, found string
		kind                 store.SecgwCheckKind
	}{
		{"in a line (control)", "Shopping list: blueberry jam", "blueberry", store.SecgwCheckTerms},
		{"term at the start of a line", "Shopping list\nblueberry jam\nbread", "blueberry", store.SecgwCheckTerms},
		{"term after a tab", "Shopping list\tblueberry jam", "blueberry", store.SecgwCheckTerms},
		{"term in curly quotes", "the \u201cblueberry\u201d jam", "blueberry", store.SecgwCheckTerms},
		{"card", "Card\n4111 1111 1111 1111\nend", "4111 1111 1111 1111", store.SecgwCheckPII},
		{"Social Security number", "Number\t536-22-1234\nend", "536-22-1234", store.SecgwCheckPII},
		{"secret", "Key\n" + key + "\nend", key, store.SecgwCheckSecrets},
	} {
		// As a program writes it, and as one that escapes every character
		// that is not ASCII does.
		args := quoteJSON(map[string]string{"content": tc.content, "path": "list.txt"})
		args = strings.NewReplacer("\u201c", `\u201c`, "\u201d", `\u201d`).Replace(args)
		call := `"function":{"name":"write_file","arguments":` + quoteJSON(args) + `}`
		request := `{"messages":[{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}},{"id":"c","type":"function",` + call + `}]}]}`
		input := `{"input":[{"type":"function_call","call_id":"c","name":"write_file","arguments":` + quoteJSON(args) + `}]}`
		result := `{"messages":[{"role":"tool","tool_call_id":"c","content":` + quoteJSON(args) + `}]}`
		reply := `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c","type":"function",` + call + `}]}}]}`
		output := `{"output":[{"type":"function_call","call_id":"c","name":"write_file","arguments":` + quoteJSON(args) + `}]}`
		list := termList("l1", "Fruit", store.SecgwTermExact, "blueberry")

		eng, eff := engineWithCheck(t, tc.kind, store.SecgwModeBlock, list)
		for what, body := range map[string]string{"chat": request, "Responses": input, "tool result": result} {
			if dec, err := eng.Ingress(context.Background(), eff, Request{Body: []byte(body)}); err != nil || dec.Action != store.SecgwActionBlocked {
				t.Errorf("%s, %s request: action %q, %v", tc.name, what, dec.Action, err)
			}
		}
		for what, body := range map[string]string{"chat": reply, "Responses": output} {
			res := eng.Egress(eff, []byte(body))
			if res.Action != store.SecgwActionBlocked {
				t.Errorf("%s, %s reply: action %q", tc.name, what, res.Action)
				continue
			}
			if v := res.Violations[0]; v.Text != tc.found || args[v.Offset:v.Offset+v.Length] != tc.found {
				t.Errorf("%s, %s reply: recorded %q at %d+%d", tc.name, what, v.Text, v.Offset, v.Length)
			}
		}

		// A redaction takes the match and nothing else.
		eng, eff = engineWithCheck(t, tc.kind, store.SecgwModeRedact, list)
		gone := func(what, got string) {
			t.Helper()
			var v struct{ Content, Path string }
			if err := json.Unmarshal([]byte(got), &v); err != nil {
				t.Errorf("%s, %s: arguments are not JSON: %s", tc.name, what, got)
				return
			}
			before, after, _ := strings.Cut(tc.content, tc.found)
			if v.Path != "list.txt" || strings.Contains(v.Content, tc.found) || !strings.HasPrefix(v.Content, before) || !strings.HasSuffix(v.Content, after) {
				t.Errorf("%s, %s: redacted to %q", tc.name, what, v.Content)
			}
		}
		dec, _ := eng.Ingress(context.Background(), eff, Request{Body: []byte(request)})
		var sent struct {
			Messages []struct {
				ToolCalls []struct{ Function struct{ Arguments string } } `json:"tool_calls"`
			}
		}
		if err := json.Unmarshal(dec.Body, &sent); err != nil {
			t.Fatalf("%s: %v (action %q)", tc.name, err, dec.Action)
		}
		gone("request", sent.Messages[0].ToolCalls[1].Function.Arguments)

		for size := 1; size <= len(args); size++ {
			for api, frames := range callStreams(args, size) {
				h := stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
				var out [][]byte
				matches := 0
				for _, f := range frames {
					res := h.Feed([]byte(f))
					out, matches = append(out, res.Release...), matches+len(res.Matches)
				}
				res := h.Finish()
				out, matches = append(out, res.Release...), matches+len(res.Matches)
				if matches != 1 {
					t.Fatalf("%s, %s stream, %d bytes a piece: %d matches", tc.name, api, size, matches)
				}
				if api == "Responses" {
					var done struct{ Arguments string }
					_ = json.Unmarshal([]byte(strings.TrimPrefix(string(out[len(out)-1]), "data: ")), &done)
					gone(api+" stream, the whole call", done.Arguments)
					out = out[:len(out)-1]
				}
				gone(api+" stream", streamedArguments(t, out))
			}
		}
	}
}

// The escape itself is no part of a word: the "n" of a line break does not
// make a term of the word behind it.
func TestAnEscapeIsNotPartOfAWord(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeBlock, termList("l1", "Fruit", store.SecgwTermSubstring, "nectarine"))
	args := quoteJSON(map[string]string{"content": "the word\nectarine"})
	if res := eng.Egress(eff, []byte(`{"choices":[{"index":0,"message":{"tool_calls":[{"function":{"arguments":`+quoteJSON(args)+`}}]}}]}`)); res.Action != "" {
		t.Errorf("reply: %q %+v", res.Action, res.Violations)
	}
	for api, frames := range callStreams(args, 3) {
		h := stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
		for _, f := range frames {
			if h.Feed([]byte(f)).Cut {
				t.Errorf("%s stream was cut", api)
			}
		}
	}
}
