package inspectproxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/torvanis/janus/internal/adapter"
)

// Recognizer maps a decrypted request to a provider protocol Janus can
// read. Recognizers are consulted in order; the first match wins. Adding a
// provider is a new Recognizer (or a new rule), never a relay change.
type Recognizer interface {
	Recognize(host, method, path string) *Protocol
}

// RequestInfo is what a protocol reads from a request body and headers.
type RequestInfo struct {
	Model     string
	Stream    bool
	AccountID string
	SessionID string
}

// UsageReader reads token usage from a response: whole JSON bodies or one
// SSE line at a time. Janus's upstream adapters already implement it.
type UsageReader interface {
	ExtractUsage(body []byte) (adapter.Usage, bool)
	NewStreamCollector() adapter.StreamCollector
}

// Protocol is one recognized API surface.
type Protocol struct {
	Provider     string
	Name         string
	ParseRequest func(h http.Header, path string, body []byte) RequestInfo
	Usage        UsageReader
	// errors is the error body this protocol's clients display when Janus
	// blocks a request (OpenAI's shape unless set).
	errors errorStyle
}

// rule is one host+method+path match.
type rule struct {
	host  string
	match func(method, path string) bool
	proto *Protocol
}

type rules []rule

func (rs rules) Recognize(host, method, path string) *Protocol {
	for _, r := range rs {
		if r.host == host && r.match(method, path) {
			return r.proto
		}
	}
	return nil
}

func post(paths ...string) func(string, string) bool {
	return func(method, path string) bool {
		if method != http.MethodPost {
			return false
		}
		for _, p := range paths {
			if path == p {
				return true
			}
		}
		return false
	}
}

var geminiModelPath = regexp.MustCompile(`^/v1(?:beta|alpha)?/models/([^/:]+):(generateContent|streamGenerateContent)$`)

func mustAdapter(name string) adapter.Adapter {
	a, err := adapter.Get(name)
	if err != nil {
		panic("inspectproxy: adapter " + name + " is not registered")
	}
	return a
}

// DefaultRecognizers covers the default decrypt list: Anthropic Messages,
// OpenAI Chat Completions and Responses (API and the ChatGPT-sign-in Codex
// backend), xAI, Mistral, Gemini generateContent and Google Code Assist.
// Usage parsing reuses Janus's upstream adapters.
func DefaultRecognizers() []Recognizer {
	anthropic := &Protocol{Provider: "anthropic", Name: "messages", ParseRequest: parseAnthropicRequest, Usage: mustAdapter("anthropic"), errors: errorsAnthropic}
	chat := func(provider string) *Protocol {
		return &Protocol{Provider: provider, Name: "chat_completions", ParseRequest: parseOpenAIRequest, Usage: mustAdapter("openai_compatible")}
	}
	responses := func(provider string) *Protocol {
		return &Protocol{Provider: provider, Name: "responses", ParseRequest: parseOpenAIRequest, Usage: mustAdapter(adapter.CodexAdapterType)} // Responses usage, as OpenAIResponses reads it
	}
	codex := &Protocol{Provider: "openai", Name: "codex_responses", ParseRequest: parseOpenAIRequest, Usage: mustAdapter(adapter.CodexAdapterType)}
	gemini := &Protocol{Provider: "google", Name: "generate_content", ParseRequest: parseGeminiRequest, Usage: geminiUsage{mustAdapter("gemini")}, errors: errorsGoogle}
	codeAssist := &Protocol{Provider: "google", Name: "code_assist", ParseRequest: parseCodeAssistRequest, Usage: codeAssistUsage{mustAdapter("gemini")}, errors: errorsGoogle}
	return []Recognizer{rules{
		{"api.anthropic.com", post("/v1/messages"), anthropic},
		{"api.openai.com", post("/v1/chat/completions"), chat("openai")},
		{"api.openai.com", post("/v1/responses"), responses("openai")},
		{"chatgpt.com", post("/backend-api/codex/responses"), codex},
		{"api.x.ai", post("/v1/chat/completions"), chat("xai")},
		{"api.x.ai", post("/v1/responses"), responses("xai")},
		{"api.mistral.ai", post("/v1/chat/completions"), chat("mistral")},
		{"generativelanguage.googleapis.com", func(m, p string) bool { return m == http.MethodPost && geminiModelPath.MatchString(p) }, gemini},
		{"cloudcode-pa.googleapis.com", post("/v1internal:generateContent", "/v1internal:streamGenerateContent"), codeAssist},
	}}
}

var legacyAnthropicUser = regexp.MustCompile(`_account_([0-9a-fA-F-]{36})(?:_session_([0-9a-fA-F-]{36}))?`)

// parseAnthropicRequest reads model, stream and the account named in
// metadata.user_id. Claude Code sends user_id as a JSON string
// ({"device_id":…,"account_uuid":…,"session_id":…}); older clients sent
// user_<hash>_account_<uuid>_session_<uuid>.
func parseAnthropicRequest(_ http.Header, _ string, body []byte) RequestInfo {
	var b struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Metadata struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
	}
	_ = json.Unmarshal(body, &b)
	info := RequestInfo{Model: b.Model, Stream: b.Stream}
	uid := strings.TrimSpace(b.Metadata.UserID)
	if strings.HasPrefix(uid, "{") {
		var m struct {
			AccountUUID string `json:"account_uuid"`
			SessionID   string `json:"session_id"`
		}
		if json.Unmarshal([]byte(uid), &m) == nil {
			info.AccountID, info.SessionID = m.AccountUUID, m.SessionID
		}
	} else if sm := legacyAnthropicUser.FindStringSubmatch(uid); sm != nil {
		info.AccountID, info.SessionID = sm[1], sm[2]
	}
	return info
}

// parseOpenAIRequest reads model and stream; the Codex backend names the
// ChatGPT account and session in headers.
func parseOpenAIRequest(h http.Header, _ string, body []byte) RequestInfo {
	var b struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(body, &b)
	return RequestInfo{Model: b.Model, Stream: b.Stream,
		AccountID: h.Get("Chatgpt-Account-Id"), SessionID: h.Get("Session_id")}
}

func parseGeminiRequest(_ http.Header, path string, _ []byte) RequestInfo {
	m := geminiModelPath.FindStringSubmatch(path)
	if m == nil {
		return RequestInfo{}
	}
	return RequestInfo{Model: m[1], Stream: m[2] == "streamGenerateContent"}
}

func parseCodeAssistRequest(_ http.Header, path string, body []byte) RequestInfo {
	var b struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &b)
	return RequestInfo{Model: b.Model, Stream: strings.HasSuffix(path, ":streamGenerateContent")}
}

// geminiUsage also reads a streamGenerateContent body sent without
// alt=sse, which is a JSON array of responses (the last one carries the
// totals).
type geminiUsage struct{ adapter.Adapter }

func (g geminiUsage) ExtractUsage(body []byte) (adapter.Usage, bool) {
	if t := bytes.TrimSpace(body); len(t) > 0 && t[0] == '[' {
		var parts []json.RawMessage
		if json.Unmarshal(t, &parts) != nil || len(parts) == 0 {
			return adapter.Usage{}, false
		}
		return g.Adapter.ExtractUsage(parts[len(parts)-1])
	}
	return g.Adapter.ExtractUsage(body)
}

// codeAssistUsage unwraps Code Assist's {"response": <Gemini response>}.
type codeAssistUsage struct{ adapter.Adapter }

func unwrapResponse(b []byte) []byte {
	var env struct {
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(b, &env) == nil && len(env.Response) > 0 {
		return env.Response
	}
	return b
}

func (c codeAssistUsage) ExtractUsage(body []byte) (adapter.Usage, bool) {
	if t := bytes.TrimSpace(body); len(t) > 0 && t[0] == '[' {
		var parts []json.RawMessage
		if json.Unmarshal(t, &parts) != nil || len(parts) == 0 {
			return adapter.Usage{}, false
		}
		body = parts[len(parts)-1]
	}
	return c.Adapter.ExtractUsage(unwrapResponse(body))
}

func (c codeAssistUsage) NewStreamCollector() adapter.StreamCollector {
	return &unwrapCollector{inner: c.Adapter.NewStreamCollector()}
}

type unwrapCollector struct{ inner adapter.StreamCollector }

func (u *unwrapCollector) Feed(line []byte) {
	payload, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok {
		u.inner.Feed(line)
		return
	}
	u.inner.Feed(append([]byte("data: "), unwrapResponse(bytes.TrimSpace(payload))...))
}

func (u *unwrapCollector) Usage() adapter.Usage { return u.inner.Usage() }
