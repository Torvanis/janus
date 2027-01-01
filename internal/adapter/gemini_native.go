package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Gemini built-in tools through the native API.
//
// Google's OpenAI-compatible endpoint refuses every built-in tool (live:
// "Unknown name google_search at tools[0]", the same for extra_body and
// web_search_options). A chat completion that asks for one of them —
// {"type":"web_search"} → google_search, {"type":"web_fetch"} → url_context,
// {"type":"code_execution"} → code_execution — is therefore sent to the
// native :streamGenerateContent / :generateContent endpoint, translated
// both ways here. Requests without built-in tools keep the compatible
// endpoint unchanged.
//
// The reply comes back as an OpenAI chat completion with the same Janus
// extensions the other providers use: janus_activity (searches, page reads,
// code runs) and url_citation annotations from groundingMetadata.

var geminiBuiltins = map[string]string{
	"web_search":     "google_search",
	"web_fetch":      "url_context",
	"code_execution": "code_execution",
}

// GeminiHostedTools are the generic hosted tools Gemini runs.
func GeminiHostedTools() map[string]bool {
	return map[string]bool{"web_search": true, "web_fetch": true, "code_execution": true}
}

// Google bills grounded search per query on Gemini 3+: $14 per 1,000 after a
// monthly free allowance Janus cannot see, so the list price is metered.
const geminiSearchFeeNano = 14_000_000

// geminiNativeRequest reports a chat completion that must use the native
// API (it asks for a built-in tool).
func geminiNativeRequest(req *Request) bool {
	if isChatCompletions(req) && MusicModel(req.Model) {
		// Lyria answers with audio, which Google's OpenAI-compatible
		// endpoint cannot return (400 "Unhandled generated data mime type:
		// audio/mpeg"); the native API returns it as inlineData.
		return true
	}
	if isChatCompletions(req) && (bytes.Contains(req.Body, []byte(`"video_url"`)) || bytes.Contains(req.Body, []byte(`"input_audio"`))) &&
		geminiMediaParts(req.Body) {
		// Sound and video parts: the OpenAI-compatible endpoint has no
		// video part, so both go to the native API as inlineData.
		return true
	}
	if !isChatCompletions(req) || !bytes.Contains(req.Body, []byte(`"tools"`)) {
		return false
	}
	for _, t := range HostedTools(req.Body) {
		if _, ok := geminiBuiltins[t]; ok {
			return true
		}
	}
	return false
}

// geminiNativeURL is base's host + /v1beta/models/<model>:<method>.
// MusicModel reports Google's Lyria music models (not the realtime one).
// It is the one rule for "this model makes songs": the Gemini adapter
// routes them to the native API, Chat offers them to create_music, media
// quotas and Family controls count them as music, and the proxy gives
// their calls the media first-byte wait (a track is silent until done).
func MusicModel(model string) bool {
	n := strings.ToLower(model)
	if i := strings.LastIndex(n, "/"); i >= 0 {
		n = n[i+1:]
	}
	return strings.HasPrefix(n, "lyria") && !strings.Contains(n, "realtime")
}

func geminiNativeURL(base, model string, stream bool) string {
	u, err := url.Parse(geminiBase(base))
	if err != nil || u.Host == "" {
		return ""
	}
	method := "generateContent"
	q := ""
	if stream {
		method, q = "streamGenerateContent", "?alt=sse"
	}
	return u.Scheme + "://" + u.Host + "/v1beta/models/" + url.PathEscape(model) + ":" + method + q
}

// chatToGeminiNative translates a chat completion body into a native
// generateContent body for model.
func chatToGeminiNative(body []byte, model string) ([]byte, error) {
	var in struct {
		Messages []struct {
			Role       string            `json:"role"`
			Content    json.RawMessage   `json:"content"`
			ToolCalls  []json.RawMessage `json:"tool_calls"`
			ToolCallID string            `json:"tool_call_id"`
			Name       string            `json:"name"`
		} `json:"messages"`
		Tools           []json.RawMessage `json:"tools"`
		Temperature     *float64          `json:"temperature"`
		TopP            *float64          `json:"top_p"`
		MaxTokens       *int64            `json:"max_tokens"`
		MaxCompletion   *int64            `json:"max_completion_tokens"`
		Stop            json.RawMessage   `json:"stop"`
		ReasoningEffort string            `json:"reasoning_effort"`
		ToolChoice      json.RawMessage   `json:"tool_choice"`
		ResponseFormat  json.RawMessage   `json:"response_format"`
		Seed            *int64            `json:"seed"`
		N               *int              `json:"n"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, callerError("", fmt.Errorf("parse chat request: %w", err))
	}
	if in.N != nil && *in.N > 1 {
		// Google has candidateCount, but the reply is translated as one
		// answer: several would run into each other.
		return nil, callerError("n", fmt.Errorf("n=%d is not supported with sound, video, music or a built-in tool on Gemini; request one completion at a time", *in.N))
	}
	var system []string
	var contents []map[string]any
	callNames := map[string]string{}
	for i, m := range in.Messages {
		switch m.Role {
		case "system", "developer":
			if t := chatText(m.Content); t != "" {
				system = append(system, t)
			}
		case "user", "assistant":
			role := "user"
			if m.Role == "assistant" {
				role = "model"
			}
			parts, err := geminiParts(m.Content)
			if err != nil {
				return nil, callerError("messages", fmt.Errorf("messages[%d]: %w", i, err))
			}
			for _, raw := range m.ToolCalls {
				var tc struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				}
				if json.Unmarshal(raw, &tc) != nil {
					continue
				}
				callNames[tc.ID] = tc.Function.Name
				args, err := callArguments(tc.Function.Arguments)
				if err != nil {
					args = json.RawMessage("{}")
				}
				parts = append(parts, map[string]any{"functionCall": map[string]any{"name": tc.Function.Name, "args": args},
					"thoughtSignature": geminiSignatureFor(tc.ID)})
			}
			if len(parts) > 0 {
				contents = append(contents, map[string]any{"role": role, "parts": parts})
			}
		case "tool":
			name := callNames[m.ToolCallID]
			if name == "" {
				name = m.Name
			}
			contents = append(contents, map[string]any{"role": "user", "parts": []any{map[string]any{
				"functionResponse": map[string]any{"name": name, "response": map[string]any{"result": chatText(m.Content)}}}}})
		}
	}
	out := map[string]any{"contents": contents}
	if len(system) > 0 {
		out["systemInstruction"] = map[string]any{"parts": []any{map[string]any{"text": strings.Join(system, "\n\n")}}}
	}
	var tools []any
	var funcs []any
	// Google refuses sound and video next to code execution (400 "The
	// mime type: audio/mp3 is not supported for code execution"), so a
	// request carrying either goes without that one tool.
	media := geminiMediaParts(body)
	for _, raw := range in.Tools {
		var t struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		}
		if json.Unmarshal(raw, &t) != nil {
			continue
		}
		if native, ok := geminiBuiltins[genericHostedType(t.Type)]; ok {
			if media && native == "code_execution" {
				continue
			}
			tools = append(tools, map[string]any{native: map[string]any{}})
			continue
		}
		if t.Type == "function" && t.Function.Name != "" {
			f := map[string]any{"name": t.Function.Name, "description": t.Function.Description}
			if len(t.Function.Parameters) > 0 && string(t.Function.Parameters) != "null" {
				f["parametersJsonSchema"] = t.Function.Parameters
			}
			funcs = append(funcs, f)
		}
	}
	if len(funcs) > 0 {
		tools = append(tools, map[string]any{"functionDeclarations": funcs})
		if len(tools) > 1 {
			// Built-in tools alongside functions: Google requires this flag
			// (400 without it).
			out["toolConfig"] = map[string]any{"includeServerSideToolInvocations": true}
		}
	}
	calling, callTools, err := geminiToolChoice(in.ToolChoice, len(funcs) > 0)
	if err != nil {
		return nil, callerError("tool_choice", err)
	}
	if !callTools {
		// tool_choice "none" also covers the tools Google runs itself, which
		// functionCallingConfig does not govern: leave every tool out.
		tools = nil
		delete(out, "toolConfig")
	}
	if len(tools) > 0 {
		out["tools"] = tools
		if calling != nil {
			cfg, _ := out["toolConfig"].(map[string]any)
			if cfg == nil {
				cfg = map[string]any{}
			}
			cfg["functionCallingConfig"] = calling
			out["toolConfig"] = cfg
		}
	}
	gen := map[string]any{}
	if err := geminiResponseFormat(gen, in.ResponseFormat); err != nil {
		return nil, callerError("response_format", err)
	}
	if in.Seed != nil {
		gen["seed"] = *in.Seed
	}
	if in.Temperature != nil {
		gen["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		gen["topP"] = *in.TopP
	}
	if in.MaxCompletion != nil {
		gen["maxOutputTokens"] = *in.MaxCompletion
	} else if in.MaxTokens != nil {
		gen["maxOutputTokens"] = *in.MaxTokens
	}
	if stops := stopSequences(in.Stop); len(stops) > 0 {
		gen["stopSequences"] = stops
	}
	switch in.ReasoningEffort {
	case "minimal", "low", "medium", "high", "xhigh":
		if budget, ok := geminiThinkingBudget(model, in.ReasoningEffort); ok {
			gen["thinkingConfig"] = map[string]any{"thinkingBudget": budget, "includeThoughts": true}
		} else if in.ReasoningEffort != "xhigh" {
			gen["thinkingConfig"] = map[string]any{"thinkingLevel": in.ReasoningEffort, "includeThoughts": true}
		} else {
			gen["thinkingConfig"] = map[string]any{"includeThoughts": true}
		}
	case "none":
		// No thinking. A budget of 0 turns it off where the model can
		// (2.5 Flash, 4) and gives the least thinking where it cannot
		// (3.x Flash thinks as at "low"); every model tried accepts it.
		// thinkingLevel "minimal" is refused by most models.
		gen["thinkingConfig"] = map[string]any{"thinkingBudget": 0, "includeThoughts": true}
	default:
		gen["thinkingConfig"] = map[string]any{"includeThoughts": true}
	}
	out["generationConfig"] = gen
	return json.Marshal(out)
}

// geminiToolChoice maps OpenAI's tool_choice onto Google's
// functionCallingConfig (nil: Google's own default, which is "auto").
// callTools is false for "none". The config governs function tools only, so
// a choice that forces a call needs one.
func geminiToolChoice(raw json.RawMessage, hasFunctions bool) (config map[string]any, callTools bool, err error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true, nil
	}
	var mode string
	if json.Unmarshal(raw, &mode) == nil {
		switch mode {
		case "auto":
			return nil, true, nil
		case "none":
			return nil, false, nil
		case "required":
			if !hasFunctions {
				return nil, false, errors.New("tool_choice \"required\" needs a function tool on Gemini; its built-in tools cannot be forced")
			}
			return map[string]any{"mode": "ANY"}, true, nil
		}
		return nil, false, fmt.Errorf("tool_choice %q is not supported", mode)
	}
	var named struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &named) != nil || named.Type != "function" || named.Function.Name == "" || !hasFunctions {
		return nil, false, errors.New("tool_choice must be auto, none, required, or one of the request's functions")
	}
	return map[string]any{"mode": "ANY", "allowedFunctionNames": []string{named.Function.Name}}, true, nil
}

// geminiResponseFormat writes OpenAI's response_format as Google's
// responseMimeType and responseJsonSchema.
func geminiResponseFormat(gen map[string]any, raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var format struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if err := json.Unmarshal(raw, &format); err != nil {
		return fmt.Errorf("parse response_format: %w", err)
	}
	switch format.Type {
	case "", "text":
		return nil
	case "json_object":
	case "json_schema":
		if len(format.JSONSchema.Schema) == 0 {
			return errors.New("response_format.json_schema.schema is required")
		}
		gen["responseJsonSchema"] = format.JSONSchema.Schema
	default:
		return fmt.Errorf("response_format type %q is not supported", format.Type)
	}
	gen["responseMimeType"] = "application/json"
	return nil
}

// geminiThinkingBudget is the native thinkingBudget for a reasoning effort
// on a model that takes a budget and refuses thinkingLevel: the Gemini 2.x
// family (live, gemini-2.5-flash: 400 "Thinking level is not supported for
// this model." for any level). The values are the ones Google documents for
// its OpenAI-compatible route (ai.google.dev/gemini-api/docs/openai,
// "Thinking": minimal and low 1,024, medium 8,192, high 24,576), so an effort
// a model was measured to take on that route means the same on this one.
// xhigh, which that route also answers on 2.5, gets the high budget. Later
// families take thinkingLevel (ok=false).
func geminiThinkingBudget(model, effort string) (int, bool) {
	n := strings.ToLower(model)
	if i := strings.LastIndex(n, "/"); i >= 0 {
		n = n[i+1:]
	}
	if !strings.HasPrefix(n, "gemini-2.") && !strings.HasPrefix(n, "gemini-2-") {
		return 0, false
	}
	switch effort {
	case "minimal", "low":
		return 1024, true
	case "medium":
		return 8192, true
	case "high", "xhigh":
		return 24576, true
	}
	return 0, false
}

// chatText is a message content's text (string or text parts).
func chatText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// geminiParts converts chat content to parts: text, images, sound, video and
// files. A part Google cannot be given is an error, never left out.
func geminiParts(raw json.RawMessage) ([]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "" {
			return nil, nil
		}
		return []any{map[string]any{"text": s}}, nil
	}
	var parts []struct {
		Type       string        `json:"type"`
		Text       string        `json:"text"`
		ImageURL   geminiLinkRef `json:"image_url"`
		VideoURL   geminiLinkRef `json:"video_url"`
		InputAudio struct {
			Data   string `json:"data"`
			Format string `json:"format"`
		} `json:"input_audio"`
		File struct {
			FileData string `json:"file_data"`
		} `json:"file"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, errors.New("content must be a string or an array of content parts")
	}
	var out []any
	for i, p := range parts {
		switch p.Type {
		case "text":
			if p.Text != "" {
				out = append(out, map[string]any{"text": p.Text})
			}
		case "image_url", "video_url":
			u := string(p.ImageURL)
			if p.Type == "video_url" {
				u = string(p.VideoURL)
			}
			part, err := geminiLinkPart(u)
			if err != nil {
				return nil, fmt.Errorf("content[%d]: %s: %w", i, p.Type, err)
			}
			out = append(out, part)
		case "input_audio":
			if p.InputAudio.Data != "" {
				out = append(out, map[string]any{"inlineData": map[string]any{"mimeType": geminiAudioMIME(p.InputAudio.Format), "data": p.InputAudio.Data}})
			}
		case "file":
			mime, data, ok := parseDataURL(p.File.FileData)
			if !ok {
				return nil, fmt.Errorf("content[%d]: a file part must carry file_data as a base64 data URL", i)
			}
			out = append(out, map[string]any{"inlineData": map[string]any{"mimeType": mime, "data": data}})
		case "refusal":
			// OpenAI's note on an earlier answer; nothing to replay.
		default:
			return nil, fmt.Errorf("content[%d]: part type %q is not supported", i, p.Type)
		}
	}
	return out, nil
}

// geminiLinkRef is an image_url or video_url: {"url": …}, or just the link.
type geminiLinkRef string

func (l *geminiLinkRef) UnmarshalJSON(raw []byte) error {
	var link string
	if json.Unmarshal(raw, &link) == nil {
		*l = geminiLinkRef(link)
		return nil
	}
	var ref struct {
		URL string `json:"url"`
	}
	err := json.Unmarshal(raw, &ref)
	*l = geminiLinkRef(ref.URL)
	return err
}

// geminiLinkPart is a picture or video given as a data URL (sent inline) or
// as a web link, which Google fetches itself (fileData; "External HTTP /
// Signed URLs", ai.google.dev/gemini-api/docs/file-input-methods).
func geminiLinkPart(link string) (map[string]any, error) {
	if mime, data, ok := strings.Cut(strings.TrimPrefix(link, "data:"), ";base64,"); ok && strings.HasPrefix(link, "data:") {
		return map[string]any{"inlineData": map[string]any{"mimeType": mime, "data": data}}, nil
	}
	u, err := url.Parse(link)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("send a web link or a base64 data URL")
	}
	file := map[string]any{"fileUri": link}
	if mime := geminiLinkMIME[strings.ToLower(path.Ext(u.Path))]; mime != "" {
		file["mimeType"] = mime
	}
	return map[string]any{"fileData": file}, nil
}

// geminiLinkMIME is the type of a linked file by its extension. A link
// without a known one goes without a type (Google calls the field optional).
var geminiLinkMIME = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".bmp": "image/bmp",
	".mp4": "video/mp4", ".mpeg": "video/mpeg", ".mpg": "video/mpg", ".mov": "video/quicktime", ".webm": "video/webm",
	".avi": "video/avi", ".wmv": "video/wmv", ".flv": "video/x-flv", ".3gp": "video/3gpp",
}

// geminiAudioMIME is the MIME type of an input_audio format.
func geminiAudioMIME(format string) string {
	switch strings.ToLower(format) {
	case "mp3":
		return "audio/mp3"
	case "wav":
		return "audio/wav"
	case "m4a", "mp4", "aac":
		return "audio/aac"
	case "ogg", "opus":
		return "audio/ogg"
	case "flac":
		return "audio/flac"
	}
	return "audio/" + format
}

// geminiMediaParts reports a chat request whose messages carry a sound or
// video part (not just the words in some text).
func geminiMediaParts(body []byte) bool {
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return false
	}
	for _, m := range req.Messages {
		var parts []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, p := range parts {
			if p.Type == "video_url" || p.Type == "input_audio" {
				return true
			}
		}
	}
	return false
}

func geminiSignatureFor(id string) string {
	if sig, ok := geminiSignatures.Get(id); ok {
		return sig
	}
	return geminiSignatureSkip
}

// --- response ---------------------------------------------------------

type geminiNativeResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text             string `json:"text"`
				Thought          bool   `json:"thought"`
				ThoughtSignature string `json:"thoughtSignature"`
				FunctionCall     *struct {
					Name string          `json:"name"`
					Args json.RawMessage `json:"args"`
				} `json:"functionCall"`
				ExecutableCode *struct {
					Language string `json:"language"`
					Code     string `json:"code"`
				} `json:"executableCode"`
				CodeExecutionResult *struct {
					Outcome string `json:"outcome"`
					Output  string `json:"output"`
				} `json:"codeExecutionResult"`
				InlineData *struct {
					MIMEType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
				// A tool Google runs, and its answer: sent when functions
				// are offered beside it (includeServerSideToolInvocations).
				ToolCall     *geminiToolStep `json:"toolCall"`
				ToolResponse *geminiToolStep `json:"toolResponse"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason       string           `json:"finishReason"`
		FinishMessage      string           `json:"finishMessage"`
		GroundingMetadata  *geminiGrounding `json:"groundingMetadata"`
		URLContextMetadata *struct {
			URLMetadata []struct {
				RetrievedURL string `json:"retrievedUrl"`
				Status       string `json:"urlRetrievalStatus"`
			} `json:"urlMetadata"`
		} `json:"urlContextMetadata"`
	} `json:"candidates"`
	UsageMetadata *struct {
		PromptTokenCount        int64 `json:"promptTokenCount"`
		CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
		CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
		ToolUsePromptTokenCount int64 `json:"toolUsePromptTokenCount"`
		// The audio, image and video parts of the counts above.
		geminiModalityDetails
	} `json:"usageMetadata"`
	// PromptFeedback says why Google refused the prompt outright (no
	// candidates at all): blockReason PROHIBITED_CONTENT, SAFETY, …
	PromptFeedback *struct {
		BlockReason        string `json:"blockReason"`
		BlockReasonMessage string `json:"blockReasonMessage"`
	} `json:"promptFeedback"`
	ModelVersion string          `json:"modelVersion"`
	ResponseID   string          `json:"responseId"`
	Error        json.RawMessage `json:"error"`
}

type geminiToolStep struct {
	ID       string `json:"id"`
	ToolType string `json:"toolType"`
	Args     struct {
		Queries []string `json:"queries"`
	} `json:"args"`
}

// geminiFilterReasons are the finish and block reasons that mean Google's
// content filter stopped the request.
var geminiFilterReasons = map[string]bool{
	"SAFETY": true, "RECITATION": true, "BLOCKLIST": true, "PROHIBITED_CONTENT": true, "SPII": true,
	"IMAGE_SAFETY": true, "IMAGE_PROHIBITED_CONTENT": true, "IMAGE_RECITATION": true,
}

// geminiRefusal is the plain sentence a caller (and Janus Chat) shows when
// Google's filter blocked a prompt or stopped a reply: OpenAI's
// message.refusal. Empty when nothing was blocked.
func geminiRefusal(r *geminiNativeResponse) string {
	if f := r.PromptFeedback; f != nil && f.BlockReason != "" && len(r.Candidates) == 0 {
		s := "Google's content filter blocked this prompt (" + f.BlockReason + ")"
		if m := strings.TrimSpace(f.BlockReasonMessage); m != "" {
			s += ": " + strings.TrimSuffix(m, ".")
		}
		return s
	}
	for _, c := range r.Candidates {
		if geminiFilterReasons[c.FinishReason] {
			return "Google's content filter stopped the reply (" + c.FinishReason + ")"
		}
	}
	return ""
}

type geminiGrounding struct {
	WebSearchQueries []string `json:"webSearchQueries"`
	GroundingChunks  []struct {
		Web *struct {
			URI   string `json:"uri"`
			Title string `json:"title"`
		} `json:"web"`
	} `json:"groundingChunks"`
	// GroundingSupports say which part of the answer rests on which chunks.
	GroundingSupports []struct {
		Segment struct {
			// Bytes from the start of the answer, end exclusive.
			StartIndex int    `json:"startIndex"`
			EndIndex   int    `json:"endIndex"`
			Text       string `json:"text"`
		} `json:"segment"`
		GroundingChunkIndices []int `json:"groundingChunkIndices"`
	} `json:"groundingSupports"`
	// SearchEntryPoint holds Google's Search Suggestions, ready to show.
	// Google's terms require them beside a grounded answer.
	SearchEntryPoint struct {
		RenderedContent string `json:"renderedContent"`
	} `json:"searchEntryPoint"`
}

// maxSearchSuggestions bounds the Search Suggestions passed on, in bytes.
const maxSearchSuggestions = 64 << 10

// annotations are the citations of a grounded answer, said being its text so
// far: one per supported part and source, then the sources no part names.
func (g *geminiGrounding) annotations(said string) []any {
	var out []any
	named := map[int]bool{}
	for _, s := range g.GroundingSupports {
		start, end, ok := geminiSegment(said, s.Segment.StartIndex, s.Segment.EndIndex, s.Segment.Text)
		if !ok {
			continue
		}
		for _, i := range s.GroundingChunkIndices {
			if i < 0 || i >= len(g.GroundingChunks) || g.GroundingChunks[i].Web == nil || g.GroundingChunks[i].Web.URI == "" {
				continue
			}
			named[i] = true
			w := g.GroundingChunks[i].Web
			out = append(out, urlCitation(w.URI, w.Title, start, end))
		}
	}
	for i, ch := range g.GroundingChunks {
		if ch.Web != nil && ch.Web.URI != "" && !named[i] {
			out = append(out, urlCitation(ch.Web.URI, ch.Web.Title, 0, 0))
		}
	}
	return out
}

// geminiSegment turns a segment's bytes into characters of said. Google's
// offsets are checked against the text it quotes; when they do not agree the
// quoted text is looked up.
func geminiSegment(said string, start, end int, text string) (from, to int, ok bool) {
	if start < 0 || end <= start || end > len(said) || (text != "" && said[start:end] != text) {
		if text == "" {
			return 0, 0, false
		}
		if start = strings.LastIndex(said, text); start < 0 {
			return 0, 0, false
		}
		end = start + len(text)
	}
	from = utf8.RuneCountInString(said[:start])
	return from, from + utf8.RuneCountInString(said[start:end]), true
}

// geminiFinish maps native finish reasons. Only STOP is a finished answer: for
// a reason such as MALFORMED_FUNCTION_CALL Google gave up on it, and what
// arrived, if anything, is incomplete.
func geminiFinish(r string) string {
	switch r {
	case "":
		return ""
	case "STOP", "FINISH_REASON_UNSPECIFIED":
		return "stop"
	}
	if geminiFilterReasons[r] {
		return "content_filter"
	}
	return "length"
}

// geminiGaveUp says in plain words that Google ended a reply unfinished for a
// reason other than its length or its content filter, "" for any other end.
func geminiGaveUp(reason, message string) string {
	if geminiFinish(reason) != "length" || reason == "MAX_TOKENS" || reason == "CONTINUATION" {
		return ""
	}
	s := "Google ended this reply before it was finished (" + reason + ")"
	if m := strings.TrimSuffix(strings.TrimSpace(message), "."); m != "" {
		s += ": " + m
	}
	return s
}

// geminiCallsFinish is the finish reason of a reply that holds tool calls:
// tool_calls, unless the reply was cut or stopped and calls may be missing.
func geminiCallsFinish(finish string) string {
	if finish == "length" || finish == "content_filter" {
		return finish
	}
	return "tool_calls"
}

// geminiNativeDeltas renders one native response (or stream chunk) as chat
// deltas: text, reasoning, tool calls, activity, annotations. said collects
// the answer's text, which citations point into.
func geminiNativeDeltas(r *geminiNativeResponse, toolIndex *int, said *strings.Builder) (deltas []map[string]any, finish string) {
	for _, c := range r.Candidates {
		for _, p := range c.Content.Parts {
			switch {
			case p.FunctionCall != nil:
				id := fmt.Sprintf("call_%d_%d", time.Now().UnixNano(), *toolIndex)
				if p.ThoughtSignature != "" {
					geminiSignatures.Add(id, p.ThoughtSignature)
				}
				args := "{}"
				if len(p.FunctionCall.Args) > 0 {
					args = string(p.FunctionCall.Args)
				}
				deltas = append(deltas, map[string]any{"tool_calls": []any{map[string]any{"index": *toolIndex, "id": id, "type": "function",
					"function": map[string]any{"name": p.FunctionCall.Name, "arguments": args}}}})
				*toolIndex++
			case p.ExecutableCode != nil:
				d := activityDelta("code_execution", "searching", nil)
				d["janus_activity"].(map[string]any)["code"] = clip(p.ExecutableCode.Code)
				deltas = append(deltas, d)
			case p.CodeExecutionResult != nil:
				d := activityDelta("code_execution", "done", nil)
				if o := strings.TrimSpace(p.CodeExecutionResult.Output); o != "" {
					d["janus_activity"].(map[string]any)["output"] = clip(o)
				}
				deltas = append(deltas, d)
			case p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "audio/"):
				// Generated audio (Lyria): OpenAI's message.audio shape.
				format := "mp3"
				if strings.Contains(p.InlineData.MIMEType, "wav") {
					format = "wav"
				}
				deltas = append(deltas, map[string]any{"audio": map[string]any{"data": p.InlineData.Data, "format": format}})
			case p.Thought && p.Text != "":
				deltas = append(deltas, map[string]any{"reasoning_content": p.Text})
			case p.Text != "":
				said.WriteString(p.Text)
				deltas = append(deltas, map[string]any{"content": p.Text})
			}
		}
		if g := c.GroundingMetadata; g != nil {
			if len(g.WebSearchQueries) > 0 {
				a := &searchAction{Queries: g.WebSearchQueries}
				for _, ch := range g.GroundingChunks {
					if ch.Web != nil && ch.Web.URI != "" {
						a.Sources = append(a.Sources, struct {
							URL string `json:"url"`
						}{ch.Web.URI})
					}
				}
				d := activityDelta("web_search", "done", a)
				if html := g.SearchEntryPoint.RenderedContent; html != "" && len(html) <= maxSearchSuggestions {
					d["janus_activity"].(map[string]any)["search_suggestions"] = html
				}
				deltas = append(deltas, d)
			}
			if anns := g.annotations(said.String()); len(anns) > 0 {
				deltas = append(deltas, map[string]any{"annotations": anns})
			}
		}
		if u := c.URLContextMetadata; u != nil {
			for _, m := range u.URLMetadata {
				if m.RetrievedURL != "" {
					a := &searchAction{Query: m.RetrievedURL}
					deltas = append(deltas, activityDelta("web_fetch", "done", a))
				}
			}
		}
		if f := geminiFinish(c.FinishReason); f != "" {
			finish = f
		}
		if why := geminiGaveUp(c.FinishReason, c.FinishMessage); why != "" {
			deltas = append(deltas, map[string]any{"refusal": why})
		}
	}
	if refusal := geminiRefusal(r); refusal != "" {
		// Blocked by Google's filter: say so in OpenAI's refusal field
		// rather than ending with an empty, unexplained reply.
		deltas = append(deltas, map[string]any{"refusal": refusal})
		finish = "content_filter"
	}
	return deltas, finish
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 2000 {
		return s[:2000] + "…"
	}
	return s
}

// geminiNativeUsage is usage from a native response: thinking billed as
// output, plus Google's per-query search fee.
func geminiNativeUsage(r *geminiNativeResponse) (Usage, bool) {
	if r.UsageMetadata == nil {
		return Usage{}, false
	}
	m := r.UsageMetadata
	u := Usage{
		TokensIn:     m.PromptTokenCount + m.ToolUsePromptTokenCount,
		TokensOut:    m.CandidatesTokenCount + m.ThoughtsTokenCount,
		TokensCached: m.CachedContentTokenCount,
		Reported:     m.PromptTokenCount > 0 || m.CandidatesTokenCount > 0,
	}
	if m.ThoughtsTokenCount > 0 {
		u.HiddenReasoning = true
	}
	if u.Reported {
		m.geminiModalityDetails.apply(&u)
	}
	var queries int64
	for _, c := range r.Candidates {
		if c.GroundingMetadata != nil {
			for _, q := range c.GroundingMetadata.WebSearchQueries {
				if strings.TrimSpace(q) != "" {
					queries++
				}
			}
		}
		if c.FinishReason != "" {
			u.FinishReason = c.FinishReason
		}
	}
	if f := r.PromptFeedback; f != nil && f.BlockReason != "" && len(r.Candidates) == 0 {
		u.FinishReason = f.BlockReason
	}
	if queries > 0 {
		u.ToolCalls = map[string]int64{ToolWebSearch: queries}
		u.ToolFeeNano = queries * geminiSearchFeeNano
	}
	return u, u.Reported
}

// geminiNativeCompletion renders a whole native response as a chat
// completion.
func geminiNativeCompletion(body []byte, model string) ([]byte, error) {
	var r geminiNativeResponse
	if err := json.Unmarshal(body, &r); err != nil || len(r.Error) > 0 {
		return body, nil
	}
	idx := 0
	var said strings.Builder
	deltas, finish := geminiNativeDeltas(&r, &idx, &said)
	msg := map[string]any{"role": "assistant"}
	var text, reasoning, refusal strings.Builder
	var calls, anns, acts []any
	for _, d := range deltas {
		if v, ok := d["content"].(string); ok {
			text.WriteString(v)
		}
		if v, ok := d["refusal"].(string); ok {
			refusal.WriteString(v)
		}
		if v, ok := d["reasoning_content"].(string); ok {
			reasoning.WriteString(v)
		}
		if v, ok := d["tool_calls"].([]any); ok {
			for _, c := range v {
				cm := c.(map[string]any)
				delete(cm, "index")
				calls = append(calls, cm)
			}
		}
		if v, ok := d["annotations"].([]any); ok {
			anns = append(anns, v...)
		}
		if v, ok := d["janus_activity"]; ok {
			acts = append(acts, v)
		}
		if v, ok := d["audio"]; ok {
			msg["audio"] = v
		}
	}
	msg["content"] = text.String()
	if refusal.Len() > 0 {
		msg["refusal"] = refusal.String()
	}
	if reasoning.Len() > 0 {
		msg["reasoning_content"] = reasoning.String()
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
		finish = geminiCallsFinish(finish)
	}
	if len(anns) > 0 {
		msg["annotations"] = anns
	}
	if len(acts) > 0 {
		msg["janus_activities"] = acts
	}
	if finish == "" {
		finish = "stop"
	}
	out := map[string]any{"id": firstNonEmptyStr(r.ResponseID, "chatcmpl-gemini"), "object": "chat.completion", "created": time.Now().Unix(),
		"model": firstNonEmptyStr(r.ModelVersion, model), "choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}}}
	if u, ok := geminiNativeUsage(&r); ok {
		out["usage"] = map[string]any{"prompt_tokens": u.TokensIn, "completion_tokens": u.TokensOut, "total_tokens": u.TokensIn + u.TokensOut}
	}
	return json.Marshal(out)
}

// geminiNativeStream translates native SSE chunks into chat chunks.
type geminiNativeStream struct {
	model   string
	id      string
	created int64
	tools   int
	finish  string
	usage   *Usage
	started bool
	done    atomic.Bool
	// raw: the upstream answered with a non-SSE (error) body.
	raw bool
	// said is the answer's text so far.
	said strings.Builder
}

func (t *geminiNativeStream) chunk(delta map[string]any, finish *string, usage map[string]any) []byte {
	ch := map[string]any{"index": 0, "delta": delta, "finish_reason": nil}
	if finish != nil {
		ch["finish_reason"] = *finish
	}
	out := map[string]any{"id": t.id, "object": "chat.completion.chunk", "created": t.created, "model": t.model, "choices": []any{ch}}
	if usage != nil {
		out["choices"] = []any{}
		out["usage"] = usage
	}
	b, _ := json.Marshal(out)
	return append(append([]byte("data: "), b...), '\n', '\n')
}

func (t *geminiNativeStream) TransformStreamLine(line []byte) ([]byte, error) {
	payload, ok := sseData(line)
	if !ok {
		if len(bytes.TrimSpace(line)) == 0 {
			if t.raw {
				return line, nil
			}
			return nil, nil
		}
		// Not SSE: an error body answering the stream (Google pretty-
		// prints it over many lines). Relay it unchanged, and do not close
		// it as if it were a finished stream.
		t.raw = true
		return line, nil
	}
	if bytes.Equal(payload, []byte("[DONE]")) {
		return t.end(), nil
	}
	var r geminiNativeResponse
	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, fmt.Errorf("parse Gemini stream chunk: %w", err)
	}
	if len(r.Error) > 0 {
		return append(append([]byte(`data: {"error":`), r.Error...), '}', '\n', '\n'), nil
	}
	var out []byte
	if !t.started {
		t.started = true
		t.id = firstNonEmptyStr(r.ResponseID, fmt.Sprintf("chatcmpl-gemini-%d", time.Now().UnixNano()))
		t.created = time.Now().Unix()
		if r.ModelVersion != "" {
			t.model = r.ModelVersion
		}
		out = append(out, t.chunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)...)
	}
	deltas, finish := geminiNativeDeltas(&r, &t.tools, &t.said)
	for _, d := range deltas {
		out = append(out, t.chunk(d, nil, nil)...)
	}
	if finish != "" {
		t.finish = finish
	}
	if u, ok := geminiNativeUsage(&r); ok {
		t.usage = &u
	}
	return out, nil
}

// end emits the finish, usage and [DONE] once (Gemini's SSE has no [DONE]:
// the proxy calls Flush at end of stream).
func (t *geminiNativeStream) end() []byte {
	if t.done.Swap(true) || t.raw || !t.started {
		return nil
	}
	finish := t.finish
	if t.tools > 0 {
		finish = geminiCallsFinish(finish)
	}
	if finish == "" {
		finish = "stop"
	}
	out := t.chunk(map[string]any{}, &finish, nil)
	if t.usage != nil {
		out = append(out, t.chunk(nil, nil, map[string]any{"prompt_tokens": t.usage.TokensIn, "completion_tokens": t.usage.TokensOut,
			"total_tokens": t.usage.TokensIn + t.usage.TokensOut})...)
	}
	return append(out, []byte("data: [DONE]\n\n")...)
}

// FinishStream ends the stream when the upstream closes (no [DONE]). Google's
// last chunk carries a finishReason; without one the answer was cut short and
// must not be closed as if it were complete.
func (t *geminiNativeStream) FinishStream() []byte {
	if t.finish == "" {
		return nil
	}
	return t.end()
}

// geminiNativeCollector meters native stream chunks: token counts from
// the latest usageMetadata; search queries summed over the chunks that
// carry grounding metadata (each query is billed once). That metadata comes
// at the end of an answer, so a stream that was cut is counted by the searches
// it showed as well: a search step's queries once its response is there.
type geminiNativeCollector struct {
	usage   Usage
	queries searchesSeen
	asked   map[string][]string // queries of the search steps, by step
	ran     searchesSeen
}

func (c *geminiNativeCollector) Feed(line []byte) {
	payload, ok := sseData(line)
	if !ok {
		return
	}
	var r geminiNativeResponse
	if json.Unmarshal(payload, &r) != nil {
		return
	}
	if r.UsageMetadata != nil {
		if u, ok := geminiNativeUsage(&geminiNativeResponse{UsageMetadata: r.UsageMetadata}); ok {
			c.usage.MergeStream(u)
		}
	}
	for _, cand := range r.Candidates {
		if cand.FinishReason != "" {
			c.usage.FinishReason = cand.FinishReason
		}
		if g := cand.GroundingMetadata; g != nil {
			for _, q := range g.WebSearchQueries {
				if q = strings.TrimSpace(q); q != "" {
					c.queries.add(q)
				}
			}
		}
		for _, p := range cand.Content.Parts {
			if t := p.ToolCall; t != nil && strings.HasPrefix(t.ToolType, "GOOGLE_SEARCH") {
				if c.asked == nil {
					c.asked = map[string][]string{}
				}
				c.asked[t.ID] = t.Args.Queries
			}
			if t := p.ToolResponse; t != nil {
				for _, q := range c.asked[t.ID] {
					if q = strings.TrimSpace(q); q != "" {
						c.ran.add(q)
					}
				}
			}
		}
	}
}

func (c *geminiNativeCollector) Usage() Usage {
	seen := c.queries
	if c.usage.FinishReason == "" || len(seen) == 0 {
		seen = maps.Clone(seen)
		for q := range c.ran {
			seen.add(q)
		}
	}
	return seen.apply(c.usage, geminiSearchFeeNano)
}

// geminiNativeHeaders authenticates a native request.
func geminiNativeHeaders(src http.Header, key string) http.Header {
	h := cloneHeader(src)
	h.Del("Authorization")
	if key != "" {
		h.Set("x-goog-api-key", key)
	}
	h.Set("Content-Type", "application/json")
	return h
}
