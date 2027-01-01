package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
)

// Inbound native Gemini API (Gemini CLI, the google-genai SDKs).
//
// A caller that speaks Google's Generative Language API sends
// POST /v1beta/models/<model>:generateContent (or :streamGenerateContent,
// :countTokens). Janus resolves <model> through the normal catalog. Two
// ways to serve it:
//
//   - The model lives on a "gemini" upstream: the body is relayed natively
//     (Gemini.Prepare, the native branch), byte for byte, and metered from
//     usageMetadata. Nothing is translated, so thought signatures, thinking
//     settings and every native field reach Google unchanged.
//   - The model lives anywhere else: GeminiFront wraps that upstream's
//     adapter. The Gemini body is translated to an OpenAI chat completion,
//     the inner adapter does the rest (Anthropic, Bedrock, Codex translate
//     further), and the chat reply is translated back to a Gemini
//     GenerateContentResponse, streamed or not.

// Gemini API methods Janus serves on /v1beta/models/<model>:<method>.
const (
	GeminiGenerate       = "generateContent"
	GeminiStreamGenerate = "streamGenerateContent"
	GeminiCountTokens    = "countTokens"
)

// ParseGeminiPath splits a native Gemini path
// (/v1beta/models/<model>:<method>, also /v1alpha) into the model and the
// method. ok is false for any other path, including unknown methods.
func ParseGeminiPath(p string) (model, method string, ok bool) {
	var rest string
	switch {
	case strings.HasPrefix(p, "/v1beta/models/"):
		rest = strings.TrimPrefix(p, "/v1beta/models/")
	case strings.HasPrefix(p, "/v1alpha/models/"):
		rest = strings.TrimPrefix(p, "/v1alpha/models/")
	default:
		return "", "", false
	}
	i := strings.LastIndex(rest, ":")
	if i <= 0 {
		return "", "", false
	}
	model, method = rest[:i], rest[i+1:]
	switch method {
	case GeminiGenerate, GeminiStreamGenerate, GeminiCountTokens:
	default:
		return "", "", false
	}
	if m, err := url.PathUnescape(model); err == nil {
		model = m
	}
	return model, method, model != ""
}

// isGeminiNativeCall reports a request that arrived on the native Gemini API.
func isGeminiNativeCall(req *Request) bool {
	if req == nil {
		return false
	}
	_, _, ok := ParseGeminiPath(req.Path)
	return ok
}

// geminiNativeCallURL is the upstream URL of a native call: the upstream's
// host, /v1beta/models/<model>:<method>, and ?alt=sse for a stream (Janus
// always streams SSE from Google; a caller that asked for the JSON-array
// stream is answered in that shape by the gateway).
func geminiNativeCallURL(base, model, method string) string {
	u, err := url.Parse(geminiBase(base))
	if err != nil || u.Host == "" {
		return ""
	}
	q := ""
	if method == GeminiStreamGenerate {
		q = "?alt=sse"
	}
	return u.Scheme + "://" + u.Host + "/v1beta/models/" + url.PathEscape(model) + ":" + method + q
}

// ServesGeminiNatively reports whether an upstream of this adapter type
// takes native Gemini requests as they are (no translation).
func ServesGeminiNatively(adapterType string) bool { return adapterType == "gemini" }

// ForGeminiNative returns the adapter that serves a native Gemini call on an
// upstream of adapter a: a itself for a Gemini upstream, otherwise a
// translating wrapper around a. The wrapper keeps per-request state, so a
// new one is made for every request.
func ForGeminiNative(a Adapter) Adapter {
	if ServesGeminiNatively(a.Type()) {
		return a
	}
	return &GeminiFront{inner: a}
}

// GeminiFront serves a native Gemini call through an adapter that takes
// OpenAI chat completions.
type GeminiFront struct {
	inner Adapter
	// chatReq is the translated request handed to the inner adapter; the
	// response side hands it back so the inner adapter recognizes its own
	// translation.
	chatReq *Request
}

// Type is the inner adapter's type (what the upstream row stores).
func (g *GeminiFront) Type() string { return g.inner.Type() }

// Discover is the inner adapter's.
func (g *GeminiFront) Discover(ctx context.Context, up Upstream, client *http.Client) ([]DiscoveredModel, error) {
	return g.inner.Discover(ctx, up, client)
}

// Validate reports a Gemini body that cannot be served by a non-Gemini
// model (a Google built-in tool, an unsupported part), so the gateway can
// refuse it as the caller's error before anything is sent.
func (g *GeminiFront) Validate(body []byte) error {
	_, err := GeminiToChat(body, "m", false, g.inner.Type())
	return err
}

func (g *GeminiFront) chat(req *Request) (*Request, error) {
	if g.chatReq != nil {
		return g.chatReq, nil
	}
	_, method, _ := ParseGeminiPath(req.Path)
	body, err := GeminiToChat(req.Body, req.Model, method == GeminiStreamGenerate, g.inner.Type())
	if err != nil {
		return nil, err
	}
	r := *req
	r.Path = "/v1/chat/completions"
	r.Body = body
	r.Streaming = method == GeminiStreamGenerate
	r.Header = req.Header.Clone()
	if r.Header == nil {
		r.Header = http.Header{}
	}
	r.Header.Set("Content-Type", "application/json")
	g.chatReq = &r
	return g.chatReq, nil
}

// Prepare translates the Gemini body to a chat completion and lets the
// inner adapter prepare that.
func (g *GeminiFront) Prepare(up Upstream, req *Request) (*Prepared, error) {
	cr, err := g.chat(req)
	if err != nil {
		return nil, err
	}
	return g.inner.Prepare(up, cr)
}

// ExtractUsage reads the provider's own body (the inner adapter's rules).
func (g *GeminiFront) ExtractUsage(body []byte) (Usage, bool) { return g.inner.ExtractUsage(body) }

// NewStreamCollector meters the provider's own stream.
func (g *GeminiFront) NewStreamCollector() StreamCollector { return g.inner.NewStreamCollector() }

// TransformResponse turns the inner adapter's chat completion into a
// GenerateContentResponse. Error bodies pass through unchanged (the gateway
// puts them in Google's error shape).
func (g *GeminiFront) TransformResponse(req *Request, body []byte) ([]byte, error) {
	cr, err := g.chat(req)
	if err != nil {
		return nil, err
	}
	out, err := g.inner.TransformResponse(cr, body)
	if err != nil {
		return nil, err
	}
	return ChatToGeminiResponse(out, req.Model)
}

// NewStreamTransformer chains the inner adapter's translation to chat
// chunks with the chat → Gemini stream translation.
func (g *GeminiFront) NewStreamTransformer(req *Request, h http.Header) StreamTransformer {
	cr, err := g.chat(req)
	if err != nil {
		cr = req
	}
	inner := g.inner.NewStreamTransformer(cr, h)
	if inner == nil {
		inner = PassthroughStream{}
	}
	return &geminiFrontStream{inner: inner, model: req.Model, calls: map[int]*geminiFrontCall{}}
}

// --- request: Gemini → chat -------------------------------------------------

type geminiInPart struct {
	Text             *string `json:"text"`
	Thought          bool    `json:"thought"`
	ThoughtSignature string  `json:"thoughtSignature"`
	InlineData       *struct {
		MIMEType string `json:"mimeType"`
		Data     string `json:"data"`
	} `json:"inlineData"`
	FileData *struct {
		MIMEType string `json:"mimeType"`
		FileURI  string `json:"fileUri"`
	} `json:"fileData"`
	FunctionCall *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
	FunctionResponse *struct {
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Response json.RawMessage `json:"response"`
	} `json:"functionResponse"`
	ExecutableCode *struct {
		Language string `json:"language"`
		Code     string `json:"code"`
	} `json:"executableCode"`
	CodeExecutionResult *struct {
		Outcome string `json:"outcome"`
		Output  string `json:"output"`
	} `json:"codeExecutionResult"`
}

type geminiInContent struct {
	Role  string         `json:"role"`
	Parts []geminiInPart `json:"parts"`
}

type geminiInRequest struct {
	Contents          json.RawMessage   `json:"contents"`
	SystemInstruction json.RawMessage   `json:"systemInstruction"`
	Tools             []json.RawMessage `json:"tools"`
	ToolConfig        *struct {
		FunctionCallingConfig *struct {
			Mode                 string   `json:"mode"`
			AllowedFunctionNames []string `json:"allowedFunctionNames"`
		} `json:"functionCallingConfig"`
	} `json:"toolConfig"`
	GenerationConfig *struct {
		Temperature        *float64        `json:"temperature"`
		TopP               *float64        `json:"topP"`
		MaxOutputTokens    *int64          `json:"maxOutputTokens"`
		StopSequences      []string        `json:"stopSequences"`
		CandidateCount     *int64          `json:"candidateCount"`
		PresencePenalty    *float64        `json:"presencePenalty"`
		FrequencyPenalty   *float64        `json:"frequencyPenalty"`
		Seed               *int64          `json:"seed"`
		ResponseMIMEType   string          `json:"responseMimeType"`
		ResponseSchema     json.RawMessage `json:"responseSchema"`
		ResponseJSONSchema json.RawMessage `json:"responseJsonSchema"`
	} `json:"generationConfig"`
	// countTokens may wrap a whole request.
	GenerateContentRequest json.RawMessage `json:"generateContentRequest"`
}

// geminiFields names the fields Janus reads in one object of a Gemini request,
// with the objects inside it (nil: a plain value, or one whose names are the
// caller's own, such as a call's args).
type geminiFields map[string]geminiFields

var (
	geminiPartFields = geminiFields{
		"thoughtSignature": nil, "functionCall": nil, "functionResponse": nil, "executableCode": nil, "codeExecutionResult": nil,
		"inlineData": {"mimeType": nil},
		"fileData":   {"mimeType": nil, "fileUri": nil},
	}
	geminiContentFields = geminiFields{"parts": geminiPartFields}
	geminiRequestFields = geminiFields{
		"contents": geminiContentFields, "systemInstruction": geminiContentFields,
		"tools":      {"functionDeclarations": {"parametersJsonSchema": nil}},
		"toolConfig": {"functionCallingConfig": {"allowedFunctionNames": nil}},
		"generationConfig": {
			"topP": nil, "maxOutputTokens": nil, "stopSequences": nil, "candidateCount": nil, "presencePenalty": nil,
			"frequencyPenalty": nil, "responseMimeType": nil, "responseSchema": nil, "responseJsonSchema": nil,
		},
	}
)

// camel returns raw with the snake_case spelling of these fields replaced by
// the camelCase one. Google takes both (its own REST examples write
// system_instruction and inline_data); the caller's other names and values
// are left as they are, and so is raw when it has nothing to replace.
func (f geminiFields) camel(raw json.RawMessage) json.RawMessage {
	t := bytes.TrimSpace(raw)
	if len(f) == 0 || len(t) == 0 {
		return raw
	}
	changed := false
	visit := func(fields geminiFields, v json.RawMessage) json.RawMessage {
		out := fields.camel(v)
		changed = changed || !bytes.Equal(out, v)
		return out
	}
	var value any
	switch t[0] {
	case '[':
		var list []json.RawMessage
		if json.Unmarshal(t, &list) != nil {
			return raw
		}
		for i := range list {
			list[i] = visit(f, list[i])
		}
		value = list
	case '{':
		var m map[string]json.RawMessage
		if json.Unmarshal(t, &m) != nil {
			return raw
		}
		for name, inner := range f {
			if snake := snakeCase(name); snake != name {
				if v, ok := m[snake]; ok {
					if _, both := m[name]; !both {
						m[name] = v
					}
					delete(m, snake)
					changed = true
				}
			}
			if v, ok := m[name]; ok {
				m[name] = visit(inner, v)
			}
		}
		value = m
	}
	if !changed {
		return raw
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if enc.Encode(value) != nil {
		return raw
	}
	return out.Bytes()
}

// snakeCase is a camelCase field name in snake_case.
func snakeCase(name string) string {
	var b strings.Builder
	for _, c := range name {
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('_')
			c += 'a' - 'A'
		}
		b.WriteRune(c)
	}
	return b.String()
}

// geminiContents reads contents: an array of Content, one Content, or a
// string (the SDKs' shorthand, normally expanded client-side).
func geminiContents(raw json.RawMessage) ([]geminiInContent, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	switch raw[0] {
	case '[':
		var cs []geminiInContent
		if err := json.Unmarshal(raw, &cs); err != nil {
			return nil, fmt.Errorf("contents: %v", err)
		}
		return cs, nil
	case '{':
		var c geminiInContent
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, fmt.Errorf("contents: %v", err)
		}
		return []geminiInContent{c}, nil
	case '"':
		var s string
		_ = json.Unmarshal(raw, &s)
		return []geminiInContent{{Role: "user", Parts: []geminiInPart{{Text: &s}}}}, nil
	}
	return nil, fmt.Errorf("contents must be an array of Content objects")
}

// geminiSystemText reads systemInstruction (a Content or a string).
func geminiSystemText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	var c geminiInContent
	if json.Unmarshal(raw, &c) != nil {
		return ""
	}
	var parts []string
	for _, p := range c.Parts {
		if p.Text != nil && *p.Text != "" {
			parts = append(parts, *p.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// geminiSchema makes a Gemini (OpenAPI-subset) schema a JSON schema: type
// names lower-cased ("OBJECT" → "object"); everything else kept.
func geminiSchema(raw json.RawMessage) json.RawMessage {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	var walk func(any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				if k == "type" {
					if s, ok := val.(string); ok {
						t[k] = strings.ToLower(s)
						continue
					}
				}
				t[k] = walk(val)
			}
			return t
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
			return t
		}
		return x
	}
	out, err := json.Marshal(walk(v))
	if err != nil {
		return raw
	}
	return out
}

// geminiArgsString is a functionCall's args as chat tool-call arguments.
func geminiArgsString(args json.RawMessage) string {
	a := bytes.TrimSpace(args)
	if len(a) == 0 || string(a) == "null" {
		return "{}"
	}
	return string(a)
}

// geminiResponseText is a functionResponse's response as tool-message
// content: the bare output when that is all it holds (Gemini CLI's
// {"output": "..."}), otherwise the JSON.
func geminiResponseText(resp json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(resp, &m) == nil && len(m) == 1 {
		if raw, ok := m["output"]; ok {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				return s
			}
		}
	}
	if len(bytes.TrimSpace(resp)) == 0 {
		return "{}"
	}
	return string(resp)
}

// GeminiToChat translates a native generateContent body into an OpenAI chat
// completion body for model. innerType is the serving adapter type (it picks
// the output-cap field the server takes).
func GeminiToChat(body []byte, model string, stream bool, innerType string) ([]byte, error) {
	var in geminiInRequest
	// countTokens may wrap a whole request.
	names := geminiFields{"generateContentRequest": geminiRequestFields}
	maps.Copy(names, geminiRequestFields)
	if err := json.Unmarshal(names.camel(body), &in); err != nil {
		return nil, fmt.Errorf("the request body is not a GenerateContentRequest: %v", err)
	}
	if len(in.GenerateContentRequest) > 0 && len(in.Contents) == 0 {
		if err := json.Unmarshal(in.GenerateContentRequest, &in); err != nil {
			return nil, fmt.Errorf("generateContentRequest: %v", err)
		}
	}
	contents, err := geminiContents(in.Contents)
	if err != nil {
		return nil, err
	}
	var msgs []map[string]any
	if sys := geminiSystemText(in.SystemInstruction); sys != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": sys})
	}
	// Gemini function calls need not carry ids; chat tool calls must, and
	// each tool result must name its call. Calls without an id get one
	// here, and a result without an id takes the oldest open call of the
	// same name.
	pending := map[string][]string{}
	for ci, c := range contents {
		role := c.Role
		if role == "" {
			role = "user"
		}
		var texts []any
		var calls []any
		var results []map[string]any
		textOnly := true
		for pi, p := range c.Parts {
			switch {
			case p.Thought:
				// The model's own thinking, replayed: not prompt text.
			case p.FunctionCall != nil:
				id := p.FunctionCall.ID
				if id == "" {
					id = fmt.Sprintf("call_%d_%d", ci, pi)
				}
				pending[p.FunctionCall.Name] = append(pending[p.FunctionCall.Name], id)
				calls = append(calls, map[string]any{"id": id, "type": "function",
					"function": map[string]any{"name": p.FunctionCall.Name, "arguments": geminiArgsString(p.FunctionCall.Args)}})
			case p.FunctionResponse != nil:
				id := p.FunctionResponse.ID
				if q := pending[p.FunctionResponse.Name]; id == "" && len(q) > 0 {
					id, pending[p.FunctionResponse.Name] = q[0], q[1:]
				} else if id != "" {
					for i, open := range q {
						if open == id {
							pending[p.FunctionResponse.Name] = append(q[:i:i], q[i+1:]...)
							break
						}
					}
				}
				if id == "" {
					id = "call_" + p.FunctionResponse.Name
				}
				results = append(results, map[string]any{"role": "tool", "tool_call_id": id, "content": geminiResponseText(p.FunctionResponse.Response)})
			case p.Text != nil:
				texts = append(texts, map[string]any{"type": "text", "text": *p.Text})
			case p.InlineData != nil:
				part, err := geminiMediaPart(p.InlineData.MIMEType, "data:"+p.InlineData.MIMEType+";base64,"+p.InlineData.Data, p.InlineData.Data)
				if err != nil {
					return nil, err
				}
				textOnly = false
				texts = append(texts, part)
			case p.FileData != nil:
				if !strings.HasPrefix(p.FileData.MIMEType, "image/") && p.FileData.MIMEType != "" {
					return nil, fmt.Errorf("fileData parts of type %s can only be sent to Gemini models", p.FileData.MIMEType)
				}
				textOnly = false
				texts = append(texts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": p.FileData.FileURI}})
			case p.ExecutableCode != nil:
				texts = append(texts, map[string]any{"type": "text", "text": "```" + strings.ToLower(p.ExecutableCode.Language) + "\n" + p.ExecutableCode.Code + "\n```"})
			case p.CodeExecutionResult != nil:
				texts = append(texts, map[string]any{"type": "text", "text": p.CodeExecutionResult.Output})
			}
		}
		msgs = append(msgs, results...)
		switch role {
		case "model", "assistant":
			if len(texts) == 0 && len(calls) == 0 {
				continue
			}
			m := map[string]any{"role": "assistant"}
			var b strings.Builder
			for _, t := range texts {
				if tp, _ := t.(map[string]any); tp != nil && tp["type"] == "text" {
					b.WriteString(tp["text"].(string))
				}
			}
			if b.Len() > 0 || len(calls) == 0 {
				m["content"] = b.String()
			} else {
				m["content"] = nil
			}
			if len(calls) > 0 {
				m["tool_calls"] = calls
			}
			msgs = append(msgs, m)
		default:
			if len(texts) == 0 {
				continue
			}
			if textOnly {
				var b strings.Builder
				for i, t := range texts {
					if i > 0 {
						b.WriteString("\n")
					}
					b.WriteString(t.(map[string]any)["text"].(string))
				}
				msgs = append(msgs, map[string]any{"role": "user", "content": b.String()})
			} else {
				msgs = append(msgs, map[string]any{"role": "user", "content": texts})
			}
		}
	}
	out := map[string]any{"model": model, "messages": msgs}
	if msgs == nil {
		out["messages"] = []any{}
	}
	var tools []any
	for _, raw := range in.Tools {
		var t map[string]json.RawMessage
		if json.Unmarshal(raw, &t) != nil {
			continue
		}
		for key, val := range t {
			switch key {
			case "functionDeclarations":
				var decls []struct {
					Name                 string          `json:"name"`
					Description          string          `json:"description"`
					Parameters           json.RawMessage `json:"parameters"`
					ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
				}
				if err := json.Unmarshal(val, &decls); err != nil {
					return nil, fmt.Errorf("tools.functionDeclarations: %v", err)
				}
				for _, d := range decls {
					fn := map[string]any{"name": d.Name}
					if d.Description != "" {
						fn["description"] = d.Description
					}
					switch {
					case len(d.ParametersJSONSchema) > 0 && string(d.ParametersJSONSchema) != "null":
						fn["parameters"] = d.ParametersJSONSchema
					case len(d.Parameters) > 0 && string(d.Parameters) != "null":
						fn["parameters"] = geminiSchema(d.Parameters)
					default:
						fn["parameters"] = map[string]any{"type": "object", "properties": map[string]any{}}
					}
					tools = append(tools, map[string]any{"type": "function", "function": fn})
				}
			default:
				// googleSearch, codeExecution, urlContext, retrieval…:
				// Google runs them; another provider would silently ignore
				// them, so say so instead.
				return nil, fmt.Errorf("the Gemini built-in tool %q runs only on Gemini models; this model is served by another provider", key)
			}
		}
	}
	if len(tools) > 0 {
		out["tools"] = tools
		if tc := in.ToolConfig; tc != nil && tc.FunctionCallingConfig != nil {
			switch strings.ToUpper(tc.FunctionCallingConfig.Mode) {
			case "NONE":
				out["tool_choice"] = "none"
			case "ANY", "VALIDATED":
				if names := tc.FunctionCallingConfig.AllowedFunctionNames; len(names) == 1 {
					out["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": names[0]}}
				} else {
					out["tool_choice"] = "required"
				}
			case "AUTO":
				out["tool_choice"] = "auto"
			}
		}
	}
	if gc := in.GenerationConfig; gc != nil {
		if gc.Temperature != nil {
			out["temperature"] = *gc.Temperature
		}
		if gc.TopP != nil {
			out["top_p"] = *gc.TopP
		}
		if gc.MaxOutputTokens != nil && *gc.MaxOutputTokens > 0 {
			switch innerType {
			case "ollama", "llama_cpp", "vlm":
				out["max_tokens"] = *gc.MaxOutputTokens
			default:
				out["max_completion_tokens"] = *gc.MaxOutputTokens
			}
		}
		if len(gc.StopSequences) > 0 {
			out["stop"] = gc.StopSequences
		}
		if gc.CandidateCount != nil && *gc.CandidateCount > 1 {
			out["n"] = *gc.CandidateCount
		}
		if gc.PresencePenalty != nil {
			out["presence_penalty"] = *gc.PresencePenalty
		}
		if gc.FrequencyPenalty != nil {
			out["frequency_penalty"] = *gc.FrequencyPenalty
		}
		if gc.Seed != nil {
			out["seed"] = *gc.Seed
		}
		schema := gc.ResponseJSONSchema
		if len(schema) == 0 || string(schema) == "null" {
			if len(gc.ResponseSchema) > 0 && string(gc.ResponseSchema) != "null" {
				schema = geminiSchema(gc.ResponseSchema)
			} else {
				schema = nil
			}
		}
		switch {
		case schema != nil:
			out["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "response", "schema": schema}}
		case gc.ResponseMIMEType == "application/json":
			out["response_format"] = map[string]any{"type": "json_object"}
		}
		// thinkingConfig is not translated: a reasoning setting a model
		// does not take is refused upstream, and the chat API has no
		// portable "show thoughts" switch. The model's default applies.
	}
	if stream {
		out["stream"] = true
		out["stream_options"] = map[string]any{"include_usage": true}
	}
	return json.Marshal(out)
}

// geminiMediaPart is a chat content part for inline media.
func geminiMediaPart(mime, dataURL, data string) (map[string]any, error) {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURL}}, nil
	case strings.HasPrefix(mime, "audio/"):
		format := strings.TrimPrefix(mime, "audio/")
		switch format {
		case "mpeg", "mp3":
			format = "mp3"
		case "wav", "x-wav", "wave":
			format = "wav"
		}
		return map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": data, "format": format}}, nil
	case mime == "application/pdf":
		return map[string]any{"type": "file", "file": map[string]any{"filename": "document.pdf", "file_data": dataURL}}, nil
	case strings.HasPrefix(mime, "text/"):
		return nil, fmt.Errorf("inlineData of type %s: send text as a text part to models other than Gemini", mime)
	}
	return nil, fmt.Errorf("inlineData of type %q can only be sent to Gemini models", mime)
}

// GeminiTokenEstimate is a token count for a countTokens body, for models
// whose provider has no counting endpoint: the characters of every text in
// the request divided by four (the ratio the gateway's other estimates
// use). Inline media data is not counted.
func GeminiTokenEstimate(body []byte) int64 {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return int64(len(body)+3) / 4
	}
	var chars int64
	var walk func(key string, x any)
	walk = func(key string, x any) {
		switch t := x.(type) {
		case map[string]any:
			if key == "inlineData" || key == "inline_data" {
				return
			}
			for k, val := range t {
				walk(k, val)
			}
		case []any:
			for _, val := range t {
				walk(key, val)
			}
		case string:
			chars += int64(len(t))
		}
	}
	walk("", v)
	return (chars + 3) / 4
}

// --- response: chat → Gemini ---------------------------------------------

type chatOutUsage struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	TotalTokens         int64 `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type chatOutToolCall struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatOutMessage struct {
	Content          json.RawMessage   `json:"content"`
	ReasoningContent *string           `json:"reasoning_content"`
	Reasoning        *string           `json:"reasoning"`
	ToolCalls        []chatOutToolCall `json:"tool_calls"`
}

type chatOut struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int             `json:"index"`
		Message      *chatOutMessage `json:"message"`
		Delta        *chatOutMessage `json:"delta"`
		FinishReason *string         `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatOutUsage   `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// geminiFinishFromChat maps a chat finish_reason to Gemini's.
func geminiFinishFromChat(r string) string {
	switch r {
	case "":
		return ""
	case "length":
		return "MAX_TOKENS"
	case "content_filter":
		return "SAFETY"
	}
	return "STOP"
}

// geminiUsageMetadata renders chat usage as usageMetadata. Gemini's
// candidatesTokenCount leaves out thinking (thoughtsTokenCount); chat
// completion_tokens includes reasoning.
func geminiUsageMetadata(u *chatOutUsage) map[string]any {
	reasoning := int64(0)
	if u.CompletionTokensDetails != nil {
		reasoning = u.CompletionTokensDetails.ReasoningTokens
	}
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	m := map[string]any{
		"promptTokenCount":     u.PromptTokens,
		"candidatesTokenCount": u.CompletionTokens - reasoning,
		"totalTokenCount":      total,
	}
	if reasoning > 0 {
		m["thoughtsTokenCount"] = reasoning
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		m["cachedContentTokenCount"] = u.PromptTokensDetails.CachedTokens
	}
	return m
}

// chatContentText reads message content: a string or text parts.
func chatContentText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return ""
}

func geminiCallPart(id, name, args string) map[string]any {
	var a json.RawMessage = []byte("{}")
	if t := strings.TrimSpace(args); t != "" && json.Valid([]byte(t)) {
		a = json.RawMessage(t)
	}
	fc := map[string]any{"name": name, "args": a}
	if id != "" {
		fc["id"] = id
	}
	return map[string]any{"functionCall": fc}
}

// ChatToGeminiResponse renders a chat completion as a
// GenerateContentResponse. Anything else (an error body) is returned as is.
func ChatToGeminiResponse(body []byte, model string) ([]byte, error) {
	var in chatOut
	if err := json.Unmarshal(body, &in); err != nil || len(in.Error) > 0 || in.Choices == nil {
		return body, nil
	}
	var cands []any
	for _, c := range in.Choices {
		var parts []any
		if m := c.Message; m != nil {
			for _, r := range []*string{m.ReasoningContent, m.Reasoning} {
				if r != nil && *r != "" {
					parts = append(parts, map[string]any{"text": *r, "thought": true})
					break
				}
			}
			if t := chatContentText(m.Content); t != "" {
				parts = append(parts, map[string]any{"text": t})
			}
			for _, tc := range m.ToolCalls {
				parts = append(parts, geminiCallPart(tc.ID, tc.Function.Name, tc.Function.Arguments))
			}
		}
		if parts == nil {
			parts = []any{}
		}
		cand := map[string]any{"content": map[string]any{"role": "model", "parts": parts}, "index": c.Index}
		if c.FinishReason != nil {
			cand["finishReason"] = geminiFinishFromChat(*c.FinishReason)
		} else {
			cand["finishReason"] = "STOP"
		}
		cands = append(cands, cand)
	}
	out := map[string]any{"candidates": cands, "modelVersion": model}
	if in.ID != "" {
		out["responseId"] = in.ID
	}
	if in.Usage != nil {
		out["usageMetadata"] = geminiUsageMetadata(in.Usage)
	}
	return json.Marshal(out)
}

// --- streaming: chat chunks → Gemini SSE --------------------------------

type geminiFrontCall struct {
	id, name string
	args     strings.Builder
}

type geminiFrontStream struct {
	inner   StreamTransformer
	model   string
	id      string
	pending []byte // a partial line of inner output
	calls   map[int]*geminiFrontCall
	order   []int
	finish  string
	usage   *chatOutUsage
	done    bool
}

func (t *geminiFrontStream) frame(parts []any, finish string, usage *chatOutUsage) []byte {
	if parts == nil {
		parts = []any{}
	}
	cand := map[string]any{"content": map[string]any{"role": "model", "parts": parts}, "index": 0}
	if finish != "" {
		cand["finishReason"] = finish
	}
	out := map[string]any{"candidates": []any{cand}, "modelVersion": t.model}
	if t.id != "" {
		out["responseId"] = t.id
	}
	if usage != nil {
		out["usageMetadata"] = geminiUsageMetadata(usage)
	}
	b, _ := json.Marshal(out)
	return append(append([]byte("data: "), b...), '\n', '\n')
}

// end emits the closing frame once: the tool calls (Gemini sends each
// call whole), the finish reason and the usage.
func (t *geminiFrontStream) end() []byte {
	if t.done {
		return nil
	}
	t.done = true
	var parts []any
	for _, i := range t.order {
		c := t.calls[i]
		parts = append(parts, geminiCallPart(c.id, c.name, c.args.String()))
	}
	finish := t.finish
	if finish == "" {
		finish = "STOP"
	}
	return t.frame(parts, finish, t.usage)
}

func (t *geminiFrontStream) chunk(payload []byte) ([]byte, error) {
	var c chatOut
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, nil
	}
	if len(c.Error) > 0 {
		// An in-band error from the inner translation: relay it as an
		// error frame the SDK reports.
		return append(append([]byte("data: "), payload...), '\n', '\n'), nil
	}
	if c.ID != "" && t.id == "" {
		t.id = c.ID
	}
	if c.Usage != nil {
		t.usage = c.Usage
	}
	var out []byte
	for _, ch := range c.Choices {
		if ch.Index != 0 {
			continue
		}
		var parts []any
		if d := ch.Delta; d != nil {
			for _, r := range []*string{d.ReasoningContent, d.Reasoning} {
				if r != nil && *r != "" {
					parts = append(parts, map[string]any{"text": *r, "thought": true})
					break
				}
			}
			if s := chatContentText(d.Content); s != "" {
				parts = append(parts, map[string]any{"text": s})
			}
			for k, tc := range d.ToolCalls {
				idx := k
				if tc.Index != nil {
					idx = *tc.Index
				}
				call, ok := t.calls[idx]
				if !ok {
					call = &geminiFrontCall{}
					t.calls[idx] = call
					t.order = append(t.order, idx)
				}
				if tc.ID != "" {
					call.id = tc.ID
				}
				if tc.Function.Name != "" {
					call.name = tc.Function.Name
				}
				call.args.WriteString(tc.Function.Arguments)
			}
		}
		if len(parts) > 0 {
			out = append(out, t.frame(parts, "", nil)...)
		}
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			t.finish = geminiFinishFromChat(*ch.FinishReason)
		}
	}
	if t.finish != "" && t.usage != nil {
		out = append(out, t.end()...)
	}
	return out, nil
}

func (t *geminiFrontStream) translate(raw []byte) ([]byte, error) {
	data := append(t.pending, raw...)
	t.pending = nil
	var out []byte
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			t.pending = append([]byte(nil), data...)
			break
		}
		line := bytes.TrimSpace(data[:i])
		data = data[i+1:]
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		if bytes.Equal(payload, []byte("[DONE]")) {
			out = append(out, t.end()...)
			continue
		}
		if t.done {
			continue
		}
		b, err := t.chunk(payload)
		if err != nil {
			return out, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// TransformStreamLine runs the inner translation, then this one.
func (t *geminiFrontStream) TransformStreamLine(line []byte) ([]byte, error) {
	mid, err := t.inner.TransformStreamLine(line)
	if err != nil {
		return nil, err
	}
	return t.translate(mid)
}

// FinishStream closes the stream when the upstream ends without [DONE].
func (t *geminiFrontStream) FinishStream() []byte {
	var out []byte
	if fin, ok := t.inner.(StreamFinisher); ok {
		if mid := fin.FinishStream(); len(mid) > 0 {
			out, _ = t.translate(mid)
		}
	}
	if len(t.pending) > 0 {
		b, _ := t.translate([]byte("\n"))
		out = append(out, b...)
	}
	if !t.done && (t.finish != "" || t.usage != nil) {
		out = append(out, t.end()...)
	}
	return out
}
