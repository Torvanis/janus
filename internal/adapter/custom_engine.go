package adapter

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

func init() { Register(&CustomEngine{}) }

// CustomEngine is any HTTP media engine an administrator describes with a
// template (internal/customengine): "ComfyUI templates, but for any HTTP
// API". Like ComfyUI the engine has no fixed OpenAI API, so each saved
// template is one model and the calls are made by the gateway
// (internal/httpapi/custom_engine.go), which reads the templates from the
// database. This adapter only does what needs no database:
//
//   - Discover checks the engine answers HTTP at all (engines have no common
//     health route) and lists the templates discovery read for it
//     (ConfiguredModels).
//   - Prepare adds the upstream's credential as a bearer token.
type CustomEngine struct{}

// CustomEngineType is the stored adapter type.
const CustomEngineType = "custom_engine"

// Type returns the stored adapter enum value.
func (a *CustomEngine) Type() string { return CustomEngineType }

// UsesConfiguredModels: the models are administrator-made templates.
func (a *CustomEngine) UsesConfiguredModels() bool { return true }

// customEngineProbePaths are tried in order; the first HTTP answer wins.
var customEngineProbePaths = []string{"/healthz", "/health", "/v1/models", "/models", "/"}

// CustomEngineModel is the discovered model for one template, its kind and
// capabilities taken from the template's modalities (customengine
// Modalities.In / Out).
func CustomEngineModel(name string, in, out []string) DiscoveredModel {
	m := DiscoveredModel{Name: name, Capabilities: Capabilities{}}
	for _, v := range in {
		switch v {
		case "text", "documents":
			m.Capabilities[CapInText] = true
		case "image":
			m.Capabilities[CapInImage] = true
		case "audio":
			m.Capabilities[CapInAudio] = true
		case "video":
			m.Capabilities[CapInVideo] = true
		}
	}
	add := func(mod string) {
		if !slices.Contains(m.Modalities, mod) {
			m.Modalities = append(m.Modalities, mod)
		}
	}
	for _, v := range out {
		switch v {
		case "image":
			add(ModalityImage)
			m.Capabilities[CapOutImage] = true
		case "video":
			add(ModalityVideo)
			m.Capabilities[CapOutVideo] = true
		case "audio":
			add(ModalityTTS)
			m.Capabilities[CapOutAudio] = true
		case "text":
			m.Capabilities[CapOutText] = true
			// audio in, text out is transcription; text in, text out chat.
			if slices.Contains(in, "audio") {
				add(ModalitySTT)
			}
			if slices.Contains(in, "text") || !slices.Contains(in, "audio") {
				add(ModalityChat)
				// A template chat has no tool calling, structured output
				// or reasoning, and sees images only when it says so.
				m.Capabilities[CapTools] = false
				m.Capabilities[CapStructured] = false
				m.Capabilities[CapThinking] = false
				m.Capabilities[CapInImage] = slices.Contains(in, "image")
			}
		case "embedding":
			add(ModalityEmbedding)
			m.Capabilities[CapOutEmbedding] = true
		case "score":
			add(ModalityEmbedding)
			m.Capabilities[CapOutRerank] = true
		}
	}
	if _, ok := m.Capabilities[CapOutText]; !ok {
		m.Capabilities[CapOutText] = false
	}
	return m
}

// Discover checks the engine is reachable and returns the configured
// templates. Any HTTP answer below 500 (401, 403 and 404 included) proves a
// server is there; only network errors and 5xx answers fail.
func (a *CustomEngine) Discover(ctx context.Context, up Upstream, client *http.Client) ([]DiscoveredModel, error) {
	if client == nil {
		client = http.DefaultClient
	}
	var lastErr error
	for _, p := range customEngineProbePaths {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, joinURL(up.BaseURL, p), nil)
		if err != nil {
			return nil, fmt.Errorf("build discovery request: %w", err)
		}
		if up.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+up.APIKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("reach upstream: %w", err)
			}
			lastErr = fmt.Errorf("reach upstream: %w", err)
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		if resp.StatusCode < 500 {
			return ConfiguredModels(ctx), nil
		}
		lastErr = fmt.Errorf("%s answered HTTP %d at %s", strings.TrimRight(up.BaseURL, "/"), resp.StatusCode, p)
	}
	return nil, lastErr
}

// Prepare points at the engine and adds the credential. The gateway makes
// the template's calls itself; Prepare's URL is never sent as is.
func (a *CustomEngine) Prepare(up Upstream, req *Request) (*Prepared, error) {
	header := http.Header{}
	if up.APIKey != "" {
		header.Set("Authorization", "Bearer "+up.APIKey)
	}
	path := req.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return &Prepared{URL: strings.TrimRight(up.BaseURL, "/") + path, Header: header, Body: req.Body}, nil
}

// ExtractUsage: media is metered by units, not tokens.
func (a *CustomEngine) ExtractUsage([]byte) (Usage, bool) { return Usage{}, false }

// NewStreamCollector: never streams.
func (a *CustomEngine) NewStreamCollector() StreamCollector { return &openAIStreamCollector{} }

// TransformResponse: the gateway already answers in the OpenAI shape.
func (a *CustomEngine) TransformResponse(req *Request, body []byte) ([]byte, error) {
	return PassthroughResponse(req, body)
}

// NewStreamTransformer: never streams.
func (a *CustomEngine) NewStreamTransformer(*Request, http.Header) StreamTransformer {
	return PassthroughStream{}
}
