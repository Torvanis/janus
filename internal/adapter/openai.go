package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

func init() {
	Register(&OpenAICompatible{name: "openai_compatible"})
	// vLLM and llama.cpp speak the OpenAI wire format end to end (discovery,
	// SSE streaming, usage reporting), so they reuse this adapter unchanged.
	//
	// "vlm" is the public adapter_type value persisted in upstream rows.
	// Keep this spelling: renaming it to "vllm" would break stored configurations.
	Register(&OpenAICompatible{name: "vlm"})
	Register(&OpenAICompatible{name: "llama_cpp"})
}

// OpenAICompatible is the reference adapter. It forwards bodies verbatim and
// injects bearer credentials, which is exactly the contract self-hosted engines
// (vLLM, llama.cpp) and OpenAI-compatible gateways implement.
type OpenAICompatible struct{ name string }

// Type returns the stored adapter enum value.
func (a *OpenAICompatible) Type() string { return a.name }

// Discover lists models from the provider's /v1/models endpoint.
func (a *OpenAICompatible) Discover(ctx context.Context, up Upstream, client *http.Client) ([]DiscoveredModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, joinURL(up.BaseURL, "/v1/models"), nil)
	if err != nil {
		return nil, fmt.Errorf("build discovery request: %w", err)
	}
	if up.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+up.APIKey)
	}
	body, err := doDiscovery(client, req)
	if err != nil {
		return nil, err
	}
	// Together lists its models as a bare array, not {"data": [...]}.
	if t := bytes.TrimSpace(body); len(t) > 0 && t[0] == '[' {
		body = append(append([]byte(`{"data":`), t...), '}')
	}
	var payload struct {
		Data []struct {
			ID            string `json:"id"`
			ContextLength int64  `json:"context_length"`
			// vLLM reports the served context length here.
			MaxModelLen int64 `json:"max_model_len"`
			// llama.cpp nests it under meta: n_ctx is what the server was
			// actually started with, n_ctx_train what the model was trained
			// for. The served value is the one a caller must respect.
			Meta struct {
				NCtx      int64 `json:"n_ctx"`
				NCtxTrain int64 `json:"n_ctx_train"`
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("parse model list from %s: %w", up.Name, err)
	}
	var raw struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(body, &raw)
	provider := CapabilityProvider(a.Type(), up.BaseURL)
	richer := a.capabilityRows(ctx, up, client, provider)
	out := make([]DiscoveredModel, 0, len(payload.Data))
	for i, m := range payload.Data {
		if m.ID == "" {
			continue
		}
		ctxWindow := m.MaxModelLen
		if ctxWindow == 0 {
			ctxWindow = m.Meta.NCtx
		}
		if ctxWindow == 0 {
			ctxWindow = m.Meta.NCtxTrain
		}
		if ctxWindow == 0 {
			ctxWindow = m.ContextLength
		}
		if ctxWindow < 0 {
			ctxWindow = 0
		}
		rates, warnings := discoveryPrices(a.Type(), up, raw.Data[i], richerRow(richer, m.ID, a.Type()))
		out = append(out, DiscoveredModel{
			Name: m.ID, Modalities: listedModalities(raw.Data[i], m.ID), ContextWindow: ctxWindow, Rates: rates, MetadataWarnings: warnings,
			Capabilities: mergeCapabilities(rowCapabilities(provider, raw.Data[i]), rowCapabilities(provider, richerRow(richer, m.ID, a.Type()))),
		})
	}
	if u, err := url.Parse(up.BaseURL); err == nil && a.Type() == "openai_compatible" && slices.Contains(xaiHosts, strings.ToLower(u.Hostname())) {
		out = append(out, unlistedVoiceModels(out)...)
	}
	return append(out, a.discoverDecisionModels(ctx, up, client, out)...), nil
}

// xaiHosts are the addresses of xAI's API: the one in use for years, and the
// one its documentation names since it moved to docs.grok.com.
var xaiHosts = []string{"api.x.ai", "api.grok.com", "us.api.grok.com"}

// xaiVoiceModels are xAI's live voice models by the names its documentation
// gives (docs.grok.com/developers/models/speech-to-speech, 2026-12-29). None
// of its lists of models names them, so they would never be found, and one
// added by hand would be taken for withdrawn. Like every
// new model they stay off until an administrator turns them on.
var xaiVoiceModels = []string{"grok-voice-latest", "grok-voice-3.0"}

func unlistedVoiceModels(listed []DiscoveredModel) (out []DiscoveredModel) {
	for _, name := range xaiVoiceModels {
		if !slices.ContainsFunc(listed, func(m DiscoveredModel) bool { return m.Name == name }) {
			out = append(out, DiscoveredModel{Name: name, Modalities: guessModalities(name)})
		}
	}
	return out
}

// capabilityRows fetches a provider's richer model list where the one at
// /v1/models leaves capabilities out: xAI's language-models list carries
// modalities, Cerebras publishes capabilities on a public list, and
// llama.cpp reports what the loaded model and its chat template can do on
// /props. Best effort: a failure costs the detail, never the discovery.
func (a *OpenAICompatible) capabilityRows(ctx context.Context, up Upstream, client *http.Client, provider string) map[string]map[string]json.RawMessage {
	endpoint := ""
	switch {
	case provider == "xai":
		endpoint = joinURL(up.BaseURL, "/v1/language-models")
	case provider == "cerebras":
		endpoint = "https://api.cerebras.ai/public/v1/models"
	case a.Type() == "llama_cpp":
		return a.llamaCppProps(ctx, up, client)
	default:
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	if up.APIKey != "" && provider != "cerebras" {
		req.Header.Set("Authorization", "Bearer "+up.APIKey)
	}
	body, err := doDiscovery(client, req)
	if err != nil {
		return nil
	}
	return modelRows(body)
}

// richerRow finds a model's row in the richer list.
func richerRow(rows map[string]map[string]json.RawMessage, id, adapterType string) map[string]json.RawMessage {
	if row, ok := rows[id]; ok {
		return row
	}
	if adapterType == "llama_cpp" && len(rows) == 1 {
		for _, row := range rows {
			return row
		}
	}
	return nil
}

// llamaCppProps turns /props into one row per served model in the shape
// rowCapabilities reads, keyed by the model's alias. A llama.cpp server
// serves one loaded model, so richerRow applies the row to whatever id the
// server lists it under.
func (a *OpenAICompatible) llamaCppProps(ctx context.Context, up Upstream, client *http.Client) map[string]map[string]json.RawMessage {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, joinURL(up.BaseURL, "/props"), nil)
	if err != nil {
		return nil
	}
	if up.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+up.APIKey)
	}
	body, err := doDiscovery(client, req)
	if err != nil {
		return nil
	}
	var props struct {
		ModelAlias string          `json:"model_alias"`
		Modalities map[string]bool `json:"modalities"`
		Caps       struct {
			SupportsTools     *bool    `json:"supports_tools"`
			SupportsToolCalls *bool    `json:"supports_tool_calls"`
			SupportsEffort    *bool    `json:"supports_reasoning_effort"`
			EffortLevels      []string `json:"reasoning_effort_levels"`
		} `json:"chat_template_caps"`
	}
	if json.Unmarshal(body, &props) != nil || props.ModelAlias == "" {
		return nil
	}
	row := map[string]any{}
	if props.Modalities != nil {
		in := []string{"text"}
		for _, m := range []struct{ key, name string }{{"vision", "image"}, {"audio", "audio"}, {"video", "video"}} {
			if props.Modalities[m.key] {
				in = append(in, m.name)
			}
		}
		row["input_modalities"] = in
	}
	caps := map[string]any{}
	if props.Caps.SupportsToolCalls != nil {
		caps["tools"] = *props.Caps.SupportsToolCalls
	} else if props.Caps.SupportsTools != nil {
		caps["tools"] = *props.Caps.SupportsTools
	}
	if props.Caps.SupportsEffort != nil {
		if *props.Caps.SupportsEffort {
			caps["reasoning_effort"] = props.Caps.EffortLevels
		} else {
			caps["reasoning"] = false
		}
	}
	row["capabilities"] = caps
	raw, err := json.Marshal(row)
	if err != nil {
		return nil
	}
	var out map[string]json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return map[string]map[string]json.RawMessage{props.ModelAlias: out}
}

// openAIDecisionModels are OpenAI models served on /v1/decisions, with the
// decision price per million input tokens in nano-USD (output, cache reads
// and cache writes are free there). OpenAI lists them once, as chat models,
// so Janus adds a "<model>:decisions" row beside the chat row: the two are
// priced differently and granted separately.
var openAIDecisionModels = map[string]int64{"gpt-6-luna": 100_000_000}

// discoverDecisionModels adds the provider's decision models, marked as
// such: OpenRouter lists them only under output_modalities=decisions, and
// OpenAI's are known by name. A failure here never fails discovery, but it
// is reported (DiscoveryReport) so the decision models already known are
// kept as they are rather than marked stale.
func (a *OpenAICompatible) discoverDecisionModels(ctx context.Context, up Upstream, client *http.Client, listed []DiscoveredModel) []DiscoveredModel {
	var out []DiscoveredModel
	switch MetadataProvider(a.Type(), up.BaseURL) {
	case "openai":
		for _, m := range listed {
			if price, ok := openAIDecisionModels[m.Name]; ok {
				out = append(out, DiscoveredModel{Name: m.Name + ":decisions", Modalities: []string{ModalityDecision},
					ContextWindow: m.ContextWindow, ClassifierRole: ClassifierRoleDecision,
					Rates: map[string]int64{"rate_in_nanousd": price, "rate_out_nanousd": 0, "rate_cached_nanousd": 0}})
			}
		}
	case "openrouter":
		u := joinURL(up.BaseURL, "/v1/models") + "?output_modalities=decisions"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			reportUnlisted(ctx, ClassifierRoleDecision, err)
			return nil
		}
		if up.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+up.APIKey)
		}
		body, err := doDiscovery(client, req)
		if err != nil {
			reportUnlisted(ctx, ClassifierRoleDecision, err)
			return nil
		}
		var raw struct {
			Data []map[string]json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(body, &raw); err != nil || raw.Data == nil {
			if err == nil {
				err = fmt.Errorf("the decision model list has no data array")
			}
			reportUnlisted(ctx, ClassifierRoleDecision, fmt.Errorf("parse decision model list: %w", err))
			return nil
		}
		for _, row := range raw.Data {
			var id string
			var ctxLen int64
			_ = json.Unmarshal(row["id"], &id)
			_ = json.Unmarshal(row["context_length"], &ctxLen)
			if id == "" {
				continue
			}
			rates, warnings := discoveryPrices(a.Type(), up, row, nil)
			out = append(out, DiscoveredModel{Name: id, Modalities: []string{ModalityDecision}, ContextWindow: max(ctxLen, 0),
				Rates: rates, MetadataWarnings: warnings, ClassifierRole: ClassifierRoleDecision})
		}
	}
	return out
}

// Prepare rewrites the target URL and injects credentials. Bodies pass through
// byte-for-byte apart from opting streaming responses into usage reporting.
func (a *OpenAICompatible) Prepare(up Upstream, req *Request) (*Prepared, error) {
	header := cloneHeader(req.Header)
	if up.APIKey != "" {
		header.Set("Authorization", "Bearer "+up.APIKey)
	} else {
		header.Del("Authorization")
	}
	body := req.Body
	if req.Streaming && isJSON(header) && streamUsagePath(req.Path) {
		body = ensureStreamUsage(body)
	}
	if a.name == "openai_compatible" && isJSON(header) && strings.HasPrefix(req.Path, "/v1/chat/completions") {
		body = defaultGPT5ReasoningEffort(body, req.Model)
	}
	return &Prepared{URL: joinURL(up.BaseURL, req.Path), Header: header, Body: body}, nil
}

// ExtractUsage reads the `usage` object from a JSON response.
func (a *OpenAICompatible) ExtractUsage(body []byte) (Usage, bool) { return parseOpenAIUsage(body) }

// NewStreamCollector returns a collector for OpenAI-style SSE frames.
func (a *OpenAICompatible) NewStreamCollector() StreamCollector { return &openAIStreamCollector{} }

// TransformResponse leaves OpenAI-shaped bodies alone apart from normalizing
// the vendor-specific reasoning field (see normalizeReasoningFields).
func (a *OpenAICompatible) TransformResponse(req *Request, body []byte) ([]byte, error) {
	if req == nil || !strings.HasPrefix(req.Path, "/v1/chat/completions") {
		return body, nil
	}
	return normalizeReasoningFields(body), nil
}

// NewStreamTransformer applies the same reasoning-field normalization to
// each streamed chunk.
func (a *OpenAICompatible) NewStreamTransformer(req *Request, _ http.Header) StreamTransformer {
	if req == nil || !strings.HasPrefix(req.Path, "/v1/chat/completions") {
		return PassthroughStream{}
	}
	return reasoningNormalizingStream{}
}

type reasoningNormalizingStream struct{}

func (reasoningNormalizingStream) TransformStreamLine(line []byte) ([]byte, error) {
	payload, ok := sseData(line)
	if !ok || !bytes.Contains(payload, []byte(`"reasoning`)) {
		return line, nil
	}
	normalized := normalizeReasoningFields(payload)
	if bytes.Equal(normalized, payload) {
		return line, nil
	}
	return append(append([]byte("data: "), normalized...), '\n', '\n'), nil
}

// gpt5Model matches the GPT-5 family (gpt-5, gpt-5.1, gpt-5-mini,
// gpt-5.6-sol, …) wherever it appears in a model id, but not, say,
// "gpt-50" or "gpt-5x".
var gpt5Model = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])gpt-5(?:[.\-]|$)`)

// defaultGPT5ReasoningEffort absorbs an OpenAI server-side quirk: on GPT-5.x
// models a chat.completions request that carries tools but no explicit
// reasoning_effort is rejected ("Function tools with reasoning_effort are not
// supported … set reasoning_effort to 'none'"), because the server applies
// its own default effort and then refuses the combination. Every
// OpenAI-compatible client that offers tools trips over this, so the gateway
// supplies reasoning_effort:"none" when — and only when — the model is GPT-5.x,
// the request declares tools, and the caller did not choose an effort itself.
// A caller-provided value (including an explicit non-"none" effort) is never
// overridden; that is the caller's decision to make and the upstream's to
// reject.
func defaultGPT5ReasoningEffort(body []byte, model string) []byte {
	if len(body) == 0 || !bytes.Contains(body, []byte(`"tools"`)) {
		return body
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}
	if model == "" {
		_ = json.Unmarshal(payload["model"], &model)
	}
	if !gpt5Model.MatchString(model) {
		return body
	}
	if _, set := payload["reasoning_effort"]; set {
		return body
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(payload["tools"], &tools); err != nil || len(tools) == 0 {
		return body
	}
	payload["reasoning_effort"] = json.RawMessage(`"none"`)
	out, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return out
}

// normalizeReasoningFields canonicalises the reasoning text that
// OpenAI-compatible vendors attach to chat messages and deltas under
// differing, non-standard names — xAI, DeepSeek and vLLM use
// `reasoning_content`; OpenRouter-style gateways use `reasoning`. Downstream
// clients only look for one of them, so a Janus response always carries the
// text as `reasoning_content` (the name Open WebUI and the DeepSeek/vLLM
// ecosystem render), never under a second alias as well. The same field is
// what the Anthropic adapter emits for thinking blocks, so reasoning looks
// identical to the caller whichever provider served the request. Bodies that
// need no change are returned byte-for-byte.
func normalizeReasoningFields(body []byte) []byte {
	if !bytes.Contains(body, []byte(`"reasoning`)) {
		return body
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(payload["choices"], &choices); err != nil || len(choices) == 0 {
		return body
	}
	changed := false
	for i, choice := range choices {
		for _, key := range []string{"message", "delta"} {
			raw, ok := choice[key]
			if !ok {
				continue
			}
			var msg map[string]json.RawMessage
			if err := json.Unmarshal(raw, &msg); err != nil || msg == nil {
				continue
			}
			if !canonicalizeReasoning(msg) {
				continue
			}
			encoded, err := json.Marshal(msg)
			if err != nil {
				return body
			}
			choice[key] = encoded
			changed = true
		}
		choices[i] = choice
	}
	if !changed {
		return body
	}
	encoded, err := json.Marshal(choices)
	if err != nil {
		return body
	}
	payload["choices"] = encoded
	out, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return out
}

// canonicalizeReasoning folds the alias spellings into reasoning_content in
// place, reporting whether anything changed. Only string-valued aliases are
// folded: a structured `reasoning` object (some vendors nest summaries there)
// is left where it is rather than guessed at.
func canonicalizeReasoning(msg map[string]json.RawMessage) bool {
	changed := false
	for _, alias := range []string{"reasoning", "reasoning_text"} {
		raw, ok := msg[alias]
		if !ok {
			continue
		}
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			continue
		}
		if existing, has := msg["reasoning_content"]; !has || bytes.Equal(existing, []byte("null")) || bytes.Equal(existing, []byte(`""`)) {
			msg["reasoning_content"] = raw
		}
		delete(msg, alias)
		changed = true
	}
	return changed
}

// openAIUsageEnvelope is the superset of every usage shape seen on the OpenAI
// wire format and the providers that extend it:
//
//   - chat/completions and embeddings: usage.prompt_tokens / completion_tokens
//     (+ prompt_tokens_details.cached_tokens).
//   - responses API, images (gpt-image-1) and TTS streaming
//     (speech.audio.done): usage.input_tokens / output_tokens
//     (+ input_tokens_details.cached_tokens).
//   - X.ai: usage.cost_in_usd_ticks — the exact cost of the request, and on
//     image generation the ONLY billing signal, since no token counts exist.
//     Some responses carry it at the top level instead; both are accepted.
//   - OpenRouter, Requesty, Perplexity, DeepInfra: a USD cost quote in the
//     usage object (quoted_cost.go). Any quote is the call's cost.
//   - Groq: usage.prompt_time / completion_time (seconds) — measured
//     throughput.
//   - llama.cpp server: a top-level timings block with prompt_per_second /
//     predicted_per_second.
//   - Ollama's OpenAI shim: prompt_eval_count/eval_count with
//     *_duration in nanoseconds (the native fields survive the shim).
type openAIUsageEnvelope struct {
	Type  string `json:"type"`
	Usage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		TotalTokens      int64 `json:"total_tokens"`
		InputTokens      int64 `json:"input_tokens"`
		OutputTokens     int64 `json:"output_tokens"`
		// Cached, audio, image and video parts of the prompt
		// (usage_details.go). Chat Completions spell it
		// prompt_tokens_details, Responses and Images input_tokens_details,
		// transcription and Realtime input_token_details.
		PromptTokensDetails openAITokenDetails `json:"prompt_tokens_details"`
		InputTokensDetails  openAITokenDetails `json:"input_tokens_details"`
		InputTokenDetails   openAITokenDetails `json:"input_token_details"`
		// Reasoning tokens, and the audio/image parts of the output.
		// OpenAI counts reasoning inside completion/output tokens; X.ai
		// counts it OUTSIDE (completion_tokens excludes it, total_tokens
		// includes it) and bills it at the output rate.
		CompletionTokensDetails openAITokenDetails `json:"completion_tokens_details"`
		OutputTokensDetails     openAITokenDetails `json:"output_tokens_details"`
		OutputTokenDetails      openAITokenDetails `json:"output_token_details"`
		// Perplexity: searches the answer ran (its quoted cost includes
		// their fee; the count is recorded).
		NumSearchQueries int64 `json:"num_search_queries"`
		// X.ai: request cost in USD ticks (see xaiTicksPerNanoUSD).
		CostInUSDTicks *int64 `json:"cost_in_usd_ticks"`
		// OpenRouter / Requesty usage.cost, Perplexity usage.cost.total_cost,
		// DeepInfra usage.estimated_cost (see quoted_cost.go).
		quotedCostFields
		// Whisper (/audio/transcriptions, /audio/translations) bills audio
		// duration: {"type":"duration","seconds":4}. See parseOpenAIUsage.
		UsageType string  `json:"type"`
		Seconds   float64 `json:"seconds"`
		// Groq: wall-clock seconds spent on the prompt and the completion.
		PromptTime     float64 `json:"prompt_time"`
		CompletionTime float64 `json:"completion_time"`
	} `json:"usage"`
	// X.ai occasionally reports the cost beside, not inside, usage.
	CostInUSDTicks *int64 `json:"cost_in_usd_ticks"`
	// ServiceTier is the tier the provider says it served the request on
	// (OpenAI, Groq and others: default, flex, priority, scale, …).
	ServiceTier looseString `json:"service_tier"`
	// Output is a Responses API object's output items (hosted tool calls).
	responsesOutput
	// llama.cpp server timings.
	Timings struct {
		PromptN            int64   `json:"prompt_n"`
		PromptPerSecond    float64 `json:"prompt_per_second"`
		PredictedN         int64   `json:"predicted_n"`
		PredictedPerSecond float64 `json:"predicted_per_second"`
	} `json:"timings"`
	// vLLM per-request timings (milliseconds), present when the server runs
	// with --enable-per-request-metrics. generation_time_ms is the decode
	// interval only (first to last output token); time_to_first_token_ms is
	// scheduling to first token (prefill). vLLM's own tokens_per_second is
	// NOT used: it divides by the whole inference interval, prefill included.
	Metrics *struct {
		TimeToFirstTokenMs float64 `json:"time_to_first_token_ms"`
		GenerationTimeMs   float64 `json:"generation_time_ms"`
	} `json:"metrics"`
	// Ollama native timing fields (nanoseconds), also present through its
	// OpenAI-compatible shim.
	PromptEvalCount    int64 `json:"prompt_eval_count"`
	PromptEvalDuration int64 `json:"prompt_eval_duration"`
	EvalCount          int64 `json:"eval_count"`
	EvalDuration       int64 `json:"eval_duration"`
	Choices            []struct {
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	// Responses API streaming: the terminal response.completed event nests
	// the whole response (and its usage) under "response".
	Response *struct {
		Usage       json.RawMessage `json:"usage"`
		ServiceTier looseString     `json:"service_tier"`
		Output      json.RawMessage `json:"output"`
	} `json:"response"`
}

// xaiTicksPerNanoUSD converts X.ai's cost_in_usd_ticks to nano-USD. X.ai
// documents one tick as 1e-10 USD (10^10 ticks per dollar), so ten ticks make
// one nano-USD. The division rounds to nearest so a sub-nano remainder never
// systematically under-bills.
const xaiTicksPerNanoUSD = 10

// parseOpenAIUsage reads token counts, a provider-reported cost, and any
// provider-measured throughput out of one JSON document (a whole buffered body
// or a single SSE frame). The boolean mirrors Usage.Reported || CostReported:
// true when the document carried a billing signal the proxy can trust.
func parseOpenAIUsage(body []byte) (Usage, bool) {
	var env openAIUsageEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return Usage{}, false
	}
	if env.Response != nil && len(env.Response.Usage) > 0 && env.Usage.TotalTokens == 0 &&
		env.Usage.InputTokens == 0 && env.Usage.OutputTokens == 0 {
		// Lift a nested Responses-API usage block to the top level and
		// parse it with the same rules; the outer document has no other
		// billing signal.
		lifted := map[string]any{"usage": env.Response.Usage, "service_tier": env.Response.ServiceTier}
		if len(env.Response.Output) > 0 {
			lifted["output"] = env.Response.Output
		}
		nested, err := json.Marshal(lifted)
		if err != nil {
			return Usage{}, false
		}
		return parseOpenAIUsage(nested)
	}
	inDetails := env.Usage.PromptTokensDetails.merge(env.Usage.InputTokensDetails).merge(env.Usage.InputTokenDetails)
	outDetails := env.Usage.CompletionTokensDetails.merge(env.Usage.OutputTokensDetails).merge(env.Usage.OutputTokenDetails)
	u := Usage{
		TokensIn:     max64(env.Usage.PromptTokens, env.Usage.InputTokens),
		TokensOut:    max64(env.Usage.CompletionTokens, env.Usage.OutputTokens),
		TokensCached: inDetails.CachedTokens,
	}
	// Output tokens are recorded as billed. When the provider's own total
	// shows reasoning tokens sitting outside the completion count
	// (total = prompt + completion + reasoning, as X.ai reports), they are
	// added to the output: X.ai bills them at the output rate. Decided from
	// the reported arithmetic, never from the provider's name; OpenAI's
	// total (= prompt + completion) leaves the count unchanged.
	if reasoning := outDetails.ReasoningTokens; reasoning > 0 &&
		env.Usage.TotalTokens > 0 && env.Usage.TotalTokens == u.TokensIn+u.TokensOut+reasoning {
		u.TokensOut += reasoning
	}
	if len(env.Choices) > 0 {
		u.FinishReason = env.Choices[0].FinishReason
	}
	if !(u.TokensIn > 0 || u.TokensOut > 0) && env.Usage.UsageType == "duration" && env.Usage.Seconds > 0 {
		// Duration-billed speech-to-text: one input unit per started second
		// of audio, so quotas and the request log see the real size of the
		// request (a 4-second clip is 4, not ~46,000 bytes/4 "tokens").
		// A rate card's input rate is then a per-second price.
		u.TokensIn = int64(math.Ceil(env.Usage.Seconds))
		u.DurationBilled = true
	}
	u.Reported = u.TokensIn > 0 || u.TokensOut > 0
	if u.Reported && !u.DurationBilled {
		// The audio, image and video parts of the counts, billed at their
		// own rates (usage_details.go).
		u.applyOpenAIDetails(inDetails, outDetails)
	}
	u.setCondition(condTier, normalizeTier(string(env.ServiceTier)))
	u.setSearches(env.webSearchCalls())
	u.setSearches(env.Usage.NumSearchQueries)

	ticks := env.Usage.CostInUSDTicks
	if ticks == nil {
		ticks = env.CostInUSDTicks
	}
	if ticks != nil {
		u.CostNano, u.CostReported = quotedNanoFromTicks(*ticks)
	}
	if !u.CostReported {
		u.CostNano, u.CostReported = env.Usage.quote()
	}

	switch {
	case env.Usage.PromptTime > 0 || env.Usage.CompletionTime > 0:
		// Groq: seconds per phase; derive tokens/s from the counts it sits
		// next to. A phase the provider timed at zero stays zero rather than
		// dividing by it. Cached prompt tokens are excluded from the input
		// rate: prompt_time covers only what Groq actually processed.
		u.TokensInPerSecond = ratePerSecond(max64(0, u.TokensIn-u.TokensCached), env.Usage.PromptTime)
		u.TokensOutPerSecond = ratePerSecond(u.TokensOut, env.Usage.CompletionTime)
		u.ThroughputReported = true
	case env.Timings.PromptPerSecond > 0 || env.Timings.PredictedPerSecond > 0:
		u.TokensInPerSecond = env.Timings.PromptPerSecond
		u.TokensOutPerSecond = env.Timings.PredictedPerSecond
		u.ThroughputReported = true
	case env.Metrics != nil && env.Metrics.GenerationTimeMs > 0:
		// vLLM: the first output token is produced by the prefill step, so
		// the decode interval covers the remaining tokens.
		u.TokensOutPerSecond = ratePerSecond(max64(0, u.TokensOut-1), env.Metrics.GenerationTimeMs/1000)
		u.TokensInPerSecond = ratePerSecond(max64(0, u.TokensIn-u.TokensCached), env.Metrics.TimeToFirstTokenMs/1000)
		u.ThroughputReported = u.TokensOutPerSecond > 0
	case env.PromptEvalDuration > 0 || env.EvalDuration > 0:
		u.TokensInPerSecond = ratePerSecond(env.PromptEvalCount, float64(env.PromptEvalDuration)/1e9)
		u.TokensOutPerSecond = ratePerSecond(env.EvalCount, float64(env.EvalDuration)/1e9)
		u.ThroughputReported = true
	}
	return u, u.Reported || u.CostReported
}

// ratePerSecond is tokens / seconds, or 0 when either is non-positive.
func ratePerSecond(tokens int64, seconds float64) float64 {
	if tokens <= 0 || seconds <= 0 {
		return 0
	}
	return float64(tokens) / seconds
}

type openAIStreamCollector struct {
	usage    Usage
	searches searchesSeen
}

// Feed folds one SSE frame into the running usage. Only the frames that carry
// a usage block change the counts: the final chat.completion.chunk when
// stream_options.include_usage is set, the response.completed event of the
// Responses API, or the speech.audio.done event of a streamed TTS request
// (which is why a streamed TTS call is metered exactly while the binary form
// of the same call carries no usage at all).
func (c *openAIStreamCollector) Feed(line []byte) {
	payload, ok := sseData(line)
	if !ok {
		return
	}
	frame, _ := parseOpenAIUsage(payload)
	c.usage.MergeStream(frame)
	c.searches.item(payload)
}

func (c *openAIStreamCollector) Usage() Usage { return c.searches.apply(c.usage, 0) }

// ensureStreamUsage opts a streaming chat request into upstream usage reporting
// so token counts are available on the final frame. The edit is additive and
// idempotent. (It is one of several body edits the gateway may make; see the
// "Proxy endpoints" docs page.)
func ensureStreamUsage(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	// Only Chat Completions (and legacy Completions) take stream_options.
	// The Responses API reports usage on response.completed by itself and
	// REFUSES the field ("Unknown parameter: 'stream_options.include_usage'"),
	// as do the audio endpoints; callers gate on the path (streamUsagePath).
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}
	if _, exists := payload["stream_options"]; exists {
		return body
	}
	if stream, _ := payload["stream"].(bool); !stream {
		return body
	}
	payload["stream_options"] = map[string]any{"include_usage": true}
	out, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return out
}

// streamUsagePath reports whether a streaming request to path accepts
// stream_options.include_usage: Chat Completions and legacy Completions only.
func streamUsagePath(path string) bool {
	p := strings.TrimSuffix(path, "/")
	return strings.HasSuffix(p, "/chat/completions") || strings.HasSuffix(p, "/v1/completions") || p == "/completions"
}

func sseData(line []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(line)
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return nil, false
	}
	payload := bytes.TrimSpace(trimmed[len("data:"):])
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return nil, false
	}
	return payload, true
}

// JoinURL is where a /v1 path of an OpenAI-compatible upstream lives: base
// may or may not carry the version itself.
func JoinURL(base, path string) string { return joinURL(base, path) }

func joinURL(base, path string) string {
	base = strings.TrimRight(base, "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	// A base URL that already carries an API version (".../v1",
	// ".../openai/v1", Gemini's ".../v1beta/openai") is the full API root, as
	// providers document it for OpenAI clients: drop the request's own /v1
	// instead of doubling it. A base without one (https://api.openai.com,
	// https://openrouter.ai/api) gets the /v1 appended as before.
	if strings.HasPrefix(path, "/v1/") && baseHasVersion(base) {
		return base + strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

// apiVersionSegment matches a path segment naming an API version: v1, v2,
// v1beta, v1alpha2, v1beta1.
var apiVersionSegment = regexp.MustCompile(`^v[0-9]+((alpha|beta)[0-9]*)?$`)

// baseHasVersion reports whether the path of a base URL contains an API
// version segment.
func baseHasVersion(base string) bool {
	path := base
	if i := strings.Index(base, "://"); i >= 0 {
		path = base[i+3:]
		if j := strings.Index(path, "/"); j >= 0 {
			path = path[j:]
		} else {
			path = ""
		}
	}
	for _, seg := range strings.Split(path, "/") {
		if apiVersionSegment.MatchString(seg) {
			return true
		}
	}
	return false
}

func cloneHeader(h http.Header) http.Header {
	out := http.Header{}
	hop := HopHeaders(h)
	for k, vals := range h {
		if hop[strings.ToLower(k)] {
			continue
		}
		switch strings.ToLower(k) {
		case "host", "content-length", "authorization",
			"x-janus-csrf", "cookie",
			// Never forward the client's Accept-Encoding: setting it explicitly
			// disables Go's transparent gzip negotiation, so the gateway would
			// relay compressed bytes it cannot parse (metering) and — because
			// Content-Encoding is not forwarded back — the client could not
			// decode them either. The transport negotiates gzip itself and
			// hands every layer a decoded body.
			"accept-encoding":
			continue
		}
		for _, v := range vals {
			out.Add(k, v)
		}
	}
	return out
}

// HopHeaders lists, in lower case, the headers in h that belong to one
// connection and must not be passed on by a proxy: the standard ones (RFC
// 9110, 7.6.1) and those the Connection header names.
func HopHeaders(h http.Header) map[string]bool {
	hop := map[string]bool{
		"connection": true, "proxy-connection": true, "keep-alive": true, "proxy-authenticate": true, "proxy-authorization": true,
		"te": true, "trailer": true, "transfer-encoding": true, "upgrade": true,
	}
	for _, line := range h.Values("Connection") {
		for _, name := range strings.Split(line, ",") {
			hop[strings.ToLower(strings.TrimSpace(name))] = true
		}
	}
	return hop
}

func isJSON(h http.Header) bool {
	return strings.Contains(strings.ToLower(h.Get("Content-Type")), "json")
}

func doDiscovery(client *http.Client, req *http.Request) ([]byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach upstream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read upstream response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream returned HTTP %d during model discovery", resp.StatusCode)
	}
	return body, nil
}

// GuessModalities is the name-based modality guess discovery uses (for
// models a provider lists without capabilities, e.g. a personal plan's).
func GuessModalities(name string) []string { return guessModalities(name) }

// listedModalities is a model's kind from what its list row states, else a
// guess from its name. SGLang Diffusion lists task_type (T2I, I2I, T2V,
// I2V, TI2V…) for every model it serves; a "V" output is a video model, an
// "I" output an image model.
func listedModalities(row map[string]json.RawMessage, name string) []string {
	var task string
	if raw, ok := row["task_type"]; ok && json.Unmarshal(raw, &task) == nil {
		t := strings.ToUpper(strings.TrimSpace(task))
		if _, out, ok := strings.Cut(t, "2"); ok {
			switch {
			case strings.HasPrefix(out, "V"):
				return []string{ModalityVideo}
			case strings.HasPrefix(out, "I"):
				return []string{ModalityImage}
			}
		}
	}
	return guessModalities(name)
}

func guessModalities(name string) []string {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "embed"):
		return []string{ModalityEmbedding}
	// Speech-to-text: whisper and OpenAI's *-transcribe family (served on
	// /audio/transcriptions, never chat). "-diarize" variants are STT too.
	case strings.Contains(n, "whisper"), strings.Contains(n, "transcribe"):
		return []string{ModalitySTT}
	// Self-hosted speech recognisers: NVIDIA Parakeet and Canary, Qwen3-ASR
	// and other "-asr" models (vLLM, Speaches, NIM).
	case hasNameToken(n, "parakeet"), hasNameToken(n, "canary"), hasNameToken(n, "asr"):
		return []string{ModalitySTT}
	// Mistral's Voxtral Realtime writes speech down as it comes; it does not
	// talk.
	case strings.Contains(n, "voxtral") && strings.Contains(n, "realtime"):
		return []string{ModalitySTT}
	// Realtime models speak WebSocket/WebRTC sessions only; listing them as
	// chat models offers them where every request fails.
	case hasNameToken(n, "realtime"), strings.Contains(n, "-realtime"),
		strings.Contains(n, "gpt-live"), strings.Contains(n, "grok-voice"),
		strings.Contains(n, "gemini") && (hasNameToken(n, "live") || strings.Contains(n, "native-audio")):
		return []string{ModalityRealtime}
	case strings.Contains(n, "tts"):
		return []string{ModalityTTS}
	// Self-hosted text-to-speech served on /audio/speech (Kokoro-FastAPI,
	// Speaches, Chatterbox, Orpheus-FastAPI, openedai-speech XTTS/Piper,
	// F5-TTS, Fish Speech, Higgs Audio via vLLM-Omni).
	case strings.Contains(n, "kokoro"), strings.Contains(n, "chatterbox"), strings.Contains(n, "orpheus"),
		strings.Contains(n, "xtts"), hasNameToken(n, "piper"), hasNameToken(n, "f5"),
		strings.Contains(n, "fish-speech"), strings.Contains(n, "fishaudio"), strings.Contains(n, "openaudio"),
		strings.Contains(n, "higgs-audio"):
		return []string{ModalityTTS}
	// Video generation before image: "grok-imagine-video" must not fall
	// through to the image branch (and "imagine" alone is an image model).
	// sora (OpenAI), veo (Google) and any "-video" id are video generators.
	// Self-hosted video generators (vLLM-Omni, SGLang Diffusion): Wan,
	// LTX-Video/LTX-2, HunyuanVideo, CogVideoX, Mochi. "hunyuan" alone is
	// also Tencent's chat model family, so only the video name counts.
	case strings.Contains(n, "video"), strings.Contains(n, "sora"), hasNameToken(n, "veo"),
		hasNameToken(n, "wan"), hasNameToken(n, "ltx"), hasNameToken(n, "ltxv"),
		strings.Contains(n, "cogvideo"), hasNameToken(n, "mochi"):
		return []string{ModalityVideo}
	// Image generators, including self-hosted ones: Qwen-Image, Z-Image,
	// FLUX, Stable Diffusion (sd-*, sd3*, sdxl*), HiDream, Kolors.
	case strings.Contains(n, "dall-e"), strings.Contains(n, "image"), strings.Contains(n, "imagine"),
		strings.Contains(n, "flux"), strings.Contains(n, "diffusion"),
		hasNameToken(n, "sd"), hasNameToken(n, "sdxl"), strings.Contains(n, "hidream"), hasNameToken(n, "kolors"):
		return []string{ModalityImage}
	case strings.Contains(n, "moderation"):
		return []string{ModalityModeration}
	default:
		return []string{ModalityChat}
	}
}

// hasNameToken reports whether token appears in a lower-cased model id as a
// whole dash/dot/underscore-delimited segment (or a prefix of one, so "veo"
// matches "veo-3.1" and "veo3" but not "verbose").
func hasNameToken(name, token string) bool {
	for _, part := range strings.FieldsFunc(name, func(r rune) bool { return r == '-' || r == '_' || r == '.' || r == '/' || r == ':' }) {
		if part == token {
			return true
		}
		if strings.HasPrefix(part, token) && len(part) > len(token) && part[len(token)] >= '0' && part[len(token)] <= '9' {
			return true
		}
	}
	return false
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
