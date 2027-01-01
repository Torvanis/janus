package adapter

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
)

func TestRegistryHasEveryShippedAdapter(t *testing.T) {
	for _, want := range []string{"anthropic", "bedrock", "llama_cpp", "ollama", "openai_compatible", "vertex", "vlm"} {
		a, err := Get(want)
		if err != nil {
			t.Fatalf("adapter %q not registered: %v", want, err)
		}
		if a.Type() != want {
			t.Fatalf("adapter %q reports type %q", want, a.Type())
		}
	}
	if _, err := Get("nope"); err == nil {
		t.Fatal("unknown adapter types must be rejected")
	}
}

func TestJoinURL(t *testing.T) {
	cases := []struct{ base, path, want string }{
		{"http://host:8000", "/v1/chat/completions", "http://host:8000/v1/chat/completions"},
		{"http://host:8000/", "/v1/models", "http://host:8000/v1/models"},
		// A base URL that already carries /v1 must not double it.
		{"http://host:8000/v1", "/v1/chat/completions", "http://host:8000/v1/chat/completions"},
		{"http://host", "v1/models", "http://host/v1/models"},
		// Base URLs that carry their own version path are the API root.
		{"https://generativelanguage.googleapis.com/v1beta/openai", "/v1/chat/completions", "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions"},
		{"https://generativelanguage.googleapis.com/v1beta/openai/", "/v1/models", "https://generativelanguage.googleapis.com/v1beta/openai/models"},
		{"https://api.groq.com/openai/v1", "/v1/chat/completions", "https://api.groq.com/openai/v1/chat/completions"},
		{"https://api.fireworks.ai/inference/v1", "/v1/models", "https://api.fireworks.ai/inference/v1/models"},
		// No version in the base: /v1 is appended as before.
		{"https://openrouter.ai/api", "/v1/models", "https://openrouter.ai/api/v1/models"},
		{"https://api.openai.com", "/v1/embeddings", "https://api.openai.com/v1/embeddings"},
		// A host or path merely containing "v1" letters is not a version.
		{"https://v1.example.com/proxy", "/v1/models", "https://v1.example.com/proxy/v1/models"},
		{"https://example.com/dev1", "/v1/models", "https://example.com/dev1/v1/models"},
		// Non-/v1 paths are never rewritten.
		{"https://api.example.com/v1", "/api/tags", "https://api.example.com/v1/api/tags"},
	}
	for _, c := range cases {
		if got := joinURL(c.base, c.path); got != c.want {
			t.Fatalf("joinURL(%q, %q) = %q, want %q", c.base, c.path, got, c.want)
		}
	}
}

func TestSSEData(t *testing.T) {
	if payload, ok := sseData([]byte(`data: {"a":1}`)); !ok || string(payload) != `{"a":1}` {
		t.Fatalf("payload = %q ok=%v", payload, ok)
	}
	if _, ok := sseData([]byte("data: [DONE]")); ok {
		t.Fatal("[DONE] must not be parsed as a payload")
	}
	if _, ok := sseData([]byte("event: message_start")); ok {
		t.Fatal("non-data lines must be ignored")
	}
	if _, ok := sseData([]byte("data:")); ok {
		t.Fatal("empty data lines must be ignored")
	}
}

func TestCloneHeaderDropsHopAndCredentialHeaders(t *testing.T) {
	in := http.Header{}
	in.Set("Authorization", "Bearer secret")
	in.Set("Cookie", "janus_session=abc")
	in.Set("X-Janus-Csrf", "csrf")
	in.Set("Host", "gateway.local")
	in.Set("Content-Length", "42")
	in.Set("Accept-Encoding", "gzip")
	in.Set("Content-Type", "application/json")
	in.Set("X-Custom", "kept")

	out := cloneHeader(in)
	for _, dropped := range []string{"Authorization", "Cookie", "X-Janus-Csrf", "Host", "Content-Length", "Accept-Encoding"} {
		if got := out.Get(dropped); got != "" {
			t.Fatalf("%s must not be forwarded upstream, got %q", dropped, got)
		}
	}
	if out.Get("Content-Type") != "application/json" || out.Get("X-Custom") != "kept" {
		t.Fatal("benign headers must be forwarded")
	}
}

func TestEnsureStreamUsage(t *testing.T) {
	out := ensureStreamUsage([]byte(`{"stream":true,"model":"m"}`))
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("output not JSON: %v", err)
	}
	opts, ok := payload["stream_options"].(map[string]any)
	if !ok || opts["include_usage"] != true {
		t.Fatalf("stream_options.include_usage not injected: %s", out)
	}

	// Non-streaming bodies, bodies with explicit stream_options, and invalid
	// JSON all pass through untouched.
	for _, body := range []string{
		`{"stream":false,"model":"m"}`,
		`{"stream":true,"stream_options":{"include_usage":false}}`,
		`not json`,
	} {
		if got := ensureStreamUsage([]byte(body)); !bytes.Equal(got, []byte(body)) {
			t.Fatalf("body %q must pass through, got %q", body, got)
		}
	}
}

func TestParseOpenAIUsage(t *testing.T) {
	u, ok := parseOpenAIUsage([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4}},"choices":[{"finish_reason":"stop"}]}`))
	if !ok || u.TokensIn != 10 || u.TokensOut != 5 || u.TokensCached != 4 || u.FinishReason != "stop" {
		t.Fatalf("usage = %+v ok=%v", u, ok)
	}

	// Responses-API field names.
	u, ok = parseOpenAIUsage([]byte(`{"usage":{"input_tokens":8,"output_tokens":2}}`))
	if !ok || u.TokensIn != 8 || u.TokensOut != 2 {
		t.Fatalf("responses usage = %+v ok=%v", u, ok)
	}

	if _, ok := parseOpenAIUsage([]byte(`{"usage":{}}`)); ok {
		t.Fatal("zero usage must not be reported")
	}
}

func TestGuessModalities(t *testing.T) {
	cases := map[string]string{
		"text-embedding-3-small": ModalityEmbedding,
		"whisper-large-v3":       ModalitySTT,
		"tts-1-hd":               ModalityTTS,
		"dall-e-3":               ModalityImage,
		"omni-moderation":        ModalityModeration,
		"llama-3.1-8b":           ModalityChat,
		// Video generators must not fall through to chat (or image).
		"sora":                   ModalityVideo,
		"sora-2":                 ModalityVideo,
		"sora-2-pro":             ModalityVideo,
		"grok-imagine-video":     ModalityVideo,
		"grok-imagine-video-1.5": ModalityVideo,
		"veo-3.1-generate":       ModalityVideo,
		"veo3":                   ModalityVideo,
		// …while the still-image sibling stays an image model, and a name
		// that merely starts with "veo" is not a video model.
		"grok-imagine":  ModalityImage,
		"grok-2-image":  ModalityImage,
		"verbose-llama": ModalityChat,
		// Live catalog: these were listed as chat models.
		"gpt-4o-mini-transcribe":    ModalitySTT,
		"gpt-4o-transcribe-diarize": ModalitySTT,
		"gpt-transcribe":            ModalitySTT,
		// Voice conversations: on no chat, speech or transcription endpoint.
		"gpt-realtime-mini":       ModalityRealtime,
		"gpt-realtime-2.1":        ModalityRealtime,
		"gpt-4o-realtime-preview": ModalityRealtime,
		"gpt-live-1":              ModalityRealtime,
		"gpt-live-1.2":            ModalityRealtime,
		"grok-voice-3.0":          ModalityRealtime,
		"grok-voice-latest":       ModalityRealtime,
		"gemini-live-1":           ModalityRealtime,
		"gemini-4-live":           ModalityRealtime,
		"gemini-3.8-live":         ModalityRealtime,
		"gpt-live-transcribe":     ModalitySTT,
		"gpt-realtime-whisper":    ModalitySTT,
		"gpt-audio-mini":          ModalityChat, // chat completions with audio parts
		// Self-hosted media engines (vLLM-Omni, SGLang Diffusion, Speaches,
		// Kokoro-FastAPI, NIM): these were all guessed as chat.
		"Wan-AI/Wan2.2-TI2V-5B-Diffusers":         ModalityVideo,
		"Wan-AI/Wan2.1-T2V-1.3B":                  ModalityVideo,
		"Lightricks/LTX-Video":                    ModalityVideo,
		"Lightricks/LTX-2":                        ModalityVideo,
		"tencent/HunyuanVideo-1.5":                ModalityVideo,
		"THUDM/CogVideoX-5b":                      ModalityVideo,
		"genmo/mochi-1-preview":                   ModalityVideo,
		"tencent/Hunyuan-A13B-Instruct":           ModalityChat, // the chat family
		"hexgrad/Kokoro-82M":                      ModalityTTS,
		"speaches-ai/Kokoro-82M-v1.0-ONNX":        ModalityTTS,
		"kokoro":                                  ModalityTTS,
		"ResembleAI/chatterbox":                   ModalityTTS,
		"canopylabs/orpheus-3b-0.1-ft":            ModalityTTS,
		"coqui/XTTS-v2":                           ModalityTTS,
		"rhasspy/piper-voices":                    ModalityTTS,
		"piper":                                   ModalityTTS,
		"SWivid/F5-TTS":                           ModalityTTS,
		"f5":                                      ModalityTTS,
		"fishaudio/fish-speech-1.5":               ModalityTTS,
		"fishaudio/openaudio-s1-mini":             ModalityTTS,
		"bosonai/higgs-audio-v2-generation-3B":    ModalityTTS,
		"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice":    ModalityTTS,
		"nvidia/parakeet-tdt-0.6b-v3":             ModalitySTT,
		"nvidia/canary-1b-flash":                  ModalitySTT,
		"Qwen/Qwen3-ASR-1.7B":                     ModalitySTT,
		"Systran/faster-whisper-large-v3":         ModalitySTT,
		"ggml-large-v3-turbo":                     ModalityChat, // whisper.cpp file names carry no hint
		"Qwen/Qwen-Image":                         ModalityImage,
		"Qwen/Qwen-Image-2.1-Turbo":               ModalityImage,
		"Qwen/Qwen-Image-Edit-2509":               ModalityImage,
		"Tongyi-MAI/Z-Image-Turbo":                ModalityImage,
		"black-forest-labs/FLUX.1-schnell":        ModalityImage,
		"stabilityai/stable-diffusion-3.5-medium": ModalityImage,
		"stabilityai/sdxl-turbo":                  ModalityImage,
		"stabilityai/sd-turbo":                    ModalityImage,
		"sd3.5-large":                             ModalityImage,
		"HiDream-ai/HiDream-I1-Full":              ModalityImage,
		"Kwai-Kolors/Kolors-diffusers":            ModalityImage,
		"Qwen/Qwen3-32B":                          ModalityChat,
		"swan-chat":                               ModalityChat, // "wan" only as a whole name part
	}
	for name, want := range cases {
		got := guessModalities(name)
		if len(got) != 1 || got[0] != want {
			t.Fatalf("guessModalities(%q) = %v, want [%s]", name, got, want)
		}
	}
}

// SGLang Diffusion states each model's task on /v1/models; that beats the
// name, which may be a bare --served-model-name.
func TestListedModalitiesReadsSGLangTaskType(t *testing.T) {
	row := func(task string) map[string]json.RawMessage {
		return map[string]json.RawMessage{"task_type": json.RawMessage(`"` + task + `"`)}
	}
	cases := []struct {
		row  map[string]json.RawMessage
		name string
		want string
	}{
		{row("T2V"), "my-model", ModalityVideo},
		{row("TI2V"), "my-model", ModalityVideo},
		{row("I2V"), "my-model", ModalityVideo},
		{row("T2I"), "my-model", ModalityImage},
		{row("I2I"), "edit", ModalityImage},
		{row("weird"), "kokoro", ModalityTTS},
		{nil, "my-model", ModalityChat},
	}
	for _, c := range cases {
		if got := listedModalities(c.row, c.name); len(got) != 1 || got[0] != c.want {
			t.Errorf("listedModalities(%v, %q) = %v, want %s", c.row, c.name, got, c.want)
		}
	}
}
