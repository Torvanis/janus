package adapter

import (
	"reflect"
	"strings"
	"testing"
)

// Response shapes in these tests are the vendors' documented examples
// (OpenAI API reference: chat object with audio, chat chunk with
// service_tier, Responses response.completed with web_search_call, Images
// gpt-image-1 usage, gpt-4o-transcribe usage; Gemini API
// GenerateContentResponse.usageMetadata; Anthropic Messages usage with
// service_tier / speed / inference_geo; Bedrock ConverseResponse
// serviceTier; Perplexity usage.num_search_queries), trimmed to the fields
// billing reads.

func feedAll(c StreamCollector, frames ...string) Usage {
	for _, f := range frames {
		c.Feed([]byte(f))
	}
	return c.Usage()
}

func wantModalities(t *testing.T, got Usage, want map[string]ModalityTokens) {
	t.Helper()
	if !reflect.DeepEqual(got.Modalities, want) {
		t.Fatalf("modalities = %+v, want %+v", got.Modalities, want)
	}
}

func wantConditions(t *testing.T, got Usage, want map[string]string) {
	t.Helper()
	if !reflect.DeepEqual(got.BillingConditions, want) {
		t.Fatalf("billing conditions = %v, want %v", got.BillingConditions, want)
	}
}

const openAIAudioChat = `{"id":"chatcmpl-AbC","object":"chat.completion","created":1741570283,"model":"gpt-4o-audio-preview-2025-06-03",
"choices":[{"index":0,"message":{"role":"assistant","content":null,"audio":{"id":"audio_abc","data":"UklGRg==","expires_at":1741573883,"transcript":"Yes, golden retrievers are known to be friendly."}},"finish_reason":"stop"}],
"usage":{"prompt_tokens":1253,"completion_tokens":96,"total_tokens":1349,
"prompt_tokens_details":{"cached_tokens":0,"audio_tokens":1200,"text_tokens":53,"image_tokens":0},
"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":80,"text_tokens":16,"accepted_prediction_tokens":0,"rejected_prediction_tokens":0}},
"service_tier":"default","system_fingerprint":"fp_1"}`

func TestOpenAIChatAudioDetails(t *testing.T) {
	u, ok := (&OpenAICompatible{name: "openai_compatible"}).ExtractUsage([]byte(openAIAudioChat))
	if !ok || u.TokensIn != 1253 || u.TokensOut != 96 {
		t.Fatalf("usage = %+v ok=%v", u, ok)
	}
	wantModalities(t, u, map[string]ModalityTokens{"audio": {In: 1200, Out: 80}})
	// "default" is the ordinary tier: no condition.
	wantConditions(t, u, nil)
}

func TestOpenAIChatStreamFlexTierAndAudio(t *testing.T) {
	c := (&OpenAICompatible{name: "openai_compatible"}).NewStreamCollector()
	u := feedAll(c,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-5-mini","service_tier":"flex","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}],"usage":null}`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-5-mini","service_tier":"flex","choices":[{"index":0,"delta":{"content":"Hi"},"finish_reason":"stop"}],"usage":null}`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-5-mini","service_tier":"flex","choices":[],"usage":{"prompt_tokens":40,"completion_tokens":120,"total_tokens":160,"prompt_tokens_details":{"cached_tokens":0,"audio_tokens":12},"completion_tokens_details":{"reasoning_tokens":100,"audio_tokens":0}}}`,
		`data: [DONE]`,
	)
	if u.TokensIn != 40 || u.TokensOut != 120 {
		t.Fatalf("usage = %+v (reasoning is inside completion_tokens for OpenAI)", u)
	}
	wantModalities(t, u, map[string]ModalityTokens{"audio": {In: 12}})
	wantConditions(t, u, map[string]string{"tier": "flex"})
}

func TestOpenAIServiceTierNormalized(t *testing.T) {
	for tier, want := range map[string]map[string]string{
		"default":    nil,
		"auto":       nil,
		"on_demand":  nil, // Groq's ordinary tier
		"standard":   nil,
		"Priority":   {"tier": "priority"},
		"scale":      {"tier": "scale"},
		"flex":       {"tier": "flex"},
		"no spaces!": nil,
	} {
		body := `{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7},"service_tier":"` + tier + `"}`
		u, ok := parseOpenAIUsage([]byte(body))
		if !ok {
			t.Fatalf("%s: no usage", tier)
		}
		wantConditions(t, u, want)
	}
	// A service_tier of an unexpected type never costs the request its usage.
	u, ok := parseOpenAIUsage([]byte(`{"usage":{"prompt_tokens":3,"completion_tokens":4},"service_tier":7,"output":"text"}`))
	if !ok || u.TokensIn != 3 || u.BillingConditions != nil {
		t.Fatalf("odd fields broke the parse: %+v ok=%v", u, ok)
	}
}

const responsesCompleted = `{"type":"response.completed","sequence_number":20,"response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-5","service_tier":"priority",
"output":[{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"weather paris"}},
{"type":"web_search_call","id":"ws_2","status":"completed","action":{"type":"search","query":"weather lyon"}},
{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Sunny.","annotations":[]}]}],
"usage":{"input_tokens":1500,"input_tokens_details":{"cached_tokens":1024},"output_tokens":300,"output_tokens_details":{"reasoning_tokens":200},"total_tokens":1800}}}`

func TestOpenAIResponsesPassthroughTierAndSearches(t *testing.T) {
	c := (&OpenAICompatible{name: "openai_compatible"}).NewStreamCollector()
	u := feedAll(c,
		`event: response.created`,
		`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","status":"in_progress","service_tier":"auto","output":[],"usage":null}}`,
		`event: response.completed`,
		`data: `+strings.ReplaceAll(responsesCompleted, "\n", ""),
	)
	if u.TokensIn != 1500 || u.TokensOut != 300 || u.TokensCached != 1024 {
		t.Fatalf("usage = %+v", u)
	}
	wantConditions(t, u, map[string]string{"tier": "priority"})
	if got := u.ToolCalls[ToolWebSearch]; got != 2 {
		t.Fatalf("web searches = %d, want 2", got)
	}
	wantModalities(t, u, nil)

	// The same response, buffered.
	body := `{"id":"resp_1","object":"response","status":"completed","service_tier":"priority","output":[{"type":"web_search_call","id":"ws_1","status":"completed"}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`
	u, ok := parseOpenAIUsage([]byte(body))
	if !ok || u.ToolCalls[ToolWebSearch] != 1 {
		t.Fatalf("buffered = %+v ok=%v", u, ok)
	}
	wantConditions(t, u, map[string]string{"tier": "priority"})
}

func TestCodexResponsesTierSearchesAndImageInput(t *testing.T) {
	a := ResponsesFallback()
	body := `{"id":"resp_2","object":"response","status":"completed","service_tier":"flex",
"output":[{"type":"web_search_call","id":"ws_1","status":"completed"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],
"usage":{"input_tokens":900,"input_tokens_details":{"cached_tokens":0,"image_tokens":765},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":920}}`
	u, ok := a.ExtractUsage([]byte(body))
	if !ok || u.TokensIn != 900 {
		t.Fatalf("usage = %+v ok=%v", u, ok)
	}
	wantModalities(t, u, map[string]ModalityTokens{"image": {In: 765}})
	wantConditions(t, u, map[string]string{"tier": "flex"})
	if u.ToolCalls[ToolWebSearch] != 1 {
		t.Fatalf("searches = %v", u.ToolCalls)
	}

	c := a.NewStreamCollector()
	u = feedAll(c, `event: response.completed`, `data: `+strings.ReplaceAll(responsesCompleted, "\n", ""))
	wantConditions(t, u, map[string]string{"tier": "priority"})
	if u.ToolCalls[ToolWebSearch] != 2 || u.TokensCached != 1024 {
		t.Fatalf("stream = %+v", u)
	}
}

func TestOpenAIImagesAndTranscriptionDetails(t *testing.T) {
	// gpt-image-1 /v1/images/edits: an input image billed as image tokens.
	img := `{"created":1713833628,"data":[{"b64_json":"iVBORw0KGgo="}],"usage":{"total_tokens":4410,"input_tokens":250,"output_tokens":4160,"input_tokens_details":{"text_tokens":56,"image_tokens":194}}}`
	u, ok := parseOpenAIUsage([]byte(img))
	if !ok {
		t.Fatal("no usage")
	}
	wantModalities(t, u, map[string]ModalityTokens{"image": {In: 194}})

	// gpt-image-1.5 reports its output split too.
	img15 := `{"created":1,"data":[{"b64_json":"x"}],"usage":{"total_tokens":1300,"input_tokens":40,"output_tokens":1260,"input_tokens_details":{"text_tokens":40,"image_tokens":0},"output_tokens_details":{"text_tokens":0,"image_tokens":1260}}}`
	u, _ = parseOpenAIUsage([]byte(img15))
	wantModalities(t, u, map[string]ModalityTokens{"image": {Out: 1260}})

	// gpt-4o-transcribe: input_token_details (singular).
	stt := `{"text":"Imagine the wildest idea that you've ever had.","usage":{"type":"tokens","input_tokens":14,"input_token_details":{"text_tokens":0,"audio_tokens":14},"output_tokens":45,"total_tokens":59}}`
	u, ok = parseOpenAIUsage([]byte(stt))
	if !ok || u.TokensIn != 14 {
		t.Fatalf("stt usage = %+v", u)
	}
	wantModalities(t, u, map[string]ModalityTokens{"audio": {In: 14}})

	// Whisper's duration usage is seconds, never sliced.
	whisper := `{"text":"hi","usage":{"type":"duration","seconds":4}}`
	u, _ = parseOpenAIUsage([]byte(whisper))
	if !u.DurationBilled || u.Modalities != nil {
		t.Fatalf("whisper = %+v", u)
	}
}

func TestOpenAICachedAudioDetails(t *testing.T) {
	// Realtime-style cached_tokens_details: cached audio is a part of the
	// cached tokens and of the audio input.
	body := `{"usage":{"input_tokens":2000,"output_tokens":300,"input_token_details":{"cached_tokens":1200,"text_tokens":400,"audio_tokens":1600,"cached_tokens_details":{"text_tokens":200,"audio_tokens":1000}},"output_token_details":{"text_tokens":60,"audio_tokens":240}}}`
	u, ok := parseOpenAIUsage([]byte(body))
	if !ok || u.TokensCached != 1200 {
		t.Fatalf("usage = %+v", u)
	}
	wantModalities(t, u, map[string]ModalityTokens{"audio": {In: 1600, Out: 240, Cached: 1000}})
}

func TestPerplexitySearchCount(t *testing.T) {
	body := `{"id":"p1","model":"sonar-pro","usage":{"prompt_tokens":9,"completion_tokens":250,"total_tokens":259,"search_context_size":"low","num_search_queries":3,"cost":{"input_tokens_cost":0.00003,"output_tokens_cost":0.00375,"request_cost":0.006,"total_cost":0.00978}},"choices":[{"finish_reason":"stop"}]}`
	u, ok := parseOpenAIUsage([]byte(body))
	if !ok || !u.CostReported {
		t.Fatalf("usage = %+v", u)
	}
	if u.ToolCalls[ToolWebSearch] != 3 {
		t.Fatalf("searches = %v", u.ToolCalls)
	}
}

const geminiAudioNative = `{"candidates":[{"content":{"parts":[{"text":"Forty-seven."}],"role":"model"},"finishReason":"STOP","index":0}],
"usageMetadata":{"promptTokenCount":168,"candidatesTokenCount":4,"totalTokenCount":192,"thoughtsTokenCount":20,"cachedContentTokenCount":100,
"promptTokensDetails":[{"modality":"TEXT","tokenCount":8},{"modality":"AUDIO","tokenCount":160}],
"cacheTokensDetails":[{"modality":"AUDIO","tokenCount":100}],
"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":4}]},
"modelVersion":"gemini-2.5-flash","responseId":"r1"}`

func TestGeminiNativeModalityDetails(t *testing.T) {
	g, err := Get("gemini")
	if err != nil {
		t.Fatal(err)
	}
	u, ok := g.ExtractUsage([]byte(geminiAudioNative))
	if !ok || u.TokensIn != 168 || u.TokensOut != 24 || u.TokensCached != 100 {
		t.Fatalf("usage = %+v ok=%v", u, ok)
	}
	wantModalities(t, u, map[string]ModalityTokens{"audio": {In: 160, Cached: 100}})

	// An image model's output is image tokens.
	image := `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"iVBO"}}],"role":"model"},"finishReason":"STOP"}],
"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":1290,"totalTokenCount":1302,
"promptTokensDetails":[{"modality":"TEXT","tokenCount":12}],"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1290}]}}`
	u, _ = g.ExtractUsage([]byte(image))
	wantModalities(t, u, map[string]ModalityTokens{"image": {Out: 1290}})
}

func TestGeminiNativeStreamModalityDetails(t *testing.T) {
	g, _ := Get("gemini")
	c := g.NewStreamCollector()
	u := feedAll(c,
		`data: {"candidates":[{"content":{"parts":[{"text":"Forty"}],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":168,"candidatesTokenCount":1,"totalTokenCount":169,"promptTokensDetails":[{"modality":"TEXT","tokenCount":8},{"modality":"AUDIO","tokenCount":160}]},"modelVersion":"gemini-2.5-flash"}`,
		`data: {"candidates":[{"content":{"parts":[{"text":"-seven."}],"role":"model"},"finishReason":"STOP","index":0,"groundingMetadata":{"webSearchQueries":["forty seven"]}}],"usageMetadata":{"promptTokenCount":168,"candidatesTokenCount":4,"totalTokenCount":172,"promptTokensDetails":[{"modality":"TEXT","tokenCount":8},{"modality":"AUDIO","tokenCount":160}],"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":4}]},"modelVersion":"gemini-2.5-flash"}`,
	)
	if u.TokensIn != 168 || u.TokensOut != 4 {
		t.Fatalf("usage = %+v", u)
	}
	wantModalities(t, u, map[string]ModalityTokens{"audio": {In: 160}})
	if u.ToolCalls[ToolWebSearch] != 1 || u.ToolFeeNano == 0 {
		t.Fatalf("grounding = %v fee %d", u.ToolCalls, u.ToolFeeNano)
	}
}

func TestVertexNativeModalityDetails(t *testing.T) {
	u, ok := (&Vertex{}).ExtractUsage([]byte(`{"usageMetadata":{"promptTokenCount":300,"candidatesTokenCount":10,"promptTokensDetails":[{"modality":"TEXT","tokenCount":42},{"modality":"VIDEO","tokenCount":258}]}}`))
	if !ok {
		t.Fatal("no usage")
	}
	wantModalities(t, u, map[string]ModalityTokens{"video": {In: 258}})
}

func TestAnthropicTierSpeedAndGeo(t *testing.T) {
	a := &Anthropic{}
	fast := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"Hi"}],"stop_reason":"end_turn",
"usage":{"input_tokens":25,"output_tokens":150,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"service_tier":"standard","speed":"fast","inference_geo":"us"}}`
	u, ok := a.ExtractUsage([]byte(fast))
	if !ok || u.TokensIn != 25 {
		t.Fatalf("usage = %+v", u)
	}
	wantConditions(t, u, map[string]string{"tier": "fast", "geo": "us"})

	plain := `{"type":"message","stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":6,"service_tier":"standard","speed":"standard","inference_geo":"global"}}`
	u, _ = a.ExtractUsage([]byte(plain))
	wantConditions(t, u, nil)

	priority := `{"type":"message","stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":6,"service_tier":"priority"}}`
	u, _ = a.ExtractUsage([]byte(priority))
	wantConditions(t, u, map[string]string{"tier": "priority"})

	// Streamed: message_start carries the tier and location.
	c := a.NewStreamCollector()
	u = feedAll(c,
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5-5","stop_reason":null,"usage":{"input_tokens":25,"output_tokens":1,"service_tier":"priority","inference_geo":"us"}}}`,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}`,
	)
	if u.TokensIn != 25 || u.TokensOut != 15 {
		t.Fatalf("stream usage = %+v", u)
	}
	wantConditions(t, u, map[string]string{"tier": "priority", "geo": "us"})
}

func TestBedrockServiceTier(t *testing.T) {
	body := `{"output":{"message":{"role":"assistant","content":[{"text":"Hi"}]}},"stopReason":"end_turn","usage":{"inputTokens":30,"outputTokens":4,"totalTokens":34},"metrics":{"latencyMs":300},"serviceTier":{"type":"flex"}}`
	u, ok := (&Bedrock{}).ExtractUsage([]byte(body))
	if !ok {
		t.Fatal("no usage")
	}
	wantConditions(t, u, map[string]string{"tier": "flex"})
	u, _ = (&Bedrock{}).ExtractUsage([]byte(`{"stopReason":"end_turn","usage":{"inputTokens":3,"outputTokens":4},"serviceTier":{"type":"default"}}`))
	wantConditions(t, u, nil)
}
