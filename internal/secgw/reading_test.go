package secgw

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/secgw/stream"
	"github.com/torvanis/janus/internal/store"
)

func termList(id, name, mode string, terms ...string) *store.SecgwTermList {
	return &store.SecgwTermList{ID: id, Name: name, MatchMode: mode, Severity: "high", Terms: terms}
}

func snapWithTerms(lists []*store.SecgwTermList, policies []*store.SecgwPolicy, bindings []*store.SecgwBinding) *store.SecgwSnapshot {
	s := snapWith(policies, bindings)
	s.TermLists = lists
	return s
}

func optionsJSON(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

// a redaction anywhere in a request must not damage replayed tool calls
// whose arguments span lines (pretty-printed JSON).
func TestToolArgumentsSurviveARedactionElsewhere(t *testing.T) {
	snap := snapWithTerms([]*store.SecgwTermList{termList("l1", "Fruit", store.SecgwTermExact, "blueberry")},
		[]*store.SecgwPolicy{{ID: "p", Name: "p", Enabled: true, Checks: []store.SecgwCheck{{Kind: store.SecgwCheckTerms, Enabled: true, Mode: store.SecgwModeRedact, Direction: store.SecgwDirectionBoth}}}},
		[]*store.SecgwBinding{{ID: "b", PolicyID: "p", ScopeType: store.SecgwScopeOrg}})
	eng, err := NewEngine(snap, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	eff := eng.Resolve(Subject{})
	args := []string{"{\n  \"city\": \"Oslo\",\n  \"days\": 3\n}", `{"unit":"C"}`}
	for name, calls := range map[string][]string{"one call": args[:1], "two calls": args, "first call has no arguments": {"", `{"unit":"C"}`}} {
		var tcs []map[string]any
		for i, a := range calls {
			tcs = append(tcs, map[string]any{"id": "call_" + strconv.Itoa(i), "type": "function", "function": map[string]any{"name": "f", "arguments": a}})
		}
		body, _ := json.Marshal(map[string]any{"model": "m", "messages": []map[string]any{
			{"role": "user", "content": "weather for my blueberry trip?"},
			{"role": "assistant", "content": nil, "tool_calls": tcs},
			{"role": "tool", "tool_call_id": "call_0", "content": "sunny"},
		}})
		dec, err := eng.Ingress(context.Background(), eff, Request{Body: body})
		if err != nil || dec.Action != store.SecgwActionRedacted {
			t.Fatalf("%s: %v %+v", name, err, dec)
		}
		var out struct {
			Messages []struct {
				ToolCalls []struct {
					Function struct{ Arguments string }
				} `json:"tool_calls"`
			}
		}
		if err := json.Unmarshal(dec.Body, &out); err != nil {
			t.Fatal(err)
		}
		for i, tc := range out.Messages[1].ToolCalls {
			if tc.Function.Arguments != calls[i] {
				t.Errorf("%s: call %d arguments sent to the provider = %q, want %q", name, i, tc.Function.Arguments, calls[i])
			}
		}
	}
}

// what one policy adds must not reach callers of another, and an
// unbound policy "affects nothing".
func TestUnboundPolicyAffectsNothing(t *testing.T) {
	bound := &store.SecgwPolicy{ID: "bound", Name: "bound", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeBlock, Direction: store.SecgwDirectionIngress},
		{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeBlock, Direction: store.SecgwDirectionIngress}}}
	draft := &store.SecgwPolicy{ID: "draft", Name: "draft", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeObserve, Direction: store.SecgwDirectionIngress,
			Options: optionsJSON(map[string]any{"extra_rules_toml": "[[rules]]\nid = \"ticket\"\nregex = '''TICKET-[0-9]{4}'''\n"})},
		{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeObserve, Direction: store.SecgwDirectionIngress, Options: optionsJSON(map[string]any{"allow_bare_ssn": true})}}}
	run := func(ps ...*store.SecgwPolicy) (string, string) {
		eng, err := NewEngine(snapWithTerms(nil, ps, []*store.SecgwBinding{{ID: "b", PolicyID: "bound", ScopeType: store.SecgwScopeOrg}}), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := eng.Ingress(context.Background(), eng.Resolve(Subject{}), Request{Body: userBody("please close TICKET-1234 today")})
		b, _ := eng.Ingress(context.Background(), eng.Resolve(Subject{}), Request{Body: userBody("the order number is 536221234 thanks")})
		return a.Action, b.Action
	}
	a1, b1 := run(bound)
	a2, b2 := run(bound, draft)
	if a1 != a2 || b1 != b2 {
		t.Errorf("saving an unbound policy changed live traffic: ticket %q -> %q, nine-digit number %q -> %q", a1, a2, b1, b2)
	}
}

// the verdict cache must not answer for a check that did not run.
func TestVerdictCacheKeepsDirectionsApart(t *testing.T) {
	c := func(dir string) store.SecgwCheck {
		return store.SecgwCheck{Kind: store.SecgwCheckTerms, Enabled: true, Mode: store.SecgwModeBlock, Direction: dir}
	}
	snap := snapWithTerms([]*store.SecgwTermList{termList("l1", "Fruit", store.SecgwTermExact, "blueberry")},
		[]*store.SecgwPolicy{{ID: "org", Name: "org", Enabled: true, Mandatory: true, Checks: []store.SecgwCheck{c(store.SecgwDirectionEgress)}},
			{ID: "team", Name: "team", Enabled: true, Checks: []store.SecgwCheck{c(store.SecgwDirectionBoth)}}},
		[]*store.SecgwBinding{{ID: "b1", PolicyID: "org", ScopeType: store.SecgwScopeOrg}, {ID: "b2", PolicyID: "team", ScopeType: store.SecgwScopeGroup, ScopeID: "g"}})
	eng, _ := NewEngine(snap, nil, nil)
	body := userBody("tell me about the blueberry plan")
	if d, _ := eng.Ingress(context.Background(), eng.Resolve(Subject{}), Request{Body: body}); d.Action != "" {
		t.Fatalf("reply-only policy acted on a request: %q", d.Action)
	}
	if d, _ := eng.Ingress(context.Background(), eng.Resolve(Subject{GroupIDs: []string{"g"}}), Request{Body: body}); d.Action != store.SecgwActionBlocked {
		t.Errorf("the group's request check was skipped (action %q) after someone outside the group sent the same text", d.Action)
	}
}

func engineScanner(eng *Engine, eff *Effective) stream.Scanner {
	return func(_ string, full string, from int) []stream.Match {
		var out []stream.Match
		for _, v := range eng.ScanEgressText(eff, full, from) {
			m := v.Mode
			out = append(out, stream.Match{Offset: v.Offset, Length: v.Length, Until: v.Until, Tag: v, Replacement: v.Replacement, Block: m == store.SecgwModeBlock, Observe: m == store.SecgwModeObserve})
		}
		return out
	}
}

func engineWithCheck(t *testing.T, kind store.SecgwCheckKind, mode string, lists ...*store.SecgwTermList) (*Engine, *Effective) {
	t.Helper()
	snap := snapWithTerms(lists, []*store.SecgwPolicy{{ID: "p", Name: "p", Enabled: true, Checks: []store.SecgwCheck{{Kind: kind, Enabled: true, Mode: mode, Direction: store.SecgwDirectionBoth}}}},
		[]*store.SecgwBinding{{ID: "b", PolicyID: "p", ScopeType: store.SecgwScopeOrg}})
	eng, err := NewEngine(snap, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return eng, eng.Resolve(Subject{})
}

func chatDelta(field, text string) []byte {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{field: text}}}})
	return []byte("data: " + string(b) + "\n\n")
}

// a whole-word term must not match the first half of a longer word that
// arrives in two tokens.
func TestStreamedWholeWordTermWaitsForTheWord(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeBlock, termList("l1", "Fruit", store.SecgwTermExact, "blue"))
	if vs := eng.ScanEgressText(eff, "I like blueberry pie", 0); len(vs) != 0 {
		t.Fatalf("whole text matched: %+v", vs)
	}
	h := stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
	for _, tok := range []string{"I like ", "blue", "berry", " pie"} {
		if res := h.Feed(chatDelta("content", tok)); res.Cut {
			t.Fatalf("the reply \"I like blueberry pie\" was cut at token %q: \"blue\" is not a word in it", tok)
		}
	}
}

// once the answer begins, reasoning that ended must not hold it back.
func TestAnswerStreamsAfterReasoning(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeRedact, termList("l1", "Fruit", store.SecgwTermExact, "blueberry"))
	h := stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
	for i := 0; i < 50; i++ {
		h.Feed(chatDelta("reasoning_content", "thinking it over "))
	}
	sent, got := 0, 0
	for i := 0; i < 2000; i++ {
		res := h.Feed(chatDelta("content", "plain words here "))
		sent += len("plain words here ")
		for _, f := range res.Release {
			got += strings.Count(string(f), "plain words here ") * len("plain words here ")
		}
	}
	if got < sent-2*store.SecgwDefaultHoldBytes {
		t.Errorf("%d bytes of answer produced, %d released before the end of the stream", sent, got)
	}
	// The same answer without reasoning before it.
	h = stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
	got = 0
	for i := 0; i < 2000; i++ {
		for _, f := range h.Feed(chatDelta("content", "plain words here ")).Release {
			got += strings.Count(string(f), "plain words here ") * len("plain words here ")
		}
	}
	if got < sent-2*store.SecgwDefaultHoldBytes {
		t.Errorf("without reasoning: %d of %d released", got, sent)
	}
}

// the same for the paragraph gate Child Safety uses.
func TestGateAnswerStreamsAfterReasoning(t *testing.T) {
	g := stream.NewParagraphGate(func(_, _, _ string) (bool, any) { return false, nil })
	g.Feed(chatDelta("reasoning_content", "thinking it over"))
	n := 0
	for i := 0; i < 20; i++ {
		n += len(g.Feed(chatDelta("content", "A finished paragraph.\n\n")).Release)
	}
	if n == 0 {
		t.Error("20 judged paragraphs were produced and none released before the end of the stream")
	}
}

// every text field of a streamed chat delta is read.
func TestStreamedChatFieldsAreRead(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeBlock, termList("l1", "Fruit", store.SecgwTermExact, "blueberry"))
	for name, frame := range map[string]string{
		"content (control)":    `{"choices":[{"index":0,"delta":{"content":"the blueberry plan"}}]}`,
		"refusal":              `{"choices":[{"index":0,"delta":{"refusal":"the blueberry plan"}}]}`,
		"audio transcript":     `{"choices":[{"index":0,"delta":{"audio":{"transcript":"the blueberry plan"}}}]}`,
		"transcription delta":  `{"type":"transcript.text.delta","delta":"the blueberry plan"}`,
		"transcription done":   `{"type":"transcript.text.done","text":"the blueberry plan"}`,
		"gemini function call": `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{"q":"the blueberry plan"}}}]}}]}`,
	} {
		h := stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
		if !h.Feed([]byte("data: " + frame + "\n\n")).Cut {
			t.Errorf("streamed %s: not read (the same text in a buffered reply is blocked)", name)
		}
	}
}

// a redaction leaves tool arguments valid JSON.
func TestRedactedToolArgumentsStayJSON(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckPII, store.SecgwModeRedact)
	args := `{"card": 4111111111111111, "note": "ok"}`
	body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "c", "type": "function", "function": map[string]any{"name": "pay", "arguments": args}}}}}}})
	res := eng.Egress(eff, body)
	var reply struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct{ Function struct{ Arguments string } } `json:"tool_calls"`
			}
		}
	}
	if err := json.Unmarshal(res.Body, &reply); err != nil || res.Redactions != 1 {
		t.Fatalf("reply: %v, %d redactions: %s", err, res.Redactions, res.Body)
	}
	if a := reply.Choices[0].Message.ToolCalls[0].Function.Arguments; !json.Valid([]byte(a)) || strings.Contains(a, "4111") {
		t.Errorf("reply: arguments after redaction: %s", a)
	}
	in, _ := json.Marshal(map[string]any{"messages": []any{map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "c", "type": "function", "function": map[string]any{"name": "pay", "arguments": args}}}}}})
	dec, _ := eng.Ingress(context.Background(), eff, Request{Body: in})
	msgs, _ := parseMessages(dec.Body)
	for _, m := range msgs {
		if strings.HasSuffix(m.Role, ".tool_calls") && !json.Valid([]byte(m.Text)) {
			t.Errorf("request: arguments after redaction are not JSON: %s", m.Text)
		}
	}
}

// text and JSONL replies are read.
func TestRepliesThatAreNotOneJSONDocument(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeBlock, termList("l1", "Fruit", store.SecgwTermExact, "blueberry"))
	for name, body := range map[string]string{
		"json transcript (control)": `{"text":"the blueberry plan"}`,
		"text transcript":           "the blueberry plan\n",
		"srt transcript":            "1\n00:00:00,000 --> 00:00:02,000\nthe blueberry plan\n",
		"batch output (jsonl)":      `{"custom_id":"a","response":{"body":{"choices":[{"message":{"content":"the blueberry plan"}}]}}}` + "\n" + `{"custom_id":"b","response":{"body":{"choices":[{"message":{"content":"ok"}}]}}}` + "\n",
	} {
		if res := eng.Egress(eff, []byte(body)); res.Action != store.SecgwActionBlocked {
			t.Errorf("%s: action %q, violations %d", name, res.Action, len(res.Violations))
		}
	}
}

// a streamed redaction keeps UTF-8 and the marker of a list with a
// non-ASCII name.
func TestStreamedRedactionKeepsAccentedText(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeRedact, termList("l1", "Fruit", store.SecgwTermExact, "blueberry"))
	h := stream.New(16, eng.MaxSpan(), engineScanner(eng, eff))
	var out string
	for _, tok := range []string{"héllo ", "blue", "berry", " señor, ", "all done here, thank you"} {
		for _, f := range h.Feed(chatDelta("content", tok)).Release {
			out += string(f)
		}
	}
	for _, f := range h.Flush() {
		out += string(f)
	}
	if strings.Contains(out, "\ufffd") {
		t.Error("damaged characters")
	}
	if !strings.Contains(out, "se\\u00f1or") && !strings.Contains(out, "señor") {
		t.Error("text lost")
	}
}

// A redaction marker cut to the length of the match must stay valid text.
func TestStreamedMarkerIsCutAtACharacter(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeRedact, termList("l1", "Äpfel", store.SecgwTermExact, "blueberries"))
	h := stream.New(4, eng.MaxSpan(), engineScanner(eng, eff))
	var out string
	h.Feed(chatDelta("content", "blueberries"))
	for _, f := range h.Flush() {
		out += string(f)
	}
	if strings.Contains(out, "\ufffd") || strings.Contains(out, "\\ufffd") {
		t.Errorf("damaged character in the marker: %s", out)
	}
}

// joinedContent is the content the released frames of a stream add up to.
func joinedContent(t *testing.T, frames [][]byte, field string) string {
	t.Helper()
	var out strings.Builder
	for _, f := range frames {
		_, data, ok := strings.Cut(string(f), "data: ")
		if !ok {
			continue
		}
		var v struct {
			Choices []struct{ Delta map[string]any }
		}
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			t.Fatalf("frame %q: %v", f, err)
		}
		for _, c := range v.Choices {
			s, _ := c.Delta[field].(string)
			out.WriteString(s)
		}
	}
	return out.String()
}

// How the provider splits a reply must not change what a check finds: the
// stream gives the verdict of the whole text, also when the text ends right
// after the match.
func TestStreamedVerdictIsTheVerdictOfTheWholeText(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		kind       store.SecgwCheckKind
	}{
		{"term inside a longer word", "I like blueberry pie", store.SecgwCheckTerms},
		{"term at the end", "the sky is blue", store.SecgwCheckTerms},
		{"term before a full stop", "the sky is blue.", store.SecgwCheckTerms},
		{"card number", "pay with 4111111111111111 now", store.SecgwCheckPII},
		{"card number at the end", "pay with 4111111111111111", store.SecgwCheckPII},
		{"longer number", "order 41111111111111112345 now", store.SecgwCheckPII},
	} {
		for _, mode := range []string{store.SecgwModeBlock, store.SecgwModeRedact, store.SecgwModeObserve} {
			eng, eff := engineWithCheck(t, tc.kind, mode, termList("l1", "Color", store.SecgwTermExact, "blue"))
			want := len(eng.ScanEgressText(eff, tc.text, 0))
			for size := 1; size <= len(tc.text); size++ {
				h := stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
				matches := 0
				var out [][]byte
				for at := 0; at < len(tc.text); at += size {
					res := h.Feed(chatDelta("content", tc.text[at:min(at+size, len(tc.text))]))
					matches, out = matches+len(res.Matches), append(out, res.Release...)
				}
				res := h.Finish()
				matches, out = matches+len(res.Matches), append(out, res.Release...)
				if matches != want {
					t.Errorf("%s, %s, %d bytes a token: %d found, %d in the whole text", tc.name, mode, size, matches, want)
				}
				got := joinedContent(t, out, "content")
				if changed := got != tc.text; mode != store.SecgwModeBlock && changed != (mode == store.SecgwModeRedact && want > 0) {
					t.Errorf("%s, %s, %d bytes a token: delivered %q", tc.name, mode, size, got)
				}
				if mode == store.SecgwModeBlock && want > 0 && got != "" {
					t.Errorf("%s, %d bytes a token: a stopped stream delivered %q", tc.name, size, got)
				}
			}
		}
	}
}

// A redaction in a request changes the matched value and not one other byte:
// key order, spacing, escapes and numbers stay as the caller wrote them.
func TestRedactionLeavesEveryOtherByteAlone(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeRedact, termList("l1", "Fruit", store.SecgwTermExact, "blueberry"))
	const format = `{ "z":1.0, "model" : "m",
 "messages":[{"role":"user","content":[{"type":"text","text":"a\nb"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"text":"c\u00e9\/","type":"text"}]},
 {"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\n \"a\": 1e2\n}"}},{"id":"c2","type":"function","function":{"name":"f","arguments":""}}]},
 {"role":"tool","tool_call_id":"c1","content":""},{"content":"%s","role":"user"}], "seed":12345678901234567890 }`
	dec, err := eng.Ingress(context.Background(), eff, Request{Body: []byte(strings.Replace(format, "%s", "my blueberry <plan>", 1))})
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(format, "%s", "my [REDACTED:Fruit] <plan>", 1); string(dec.Body) != want {
		t.Errorf("sent %s\nwant %s", dec.Body, want)
	}
}

// A message in a form the chat reader does not know is still read, by every
// check, the model-backed ones included.
func TestChatMessageInAnUnknownFormIsRead(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeBlock, termList("l1", "Fruit", store.SecgwTermExact, "blueberry"))
	for name, msg := range map[string]string{
		"arguments as an object":  `{"role":"assistant","content":"the blueberry plan","tool_calls":[{"id":"x","type":"function","function":{"name":"f","arguments":{"a":1}}}]}`,
		"term in the object":      `{"role":"assistant","content":"ok","tool_calls":[{"id":"x","type":"function","function":{"name":"f","arguments":{"a":"the blueberry plan"}}}]}`,
		"tool_calls as an object": `{"role":"user","content":"the blueberry plan","tool_calls":{}}`,
		"one odd part":            `{"role":"user","content":[{"type":"text","text":"the blueberry plan"},{"type":"x","text":5}]}`,
		"content as an object":    `{"role":"user","content":{"type":"text","text":"the blueberry plan"}}`,
	} {
		body := []byte(`{"messages":[{"role":"user","content":"hi"},` + msg + `]}`)
		dec, err := eng.Ingress(context.Background(), eff, Request{Body: body})
		if err != nil || dec.Action != store.SecgwActionBlocked {
			t.Errorf("%s: action %q, %v", name, dec.Action, err)
			continue
		}
		if v := dec.Violations[0]; v.MessageIndex != 1 {
			t.Errorf("%s: recorded for message %d, want 1", name, v.MessageIndex)
		}
		var judged string
		for _, m := range readRequest(body).judged() {
			judged += m.Text + "\n"
		}
		if !strings.Contains(judged, "blueberry") {
			t.Errorf("%s: the model-backed checks are not given the text: %q", name, judged)
		}
	}
}

// Two keys that differ only in case leave open which one the provider reads.
// A check that acts refuses such a request; one that observes records it. In
// a tool's own data both keys can be real.
func TestRepeatedKeyIsRefusedOnlyWhereTheAPIDefinesTheKeys(t *testing.T) {
	const plain = `{"role":"user","content":"hi"}`
	for name, tc := range map[string]struct {
		body    string
		refused bool
	}{
		"top level":           {`{"messages":[` + plain + `],"Messages":[` + plain + `]}`, true},
		"exact repeat":        {`{"messages":[` + plain + `],"messages":[` + plain + `]}`, true},
		"message":             {`{"messages":[{"role":"user","content":"hi","Content":"ho"}]}`, true},
		"content part":        {`{"messages":[{"role":"user","content":[{"type":"text","text":"hi","TEXT":"ho"}]}]}`, true},
		"Responses item":      {`{"input":[{"role":"user","content":"hi","CONTENT":"ho"}]}`, true},
		"tool arguments":      {`{"messages":[{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":{"id":"1","ID":"2"}}}]}]}`, false},
		"tool_use input":      {`{"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"f","input":{"id":"1","ID":"2"}}]}]}`, false},
		"tool schema":         {`{"messages":[` + plain + `],"tools":[{"type":"function","function":{"name":"f","parameters":{"properties":{"id":{},"ID":{}}}}}]}`, false},
		"metadata":            {`{"messages":[` + plain + `],"metadata":{"a":"1","A":"2"}}`, false},
		"no key twice at all": {`{"messages":[` + plain + `]}`, false},
	} {
		for _, mode := range []string{store.SecgwModeBlock, store.SecgwModeRedact, store.SecgwModeObserve} {
			eng, eff := engineWithCheck(t, store.SecgwCheckTerms, mode, termList("l1", "Fruit", store.SecgwTermExact, "blueberry"))
			dec, err := eng.Ingress(context.Background(), eff, Request{Body: []byte(tc.body)})
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if tc.refused {
				want = store.SecgwActionBlocked
				if mode == store.SecgwModeObserve {
					want = store.SecgwActionObserved
				}
			}
			if dec.Action != want {
				t.Errorf("%s, %s: action %q, want %q", name, mode, dec.Action, want)
			}
		}
	}
}

// Arguments stay JSON in a stream too, whatever the size of its pieces.
func TestStreamedRedactedToolArgumentsStayJSON(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckPII, store.SecgwModeRedact)
	for _, args := range []string{
		`{"card": 4111111111111111, "note": "ok"}`,
		`{"card":"4111111111111111","to":["bob@example.com",1]}`,
		`{"n":4111111111111111}`,
	} {
		for size := 1; size <= len(args); size++ {
			h := stream.New(64, eng.MaxSpan(), engineScanner(eng, eff))
			var frames [][]byte
			for at := 0; at < len(args); at += size {
				b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": args[at:min(at+size, len(args))]}}}}}}})
				frames = append(frames, h.Feed([]byte("data: "+string(b)+"\n\n")).Release...)
			}
			frames = append(frames, h.Finish().Release...)
			var got strings.Builder
			for _, f := range frames {
				var v struct {
					Choices []struct {
						Delta struct {
							ToolCalls []struct{ Function struct{ Arguments string } } `json:"tool_calls"`
						}
					}
				}
				if err := json.Unmarshal([]byte(strings.TrimPrefix(string(f), "data: ")), &v); err != nil {
					t.Fatal(err)
				}
				got.WriteString(v.Choices[0].Delta.ToolCalls[0].Function.Arguments)
			}
			if !json.Valid([]byte(got.String())) || strings.Contains(got.String(), "4111111111111111") || strings.Contains(got.String(), "bob@") {
				t.Errorf("%s in pieces of %d arrived as %s", args, size, got.String())
			}
		}
	}
}

// A reply with a part no text check can read says so.
func TestReplyPartThatCannotBeReadIsReported(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeBlock, termList("l1", "Fruit", store.SecgwTermExact, "blueberry"))
	sound := "ID3\x04\x00\x00" + strings.Repeat("\xff\xfb\x90", 50)
	for name, tc := range map[string]struct {
		body   string
		unread bool
	}{
		"text":              {`{"choices":[{"message":{"content":"all fine"}}]}`, false},
		"transcript":        {"all fine\n", false},
		"JSON lines":        {`{"a":"b"}` + "\n" + `{"a":"c"}` + "\n", false},
		"embedding numbers": {`{"data":[{"embedding":[0.1,0.2]}]}`, false},
		"encoded embedding": {`{"data":[{"embedding":"` + strings.Repeat("QUJD", 400) + `"}]}`, false},
		"picture":           {`{"data":[{"b64_json":"` + strings.Repeat("QUJD", 400) + `"}]}`, true},
		"sound":             {sound, true},
		"empty":             {"", false},
	} {
		if res := eng.Egress(eff, []byte(tc.body)); res.Unread != tc.unread || res.Action != "" {
			t.Errorf("%s: unread %v, action %q, want unread %v", name, res.Unread, res.Action, tc.unread)
		}
	}
}

// Redacting a reply that is not one JSON document rewrites it in place.
func TestTextAndJSONLinesRepliesAreRedacted(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeRedact, termList("l1", "Fruit", store.SecgwTermExact, "blueberry"))
	for in, want := range map[string]string{
		"1\n00:00 --> 00:02\nthe blueberry plan\n":          "1\n00:00 --> 00:02\nthe [REDACTED:Fruit] plan\n",
		"{\"a\": \"ok\"}\n{\"b\":\"blueberry\", \"c\":1}\n": "{\"a\": \"ok\"}\n{\"b\":\"[REDACTED:Fruit]\", \"c\":1}\n",
	} {
		if res := eng.Egress(eff, []byte(in)); string(res.Body) != want || res.Action != store.SecgwActionRedacted {
			t.Errorf("%q became %q (%s)", in, res.Body, res.Action)
		}
	}
}

// Two card numbers with only a space between them: the second one, while it
// arrives, must not hide the first.
func TestStreamedCardNumberBeforeAnotherNumber(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckPII, store.SecgwModeRedact)
	for _, tc := range []struct {
		text  string
		cards int
	}{
		{"pay 4111 1111 1111 1111 5555 5555 5555 4444 now", 2},
		{"pay 4111111111111111 5555555555554444 now", 2},
		{"pay 4111111111111111 12/27 now", 1},
		{"pay 4111-1111-1111-1111 12/2027", 1},
		{"id 4111111111111111 12 now", 0},
	} {
		for size := 1; size <= len(tc.text); size++ {
			for first := 1; first <= size; first++ {
				h := stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
				h.LooksBack = true
				matches, out := 0, [][]byte{}
				for at, end := 0, first; at < len(tc.text); at, end = end, end+size {
					res := h.Feed(chatDelta("content", tc.text[at:min(end, len(tc.text))]))
					matches, out = matches+len(res.Matches), append(out, res.Release...)
				}
				res := h.Finish()
				matches, out = matches+len(res.Matches), append(out, res.Release...)
				got := joinedContent(t, out, "content")
				if tc.cards > 0 && (matches != tc.cards || strings.Contains(got, "1111") || strings.Contains(got, "4444")) {
					t.Errorf("%q, pieces of %d after %d: %d found, delivered %q", tc.text, size, first, matches, got)
				}
			}
		}
	}
}

// Each check reads back only as far as its own longest match: the personal
// data check does not read thousands of bytes again for every word because
// the secrets check needs them.
func TestEachCheckLooksBackAsFarAsItNeeds(t *testing.T) {
	check := func(kind store.SecgwCheckKind) store.SecgwCheck {
		return store.SecgwCheck{Kind: kind, Enabled: true, Mode: store.SecgwModeObserve, Direction: store.SecgwDirectionBoth}
	}
	snap := snapWithTerms([]*store.SecgwTermList{termList("l1", "Fruit", store.SecgwTermExact, "blueberry")},
		[]*store.SecgwPolicy{{ID: "p", Name: "p", Enabled: true, Checks: []store.SecgwCheck{check(store.SecgwCheckSecrets), check(store.SecgwCheckPII), check(store.SecgwCheckTerms)}}},
		[]*store.SecgwBinding{{ID: "b", PolicyID: "p", ScopeType: store.SecgwScopeOrg}})
	eng, err := NewEngine(snap, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	eff := eng.Resolve(Subject{})
	const old = "ann@example.com has AKIA" + "QWERTYUIOPASDFGH and blueberry pie "
	seen := func(gap int) map[store.SecgwCheckKind]bool {
		text := old + strings.Repeat("word ", gap/5)
		out := map[store.SecgwCheckKind]bool{}
		for _, v := range eng.ScanEgressText(eff, text+"new", len(text)) {
			out[v.Kind] = true
		}
		return out
	}
	if got := seen(5); !got[store.SecgwCheckPII] || !got[store.SecgwCheckTerms] || !got[store.SecgwCheckSecrets] {
		t.Errorf("right behind them: %v", got)
	}
	if got := seen(2000); got[store.SecgwCheckPII] || got[store.SecgwCheckTerms] || !got[store.SecgwCheckSecrets] {
		t.Errorf("2,000 bytes on, read again by %v; only the secrets check needs to", got)
	}
}

// Two answers in one stream: one that has ended does not hold the other back,
// and one that has not ended yet still waits for its last words.
func TestAFinishedAnswerDoesNotHoldTheOtherBack(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckTerms, store.SecgwModeBlock, termList("l1", "Fruit", store.SecgwTermExact, "blueberry"))
	frame := func(i int, text, reason string) []byte {
		return []byte(`data: {"choices":[{"index":` + strconv.Itoa(i) + `,"delta":{"content":` + strconv.Quote(text) + `},"finish_reason":` + reason + `}]}` + "\n\n")
	}
	h := stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
	h.Feed(frame(0, "Short answer.", "null"))
	h.Feed(frame(0, "", `"stop"`))
	sent := 0
	for range 400 {
		sent += len(h.Feed(frame(1, "a long second answer goes on. ", "null")).Release)
	}
	if sent < 380 {
		t.Errorf("%d of 402 frames released while the second answer was written", sent)
	}
	// A provider that names a reason in every frame: nothing is let go early.
	h = stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
	for _, piece := range []string{"the blue", "berry", " plan"} {
		res := h.Feed(frame(0, piece, `"stop"`))
		if len(res.Release) > 0 {
			t.Fatalf("released before the word was complete: %s", res.Release)
		}
		if res.Cut {
			return
		}
	}
	t.Error("the term in two pieces was not found")
}

// Child Safety judges words, not the state a provider encodes for its own use.
func TestGateDoesNotJudgeEncodedState(t *testing.T) {
	state := strings.Repeat("CiQBcsjafGh1Zk9", 30)
	for name, frame := range map[string]string{
		"Gemini":            `{"candidates":[{"content":{"parts":[{"text":"Plants need light.","thoughtSignature":"` + state + `"}],"role":"model"},"index":0}]}`,
		"Gemini, by chat":   `{"choices":[{"index":0,"delta":{"content":"Plants need light.","extra_content":{"google":{"thought_signature":"` + state + `"}}}}]}`,
		"OpenRouter":        `{"choices":[{"index":0,"delta":{"content":"Plants need light.","reasoning_details":[{"type":"reasoning.encrypted","data":"` + state + `","index":0}]}}]}`,
		"OpenRouter, words": `{"choices":[{"index":0,"delta":{"content":"Plants need light.","reasoning_details":[{"type":"reasoning.text","text":"They grow.","index":0}]}}]}`,
	} {
		var judged []string
		g := stream.NewParagraphGate(func(_, _, chunk string) (bool, any) { judged = append(judged, chunk); return false, nil })
		sent := len(g.Feed([]byte("data: "+frame+"\n\n")).Release) + len(g.Flush().Release)
		all := strings.Join(judged, "|")
		if strings.Contains(all, "CiQB") || !strings.Contains(all, "Plants need light.") || strings.Contains(name, "words") != strings.Contains(all, "They grow.") || sent != 1 {
			t.Errorf("%s: judged %.80q, %d frames sent", name, all, sent)
		}
	}
	body := `{"choices":[{"index":0,"message":{"role":"assistant","content":"Plants need light.","reasoning_details":[{"type":"reasoning.encrypted","data":"` + state + `"}]}}]}`
	if text := FamilyReplyText([]byte(body)); text != "Plants need light." {
		t.Errorf("not streamed: judged %.80q", text)
	}
}
