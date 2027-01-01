package adapter

import (
	"errors"
	"strings"
	"testing"
)

// What Converse has a field for reaches Bedrock.
func TestBedrockChatKeepsTextAndSettings(t *testing.T) {
	out, err := chatToConverse([]byte(`{"model":"m","max_tokens":5,"max_completion_tokens":77,"temperature":0.2,"top_p":0.5,"stop":"END","tools":[],"tool_choice":"none","n":1,
	"response_format":{"type":"text"},"messages":[
	{"role":"system","content":"a"},{"role":"developer","content":"b"},
	{"role":"user","content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]},
	{"role":"assistant","content":null},{"role":"user","content":"go"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"inferenceConfig":{"maxTokens":77,"stopSequences":["END"],"temperature":0.2,"topP":0.5},` +
		`"messages":[{"content":[{"text":"one"},{"text":"two"}],"role":"user"},{"content":[{"text":"go"}],"role":"user"}],` +
		`"system":[{"text":"a"},{"text":"b"}]}`
	if string(out) != want {
		t.Errorf("sent %s\nwant %s", out, want)
	}
}

// What the translation cannot carry is refused by name, not dropped.
func TestBedrockChatRefusesWhatItCannotCarry(t *testing.T) {
	const user = `"messages":[{"role":"user","content":"x"}]`
	for body, param := range map[string]string{
		`{` + user + `,"tools":[{"type":"function","function":{"name":"f"}}]}`: "tools",
		`{` + user + `,"functions":[{"name":"f"}]}`:                            "functions",
		`{` + user + `,"response_format":{"type":"json_object"}}`:              "response_format",
		`{` + user + `,"n":2}`: "n",
		`{"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]}`: "messages",
		`{"messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"f"}}]}]}`:                                                              "messages",
		`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`:        "messages",
		`{"messages":[{"role":"tool","tool_call_id":"c","content":"sunny"}]}`:                                                                            "messages",
	} {
		out, err := chatToConverse([]byte(body))
		var bad *RequestError
		if !errors.As(err, &bad) || bad.Param != param || !strings.Contains(bad.Message, "Bedrock") {
			t.Errorf("%s: sent %s, error %v; want a refusal of %q", body, out, err, param)
		}
	}
}
