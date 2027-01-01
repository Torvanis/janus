package secgw

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/secgw/stream"
	"github.com/torvanis/janus/internal/store"
)

// A labeled provider number is found wherever text is read, also when the
// label is a key of the document or comes later in a stream or in speech; a
// time in seconds is not.
func TestProviderNumberNeedsItsLabelEverywhere(t *testing.T) {
	eng, eff := engineWithCheck(t, store.SecgwCheckPII, store.SecgwModeRedact)
	const npi = "1234567893"
	request := func(body string) bool {
		d, err := eng.Ingress(context.Background(), eff, Request{Body: []byte(body)})
		if err != nil {
			t.Fatal(err)
		}
		return d.Action != "" && !strings.Contains(string(d.Body), npi)
	}
	reply := func(body string) bool {
		res := eng.Egress(eff, []byte(body))
		return res.Action != "" && !strings.Contains(string(res.Body), npi)
	}
	for _, tc := range []struct {
		name string
		find func(string) bool
		body string
		want bool
	}{
		{"request", request, `{"messages":[{"role":"user","content":"my NPI is 1234567893"}]}`, true},
		{"request, no label", request, `{"messages":[{"role":"user","content":"my order is 1234567893"}]}`, false},
		{"request, labeled in another message", request, `{"messages":[{"role":"user","content":"what is an NPI?"},{"role":"user","content":"order 1234567893"}]}`, false},
		{"tool result with a column heading", request, `{"messages":[{"role":"tool","tool_call_id":"c","content":"name,npi\nAnn,1234567893"}]}`, true},
		{"tool result, a time", request, `{"messages":[{"role":"tool","tool_call_id":"c","content":"{\"created\":1234567893}"}]}`, false},
		{"reply", reply, `{"choices":[{"index":0,"message":{"role":"assistant","content":"1234567893 is the provider"}}]}`, true},
		{"arguments as text", reply, `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"npi\":1234567893}"}}]}}]}`, true},
		{"arguments as text, a time", reply, `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"since\":1234567893}"}}]}}]}`, false},
		{"arguments as JSON", reply, `{"content":[{"type":"tool_use","id":"t","name":"f","input":{"npi":1234567893}}]}`, true},
		{"arguments as JSON, in a list", reply, `{"content":[{"type":"tool_use","id":"t","name":"f","input":{"npis":["1234567893"]}}]}`, true},
		{"arguments as JSON, the label in another field", reply, `{"content":[{"type":"tool_use","id":"t","name":"f","input":{"id":1234567893,"kind":"NPI"}}]}`, true},
		{"arguments as JSON, the label in another object", reply, `{"content":[{"type":"tool_use","id":"t","name":"f","input":[{"kind":"NPI"},{"id":1234567893}]}]}`, false},
		{"arguments as JSON, a time", reply, `{"content":[{"type":"tool_use","id":"t","name":"f","input":{"since":1234567893}}]}`, false},
	} {
		if got := tc.find(tc.body); got != tc.want {
			t.Errorf("%s: removed %v, want %v", tc.name, got, tc.want)
		}
	}
	for text, want := range map[string]int{
		"the NPI of Ann is 1234567893, she said":              1,
		"she wrote 1234567893 and that is her NPI, I believe": 1,
		"she wrote 1234567893":                                0,
		"it began at 1234567893 and went on for a long time":  0,
	} {
		for size := 1; size <= len(text); size++ {
			h := stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
			h.LooksBack = true
			found, heard := 0, 0
			var out [][]byte
			for at := 0; at < len(text); at += size {
				res := h.Feed(chatDelta("content", text[at:min(at+size, len(text))]))
				found, out = found+len(res.Matches), append(out, res.Release...)
				for _, v := range eng.ScanTextFrom(eff, store.SecgwDirectionEgress, text[:min(at+size, len(text))], at) {
					if v.End() > at {
						heard++
					}
				}
			}
			res := h.Finish()
			found, out = found+len(res.Matches), append(out, res.Release...)
			if found != want || strings.Contains(joinedContent(t, out, "content"), npi) != (want == 0) {
				t.Fatalf("%q streamed %d bytes at a time: found %d, want %d; delivered %q", text, size, found, want, joinedContent(t, out, "content"))
			}
			if heard != want {
				t.Fatalf("%q spoken %d bytes at a time: found %d, want %d", text, size, heard, want)
			}
		}
	}
	// Speech with a number whose label may follow is held back.
	_, blocks := engineWithCheck(t, store.SecgwCheckPII, store.SecgwModeBlock)
	if n := eng.Unfinished(blocks, store.SecgwDirectionEgress, "she wrote 1234567893 and that "); n < len("1234567893 and that ") {
		t.Errorf("only %d bytes are held", n)
	}
	// Tool input streamed as one JSON value.
	frame := func(key string) []byte {
		return []byte(fmt.Sprintf(`data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{%q:1234567893}}}],"role":"model"},"index":0}]}`+"\n\n", key))
	}
	for key, want := range map[string]bool{"npi": true, "since": false} {
		h := stream.New(store.SecgwDefaultHoldBytes, eng.MaxSpan(), engineScanner(eng, eff))
		h.LooksBack = true
		h.ScanValue = func(value, before, after string) (out []stream.Match) {
			for _, v := range eng.ScanEgressValue(eff, value, before, after) {
				out = append(out, stream.Match{Offset: v.Offset, Length: v.Length, Replacement: v.Replacement, Tag: v})
			}
			return out
		}
		out := ""
		for _, res := range []stream.Result{h.Feed(frame(key)), h.Finish()} {
			for _, b := range res.Release {
				out += string(b)
			}
		}
		if removed := !strings.Contains(out, npi); removed != want {
			t.Errorf("streamed %s: removed %v, want %v: %s", key, removed, want, out)
		}
	}
}
