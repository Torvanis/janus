package adapter

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const searchThenJSON = `{"model":"claude-opus-5-6","stream":%t,"tools":[{"type":"web_search"}],"response_format":{"type":"json_schema","json_schema":{"name":"a","schema":%s}},"messages":[{"role":"user","content":"hi"}]}`

const citySchema = `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}`

func claudeStream(t *testing.T, req *Request, events ...string) chatReply {
	t.Helper()
	st := (&Anthropic{}).NewStreamTransformer(req, nil)
	var sse strings.Builder
	for _, e := range append(events, `{"type":"message_stop"}`) {
		out, err := st.TransformStreamLine([]byte("data: " + e + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		sse.Write(out)
	}
	if !strings.HasSuffix(sse.String(), "data: [DONE]\n\n") {
		t.Errorf("the stream is not closed: %s", sse.String())
	}
	return streamedChat(t, sse.String())
}

// With web search Claude writes text around the search; its JSON is the last
// text block. The caller parses content, so nothing else may be in it.
func TestEnforcedJSONAfterASearchIsTheWholeContent(t *testing.T) {
	const before, answer = "I'll look that up.", `{"city":"Oslo"}`
	req := &Request{Path: "/v1/chat/completions", Body: []byte(fmt.Sprintf(searchThenJSON, false, citySchema))}
	body, err := (&Anthropic{}).TransformResponse(req, []byte(`{"id":"m","type":"message","model":"claude-opus-5-6","content":[{"type":"text","text":"`+before+`"},`+
		`{"type":"server_tool_use","id":"s","name":"web_search","input":{"query":"q"}},{"type":"web_search_tool_result","tool_use_id":"s","content":[]},`+
		`{"type":"text","text":"{\"city\":\"Oslo\"}"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	events := []string{
		`{"type":"message_start","message":{"id":"m","model":"claude-opus-5-6","usage":{"input_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"I'll look "}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"that up."}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"server_tool_use","id":"s","name":"web_search"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"web_search_tool_result","tool_use_id":"s","content":[]}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"content_block_start","index":3,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"{\"city\":"}}`,
		`{"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"\"Oslo\"}"}}`,
		`{"type":"content_block_stop","index":3}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
	}
	streamed := *req
	streamed.Body, streamed.Streaming = []byte(fmt.Sprintf(searchThenJSON, true, citySchema)), true
	for how, r := range map[string]chatReply{"whole": wholeChat(t, body), "streamed": claudeStream(t, &streamed, events...)} {
		m := r.Choices[0]
		if m.Message.Content != answer || m.FinishReason != "stop" {
			t.Errorf("%s: content %q, finish_reason %q", how, m.Message.Content, m.FinishReason)
		}
		if m.Message.ReasoningContent != before {
			t.Errorf("%s: what Claude wrote before is not passed on: %q", how, m.Message.ReasoningContent)
		}
	}
	// A schema Claude does not enforce, and plain answers, stay as written.
	for _, plain := range []string{
		fmt.Sprintf(searchThenJSON, true, `{"type":"object"}`),
		`{"model":"claude-opus-5-6","stream":true,"tools":[{"type":"web_search"}],"messages":[{"role":"user","content":"hi"}]}`,
	} {
		streamed.Body = []byte(plain)
		if got := claudeStream(t, &streamed, events...).Choices[0].Message.Content; got != before+answer {
			t.Errorf("content %q for %s", got, plain)
		}
	}
}

func strictTool(name, schema string) string {
	return `{"type":"function","function":{"name":"` + name + `","strict":true,"parameters":` + schema + `}}`
}

// strict on a function tool reaches Claude, which has the same switch, unless
// Claude would refuse the request for it.
func TestStrictToolReachesClaude(t *testing.T) {
	strict := func(model, more string, tools ...string) (out []bool) {
		t.Helper()
		sent, err := chatToMessages([]byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"tools":[` + strings.Join(tools, ",") + `]` + more + `}`))
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Tools []struct {
				Strict bool `json:"strict"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(sent, &body); err != nil {
			t.Fatal(err)
		}
		for _, tool := range body.Tools {
			out = append(out, tool.Strict)
		}
		return out
	}
	var props []string
	for i := 0; i < 20; i++ {
		props = append(props, fmt.Sprintf(`"p%d":{"type":"string"}`, i))
	}
	optional := `{"type":"object","additionalProperties":false,"properties":{` + strings.Join(props, ",") + `}}`
	many := make([]string, 22)
	for i := range many {
		many[i] = strictTool(fmt.Sprintf("f%d", i), citySchema)
	}
	notAsked := `{"type":"function","function":{"name":"g","parameters":` + citySchema + `}}`

	if got := strict("claude-opus-5-6", "", strictTool("f", citySchema), notAsked, `{"type":"web_search"}`); fmt.Sprint(got) != "[true false false]" {
		t.Errorf("strict sent as %v", got)
	}
	if got := strict("claude-opus-5-6", "", strictTool("f", `{"type":"object"}`)); got[0] {
		t.Error("a schema Claude refuses was sent as strict")
	}
	if got := strict("claude-3-5-haiku-20241022", "", strictTool("f", citySchema)); got[0] {
		t.Error("strict was sent to a model without it")
	}
	// The limits hold for the whole request, the answer's schema included.
	if got := strict("claude-opus-5-6", "", strictTool("a", optional), strictTool("b", optional), strictTool("c", citySchema)); fmt.Sprint(got) != "[true false true]" {
		t.Errorf("with 40 optional parameters: %v", got)
	}
	if got := strict("claude-opus-5-6", `,"response_format":{"type":"json_schema","json_schema":{"name":"a","schema":`+optional+`}}`, strictTool("a", optional)); got[0] {
		t.Error("the answer's schema was not counted")
	}
	if got := strict("claude-opus-5-6", "", many...); !got[19] || got[20] {
		t.Errorf("more than 20 strict tools: %v", got)
	}
}
