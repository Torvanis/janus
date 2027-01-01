package adapter

import (
	"bytes"
	"encoding/json"
	"maps"
	"regexp"
	"strconv"
	"strings"
)

// Per-modality token details and billing conditions, read from what the
// provider's usage says (never inferred from a model name or the request).
//
// Modalities: the audio, image and video parts of the token totals
// (Usage.Modalities). Text is never keyed; it is what the parts leave.
//
//   - OpenAI Chat Completions: usage.prompt_tokens_details {audio_tokens,
//     image_tokens, cached_tokens, cached_tokens_details{audio_tokens,
//     image_tokens}} and usage.completion_tokens_details {audio_tokens,
//     image_tokens}. reasoning_tokens are text output and stay in the total.
//   - OpenAI Responses, Images (gpt-image) and transcription (gpt-4o-transcribe):
//     usage.input_tokens_details / output_tokens_details, and the singular
//     input_token_details / output_token_details some audio endpoints and the
//     Realtime API use. Same fields.
//   - Gemini (native and Vertex native): usageMetadata.promptTokensDetails,
//     toolUsePromptTokensDetails, candidatesTokensDetails and
//     cacheTokensDetails, arrays of {modality, tokenCount}; modality AUDIO,
//     IMAGE, VIDEO become parts, TEXT and DOCUMENT stay text.
//
// Billing conditions (Usage.BillingConditions), lower-case, matched by
// price lines that name them (tier=…, geo=…):
//
//   - tier: the service tier the provider says it used. OpenAI (and every
//     OpenAI-shaped provider that echoes it, Groq included) top-level
//     service_tier; Anthropic usage.service_tier, and usage.speed "fast"
//     (fast mode) as tier=fast; Bedrock serviceTier.type. The provider's
//     ordinary tier names "default", "standard", "auto" and "on_demand" mean
//     the plain price and set no condition.
//   - geo: where the provider ran the request, when it says: Anthropic
//     usage.inference_geo ("global" sets no condition).

// Modality keys of Usage.Modalities (the same strings as usage.SliceAudio, …;
// duplicated because this package must not import internal packages).
const (
	sliceAudio = "audio"
	sliceImage = "image"
	sliceVideo = "video"
)

// Billing condition names (usage.CondTier, usage.CondGeo).
const (
	condTier = "tier"
	condGeo  = "geo"
)

// conditionValue is the grammar of a billing condition value (the same as
// usage.ValidConditionValue): anything else is not recorded.
var conditionValue = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// plainTiers are service tier names that mean the provider's ordinary
// price: no condition is set for them.
var plainTiers = map[string]bool{"default": true, "standard": true, "auto": true, "on_demand": true, "on-demand": true}

// normalizeTier is a provider's service tier as a condition value, or ""
// for the ordinary tier and anything that is not a well-formed name.
func normalizeTier(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" || plainTiers[v] || !conditionValue.MatchString(v) {
		return ""
	}
	return v
}

// normalizeGeo is a provider's inference location as a condition value, or
// "" when it ran anywhere ("global") or the value is not a well-formed name.
func normalizeGeo(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" || v == "global" || v == "any" || !conditionValue.MatchString(v) {
		return ""
	}
	return v
}

// setCondition records a non-empty condition on u.
func (u *Usage) setCondition(name, value string) {
	if value == "" {
		return
	}
	if u.BillingConditions == nil {
		u.BillingConditions = map[string]string{}
	}
	u.BillingConditions[name] = value
}

// addModality adds a part to one modality of u (ignoring empty parts).
func (u *Usage) addModality(key string, part ModalityTokens) {
	if part == (ModalityTokens{}) {
		return
	}
	if u.Modalities == nil {
		u.Modalities = map[string]ModalityTokens{}
	}
	have := u.Modalities[key]
	have.In += part.In
	have.Out += part.Out
	have.Cached += part.Cached
	have.CacheWrite5m += part.CacheWrite5m
	have.CacheWrite1h += part.CacheWrite1h
	u.Modalities[key] = have
}

// openAITokenDetails is one OpenAI-style *_tokens_details object.
type openAITokenDetails struct {
	AudioTokens         int64 `json:"audio_tokens"`
	ImageTokens         int64 `json:"image_tokens"`
	VideoTokens         int64 `json:"video_tokens"`
	CachedTokens        int64 `json:"cached_tokens"`
	ReasoningTokens     int64 `json:"reasoning_tokens"`
	CachedTokensDetails *struct {
		AudioTokens int64 `json:"audio_tokens"`
		ImageTokens int64 `json:"image_tokens"`
		VideoTokens int64 `json:"video_tokens"`
	} `json:"cached_tokens_details"`
}

// merge returns d with every count raised to other's where larger, so the
// plural and singular spellings of one object combine without doubling.
func (d openAITokenDetails) merge(other openAITokenDetails) openAITokenDetails {
	d.AudioTokens = max64(d.AudioTokens, other.AudioTokens)
	d.ImageTokens = max64(d.ImageTokens, other.ImageTokens)
	d.VideoTokens = max64(d.VideoTokens, other.VideoTokens)
	d.CachedTokens = max64(d.CachedTokens, other.CachedTokens)
	d.ReasoningTokens = max64(d.ReasoningTokens, other.ReasoningTokens)
	if d.CachedTokensDetails == nil {
		d.CachedTokensDetails = other.CachedTokensDetails
	}
	return d
}

// applyOpenAIDetails sets u's modality parts from an input and an output
// details object.
func (u *Usage) applyOpenAIDetails(in, out openAITokenDetails) {
	var cachedAudio, cachedImage, cachedVideo int64
	if c := in.CachedTokensDetails; c != nil {
		cachedAudio, cachedImage, cachedVideo = c.AudioTokens, c.ImageTokens, c.VideoTokens
	}
	u.addModality(sliceAudio, ModalityTokens{In: in.AudioTokens, Out: out.AudioTokens, Cached: cachedAudio})
	u.addModality(sliceImage, ModalityTokens{In: in.ImageTokens, Out: out.ImageTokens, Cached: cachedImage})
	u.addModality(sliceVideo, ModalityTokens{In: in.VideoTokens, Out: out.VideoTokens, Cached: cachedVideo})
}

// geminiModalityCount is one entry of Gemini's *TokensDetails arrays.
type geminiModalityCount struct {
	Modality   string `json:"modality"`
	TokenCount int64  `json:"tokenCount"`
}

// geminiSlice maps a Gemini modality to a part key ("" = text).
func geminiSlice(modality string) string {
	switch strings.ToUpper(modality) {
	case "AUDIO":
		return sliceAudio
	case "IMAGE":
		return sliceImage
	case "VIDEO":
		return sliceVideo
	}
	return ""
}

// geminiModalityDetails are the four detail arrays of a usageMetadata.
type geminiModalityDetails struct {
	PromptTokensDetails        []geminiModalityCount `json:"promptTokensDetails"`
	ToolUsePromptTokensDetails []geminiModalityCount `json:"toolUsePromptTokensDetails"`
	CandidatesTokensDetails    []geminiModalityCount `json:"candidatesTokensDetails"`
	CacheTokensDetails         []geminiModalityCount `json:"cacheTokensDetails"`
}

// apply sets u's modality parts from the arrays: prompt and tool-use prompt
// parts are input (TokensIn holds both), candidate parts output, cache
// parts cached input. Thinking is never broken down and stays text.
func (d geminiModalityDetails) apply(u *Usage) {
	add := func(list []geminiModalityCount, set func(*ModalityTokens, int64)) {
		for _, c := range list {
			if key := geminiSlice(c.Modality); key != "" && c.TokenCount > 0 {
				var part ModalityTokens
				set(&part, c.TokenCount)
				u.addModality(key, part)
			}
		}
	}
	add(d.PromptTokensDetails, func(p *ModalityTokens, n int64) { p.In = n })
	add(d.ToolUsePromptTokensDetails, func(p *ModalityTokens, n int64) { p.In = n })
	add(d.CandidatesTokensDetails, func(p *ModalityTokens, n int64) { p.Out = n })
	add(d.CacheTokensDetails, func(p *ModalityTokens, n int64) { p.Cached = n })
}

// responsesOutput is the part of a Responses API object that says which
// hosted tools ran: one output item per call. Kept raw so a provider whose
// "output" is not an item list cannot break the rest of the usage parse.
type responsesOutput struct {
	Output json.RawMessage `json:"output"`
}

// webSearchCalls counts the web_search_call items of a Responses object's
// output that searched: OpenAI bills those, not the items that opened a found
// page or looked for a word in it.
func (r responsesOutput) webSearchCalls() int64 {
	if len(r.Output) == 0 || r.Output[0] != '[' {
		return 0
	}
	var items []struct {
		Type   string `json:"type"`
		Action struct {
			Type string `json:"type"`
		} `json:"action"`
	}
	if json.Unmarshal(r.Output, &items) != nil {
		return 0
	}
	var n int64
	for _, item := range items {
		if item.Type == "web_search_call" && item.Action.Type != "open_page" && item.Action.Type != "find_in_page" {
			n++
		}
	}
	return n
}

// looseString is a JSON string field that reads anything else as "" rather
// than failing the whole document (a provider echoing an unexpected type
// must not cost the request its usage).
type looseString string

// UnmarshalJSON implements json.Unmarshaler.
func (s *looseString) UnmarshalJSON(b []byte) error {
	var v string
	if json.Unmarshal(b, &v) == nil {
		*s = looseString(v)
	}
	return nil
}

// setSearches records n hosted web searches the response reports.
func (u *Usage) setSearches(n int64) {
	if n <= 0 {
		return
	}
	if u.ToolCalls == nil {
		u.ToolCalls = map[string]int64{}
	}
	if n > u.ToolCalls[ToolWebSearch] {
		u.ToolCalls[ToolWebSearch] = n
	}
}

// searchesSeen counts the web searches a stream shows as finished, one by one.
// The provider's own count comes with its last event and is used when it
// came; a stream that was cut has only these.
type searchesSeen map[string]bool

// item takes in a Responses API event: a finished web_search_call that
// searched. A failed one is not billed.
func (s *searchesSeen) item(payload []byte) {
	if !bytes.Contains(payload, []byte(`"web_search_call"`)) {
		return
	}
	var ev struct {
		Type  string          `json:"type"`
		Index int             `json:"output_index"`
		Item  json.RawMessage `json:"item"`
	}
	if json.Unmarshal(payload, &ev) != nil || ev.Type != "response.output_item.done" {
		return
	}
	var item struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if json.Unmarshal(ev.Item, &item) != nil || item.Status == "failed" {
		return
	}
	one := responsesOutput{Output: append(append([]byte{'['}, ev.Item...), ']')}
	if one.webSearchCalls() == 1 {
		s.add(firstNonEmptyStr(item.ID, strconv.Itoa(ev.Index)))
	}
}

func (s *searchesSeen) add(id string) {
	if *s == nil {
		*s = searchesSeen{}
	}
	(*s)[id] = true
}

// apply returns u with the searches seen when it has no count of its own.
// fee is what one costs when the adapter knows it (0: priced by the proxy).
func (s searchesSeen) apply(u Usage, fee int64) Usage {
	n := int64(len(s))
	if n == 0 || u.ToolCalls[ToolWebSearch] > 0 {
		return u
	}
	u.ToolCalls = maps.Clone(u.ToolCalls) // the collector's own
	u.setSearches(n)
	u.ToolFeeNano = n * fee
	return u
}

// ToolWebSearch is the Usage.ToolCalls key of hosted web searches (and
// Gemini grounding queries): the count price_ksearch_nanousd lines bill.
const ToolWebSearch = "web_search"
