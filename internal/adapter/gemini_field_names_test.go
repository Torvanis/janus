package adapter

import (
	"encoding/json"
	"reflect"
	"testing"
)

// Google takes snake_case and camelCase field names, and its own REST examples
// write system_instruction and inline_data
// (ai.google.dev/gemini-api/docs/generate-content/text-generation). For a
// model of another provider both must come to the same chat request.
func TestGeminiFieldNamesInEitherSpelling(t *testing.T) {
	const snake = `{
		"system_instruction": {"parts": [{"text": "Answer in French."}]},
		"contents": [
			{"role": "user", "parts": [{"text": "hi"}, {"inline_data": {"mime_type": "image/png", "data": "iVBORw0K"}}, {"file_data": {"mime_type": "image/png", "file_uri": "https://example.com/a.png"}}]},
			{"role": "model", "parts": [{"function_call": {"id": "c1", "name": "f", "args": {"file_uri": "<a>", "mime_type": 12345678901234567890}}}]},
			{"role": "user", "parts": [{"function_response": {"id": "c1", "name": "f", "response": {"inline_data": "x"}}}]}
		],
		"tools": [{"function_declarations": [{"name": "f", "parameters_json_schema": {"type": "object", "properties": {"file_uri": {"type": "string"}}}}]}],
		"tool_config": {"function_calling_config": {"mode": "ANY", "allowed_function_names": ["f"]}},
		"generation_config": {"max_output_tokens": 50, "top_p": 0.5, "stop_sequences": ["END"], "presence_penalty": 0.1, "frequency_penalty": 0.2,
			"response_mime_type": "application/json", "response_schema": {"type": "OBJECT", "properties": {"max_output_tokens": {"type": "STRING"}}}}
	}`
	const camel = `{
		"systemInstruction": {"parts": [{"text": "Answer in French."}]},
		"contents": [
			{"role": "user", "parts": [{"text": "hi"}, {"inlineData": {"mimeType": "image/png", "data": "iVBORw0K"}}, {"fileData": {"mimeType": "image/png", "fileUri": "https://example.com/a.png"}}]},
			{"role": "model", "parts": [{"functionCall": {"id": "c1", "name": "f", "args": {"file_uri":"<a>","mime_type":12345678901234567890}}}]},
			{"role": "user", "parts": [{"functionResponse": {"id": "c1", "name": "f", "response": {"inline_data":"x"}}}]}
		],
		"tools": [{"functionDeclarations": [{"name": "f", "parametersJsonSchema": {"type": "object", "properties": {"file_uri": {"type": "string"}}}}]}],
		"toolConfig": {"functionCallingConfig": {"mode": "ANY", "allowedFunctionNames": ["f"]}},
		"generationConfig": {"maxOutputTokens": 50, "topP": 0.5, "stopSequences": ["END"], "presencePenalty": 0.1, "frequencyPenalty": 0.2,
			"responseMimeType": "application/json", "responseSchema": {"type": "OBJECT", "properties": {"max_output_tokens": {"type": "STRING"}}}}
	}`
	chat := func(body string) map[string]any {
		t.Helper()
		out, err := GeminiToChat([]byte(body), "m", false, "openai_compatible")
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	want := chat(camel)
	for _, k := range []string{"messages", "tools", "tool_choice", "max_completion_tokens", "top_p", "stop", "presence_penalty", "frequency_penalty", "response_format"} {
		if want[k] == nil {
			t.Fatalf("the test request does not use %s", k)
		}
	}
	for name, body := range map[string]string{"snake_case": snake, "wrapped for countTokens": `{"generate_content_request":` + snake + `}`} {
		if got := chat(body); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %v\nwant %v", name, got, want)
		}
	}
}
