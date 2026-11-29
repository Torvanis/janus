package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

func init() { Register(&ComfyUI{}) }

// ComfyUI is a ComfyUI server (https://github.com/comfyanonymous/ComfyUI).
//
// ComfyUI has no OpenAI API and no fixed model list: every job is a node
// graph. Janus serves administrator-made workflow templates instead; each
// template is one model. The request path is therefore not a single HTTP
// call — Janus fills the template, queues it (POST /prompt), waits for it
// (GET /history) and fetches the files (GET /view) — and runs in the
// gateway (internal/httpapi/comfyui.go), which can read the templates from
// the database. This adapter only does what needs no database:
//
//   - Discover checks the server is up (GET /system_stats) and lists the
//     templates the discovery service read for it (ConfiguredModels).
//   - Prepare adds the upstream's credential. ComfyUI itself has no
//     authentication; a key is sent as a bearer token for an
//     authenticating proxy put in front of it.
type ComfyUI struct{}

// ComfyUIType is the stored adapter type.
const ComfyUIType = "comfyui"

// Type returns the stored adapter enum value.
func (a *ComfyUI) Type() string { return ComfyUIType }

// UsesConfiguredModels tells discovery that this adapter's models are
// administrator-made (workflow templates), not listed by the server.
func (a *ComfyUI) UsesConfiguredModels() bool { return true }

// ConfiguredModelLister is implemented by adapters whose models come from
// the database (ComfyUI workflow templates). Discovery puts those models in
// the context before calling Discover.
type ConfiguredModelLister interface {
	UsesConfiguredModels() bool
}

type configuredModelsKey struct{}

// WithConfiguredModels returns ctx carrying the administrator-made models
// of the upstream being discovered.
func WithConfiguredModels(ctx context.Context, models []DiscoveredModel) context.Context {
	return context.WithValue(ctx, configuredModelsKey{}, models)
}

// ConfiguredModels returns what WithConfiguredModels stored.
func ConfiguredModels(ctx context.Context) []DiscoveredModel {
	m, _ := ctx.Value(configuredModelsKey{}).([]DiscoveredModel)
	return m
}

// ComfyUIModel is the discovered model for one workflow template.
func ComfyUIModel(name, modality string) DiscoveredModel {
	m := DiscoveredModel{Name: name, Capabilities: Capabilities{CapInText: true, CapOutText: false}}
	switch modality {
	case "video":
		m.Modalities = []string{ModalityVideo}
		m.Capabilities[CapOutVideo] = true
	case "audio":
		m.Modalities = []string{ModalityTTS}
		m.Capabilities[CapOutAudio] = true
	default:
		m.Modalities = []string{ModalityImage}
		m.Capabilities[CapOutImage] = true
	}
	return m
}

// Discover checks /system_stats and returns the configured templates.
func (a *ComfyUI) Discover(ctx context.Context, up Upstream, client *http.Client) ([]DiscoveredModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, joinURL(up.BaseURL, "/system_stats"), nil)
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
	var stats struct {
		System *struct {
			Version string `json:"comfyui_version"`
		} `json:"system"`
	}
	if err := json.Unmarshal(body, &stats); err != nil || stats.System == nil {
		return nil, fmt.Errorf("%s did not answer /system_stats like a ComfyUI server", strings.TrimRight(up.BaseURL, "/"))
	}
	return ConfiguredModels(ctx), nil
}

// Prepare points at the server root and adds the credential. The gateway
// does the ComfyUI calls itself; Prepare's URL is never sent as is.
func (a *ComfyUI) Prepare(up Upstream, req *Request) (*Prepared, error) {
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

// ExtractUsage: ComfyUI reports no tokens; media is metered by units.
func (a *ComfyUI) ExtractUsage([]byte) (Usage, bool) { return Usage{}, false }

// NewStreamCollector: never streams.
func (a *ComfyUI) NewStreamCollector() StreamCollector { return &openAIStreamCollector{} }

// TransformResponse: the gateway already answers in the OpenAI shape.
func (a *ComfyUI) TransformResponse(req *Request, body []byte) ([]byte, error) {
	return PassthroughResponse(req, body)
}

// NewStreamTransformer: never streams.
func (a *ComfyUI) NewStreamTransformer(*Request, http.Header) StreamTransformer {
	return PassthroughStream{}
}
