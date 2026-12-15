package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/headerpolicy"
	"github.com/torvanis/janus/internal/mediajob"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Custom engines: any HTTP media engine an administrator describes with a
// template (internal/customengine), "ComfyUI templates, but for any HTTP
// API".
//
// A request to a custom engine model goes through the whole proxy pipeline
// like any other. Where another upstream gets the caller's request relayed,
// a custom engine upstream gets customEngineSend: Janus fills the model's
// template with the standard OpenAI request, sends that to the engine with
// the upstream's credential and header policy, and answers in the standard
// shape:
//
//   - images (generations, edits): the OpenAI images answer
//     (data[].b64_json), relayed by relayBuffered like ComfyUI's, so image
//     safety, response_format=url (kept files) and per-image metering apply
//     unchanged;
//   - video: a Janus media job (mediajob.CustomEngine) followed and billed
//     when it finishes. An engine that answers with the video itself (sync
//     mode) still makes a job; its file is kept at once;
//   - speech, transcription, embeddings and reranking: the standard answer
//     of each endpoint (custom_engine_data.go);
//   - chat: chat.completion or its chunks, through a per-request adapter
//     (custom_engine_chat.go).
//
// Callers never see the engine's own API, answers or addresses.

// customEngineDefaultTimeout bounds a call when the template sets no limit.
const customEngineDefaultTimeout = 300 * time.Second

// headerIgnoredParams lists standard parameters the caller sent that the
// model's template does not use.
const headerIgnoredParams = "Janus-Ignored-Params"

// isCustomEngineUpstream reports a custom engine upstream.
func isCustomEngineUpstream(up *store.Upstream) bool {
	return up != nil && up.AdapterType == adapter.CustomEngineType
}

// customEngineEndpoints are the standard endpoints each operation answers.
var customEngineEndpoints = map[string]string{
	customengine.OpImage:      "POST /v1/images/generations",
	customengine.OpImageEdit:  "POST /v1/images/edits",
	customengine.OpVideo:      "POST /v1/videos",
	customengine.OpSpeech:     "POST /v1/audio/speech",
	customengine.OpTranscribe: "POST /v1/audio/transcriptions",
	customengine.OpEmbed:      "POST /v1/embeddings",
	customengine.OpRerank:     "POST /v1/rerank",
	customengine.OpChat:       "POST /v1/chat/completions",
}

// customEngineOperation is the template operation a standard call runs;
// "" when the call is none of them.
func customEngineOperation(method, path string) string {
	if method != http.MethodPost {
		return ""
	}
	p := strings.TrimRight(path, "/")
	switch {
	case strings.HasSuffix(p, "/images/generations"):
		return customengine.OpImage
	case strings.HasSuffix(p, "/images/edits"):
		return customengine.OpImageEdit
	case p == "/v1/videos":
		return customengine.OpVideo
	case strings.HasSuffix(p, "/audio/speech"):
		return customengine.OpSpeech
	case strings.HasSuffix(p, "/audio/transcriptions"):
		return customengine.OpTranscribe
	case strings.HasSuffix(p, "/embeddings"):
		return customengine.OpEmbed
	case strings.HasSuffix(p, "/rerank"):
		return customengine.OpRerank
	case strings.HasSuffix(p, "/chat/completions"):
		return customengine.OpChat
	}
	return ""
}

// customEngineOffers lists the endpoints a template answers.
func customEngineOffers(t *customengine.Template) []string {
	var out []string
	for _, op := range customengine.Operations {
		if t.Section(op) != nil && customEngineEndpoints[op] != "" {
			out = append(out, customEngineEndpoints[op])
		}
	}
	return out
}

func errCustomEngine(name, msg string) *APIError {
	return newError(http.StatusBadGateway, CodeUpstreamDown, "server_error", "The engine "+name+" could not make the result: "+msg)
}

func errCustomEngineRefused(msg string) *APIError {
	if msg == "" {
		msg = "no reason given"
	}
	return newError(http.StatusBadRequest, CodeInvalidRequest, "invalid_request_error", "The engine refused the request: "+msg)
}

func errCustomEngineTimeout(name string, d time.Duration) *APIError {
	return newError(http.StatusGatewayTimeout, CodeUpstreamDown, "server_error",
		"The engine "+name+" did not answer within "+strconv.Itoa(int(d.Seconds()))+" seconds. Retry, or ask an administrator to raise the template's time limit.")
}

// customEngineParamKeys maps request fields to the standard parameter
// (placeholder) they set.
var customEngineParamKeys = []struct {
	param string
	keys  []string
}{
	{customengine.PhPrompt, []string{"prompt"}},
	{customengine.PhNegativePrompt, []string{"negative_prompt"}},
	{customengine.PhSize, []string{"size"}},
	{customengine.PhWidth, []string{"width"}},
	{customengine.PhHeight, []string{"height"}},
	{customengine.PhN, []string{"n"}},
	{customengine.PhSeed, []string{"seed"}},
	{customengine.PhSteps, []string{"steps", "num_inference_steps"}},
	{customengine.PhGuidance, []string{"guidance", "guidance_scale", "cfg_scale", "cfg"}},
	{customengine.PhSeconds, []string{"seconds", "duration"}},
	{customengine.PhFPS, []string{"fps"}},
	{customengine.PhFrames, []string{"frames", "num_frames"}},
}

// inlineFile reads a file given in a JSON body: a data: URL or bare
// base64. Remote URLs are refused (Janus does not fetch for callers).
func inlineFile(param string, v any) (*customengine.File, *APIError) {
	s, ok := v.(string)
	if !ok {
		// {"image_url": "data:..."} (the images API's JSON edit shape).
		if m, isMap := v.(map[string]any); isMap {
			s, ok = m["image_url"].(string)
		}
		if arr, isArr := v.([]any); isArr && len(arr) > 0 {
			return inlineFile(param, arr[0])
		}
	}
	s = strings.TrimSpace(s)
	if !ok || s == "" {
		return nil, nil
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		return nil, ErrInvalidRequest("Send " + param + " as a file (multipart form) or a data URL; Janus does not fetch links for this model.").WithParam(param)
	}
	var data []byte
	if strings.HasPrefix(s, "data:") {
		m, err := customengine.ParseDataURL(s)
		if err != nil {
			return nil, ErrInvalidRequest(param + " is not a valid data URL.").WithParam(param)
		}
		data = m.Bytes
	} else {
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil, ErrInvalidRequest(param + " is neither a data URL nor base64.").WithParam(param)
		}
		data = b
	}
	return &customengine.File{Data: data, ContentType: http.DetectContentType(data)}, nil
}

// customEngineValues turns the standard request into placeholder values
// and the list of standard parameters the caller sent.
func customEngineValues(q comfyRequest, op, modelName string) (map[string]any, []string, *APIError) {
	in, apiErr := comfyInputs(q, "prompt")
	if apiErr != nil {
		return nil, nil, apiErr
	}
	v := map[string]any{customengine.PhModel: modelName}
	if in.Prompt != "" {
		v[customengine.PhPrompt] = in.Prompt
	}
	if in.NegativePrompt != nil {
		v[customengine.PhNegativePrompt] = *in.NegativePrompt
	}
	if in.Width != nil {
		v[customengine.PhWidth] = *in.Width
	}
	if in.Height != nil {
		v[customengine.PhHeight] = *in.Height
	}
	if in.Batch != nil {
		v[customengine.PhN] = *in.Batch
	}
	if in.Seed != nil {
		v[customengine.PhSeed] = *in.Seed
	}
	if in.Steps != nil {
		v[customengine.PhSteps] = *in.Steps
	}
	if in.CFG != nil {
		v[customengine.PhGuidance] = *in.CFG
	} else if g, k, err := q.num("guidance"); err != nil {
		return nil, nil, ErrInvalidRequest(err.Error() + ".").WithParam(k)
	} else if g != nil {
		v[customengine.PhGuidance] = *g
	}
	if in.Seconds != nil {
		v[customengine.PhSeconds] = *in.Seconds
	}
	if in.FPS != nil {
		v[customengine.PhFPS] = *in.FPS
	}
	if in.Frames != nil {
		v[customengine.PhFrames] = *in.Frames
	}
	var sent []string
	allowed := customengine.Placeholders[op]
	for _, pk := range customEngineParamKeys {
		for _, k := range pk.keys {
			if x, ok := q.fields[k]; ok && x != nil && x != "" && slices.Contains(allowed, pk.param) {
				sent = append(sent, pk.param)
				break
			}
		}
	}

	// Files: a multipart file part, else an inline JSON value.
	img := q.image
	var imgFile *customengine.File
	if len(img) > 0 {
		imgFile = &customengine.File{Data: img, ContentType: http.DetectContentType(img), Filename: q.imageName}
	} else {
		for _, k := range []string{"image", "images", "input_reference"} {
			if x, ok := q.fields[k]; ok {
				f, apiErr := inlineFile("image", x)
				if apiErr != nil {
					return nil, nil, apiErr
				}
				if f != nil {
					imgFile = f
					break
				}
			}
		}
	}
	if imgFile != nil {
		if !strings.HasPrefix(imgFile.ContentType, "image/") {
			return nil, nil, ErrInvalidRequest("The input image is not a PNG, JPEG, WebP or GIF image.").WithParam("image")
		}
		v[customengine.PhImage] = imgFile
		if slices.Contains(allowed, customengine.PhImage) {
			sent = append(sent, customengine.PhImage)
		}
	}
	var maskFile *customengine.File
	if len(q.mask) > 0 {
		maskFile = &customengine.File{Data: q.mask, ContentType: http.DetectContentType(q.mask)}
	} else if x, ok := q.fields["mask"]; ok {
		f, apiErr := inlineFile("mask", x)
		if apiErr != nil {
			return nil, nil, apiErr
		}
		maskFile = f
	}
	if maskFile != nil {
		v[customengine.PhMask] = maskFile
		if slices.Contains(allowed, customengine.PhMask) {
			sent = append(sent, customengine.PhMask)
		}
	}
	return v, sent, nil
}

// numberOf reads a resolved placeholder value as a number.
func numberOf(x any) (float64, bool) {
	switch v := x.(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		return v, true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f, err == nil
	}
	return 0, false
}

// customEngineTimeout is how long one call to the engine may take.
func customEngineTimeout(sec *customengine.Section) time.Duration {
	if l := sec.Limits.TimeoutSeconds; l > 0 {
		return time.Duration(l) * time.Second
	}
	return customEngineDefaultTimeout
}

// customEngineClient is the client for Janus's own calls to the engine: the
// upstream's header policy, and redirects followed on the same host only.
func (s *Server) customEngineClient(ctx context.Context, upstream *store.Upstream) *http.Client {
	return sameHostRedirects(s.ownUpstreamClient(ctx, upstream.ID, upstream.BaseURL))
}

// customEngineClientLong is customEngineClient whose time-to-first-byte
// limit is the total timeout: a buffered chat sends no byte until the
// whole reply is written.
func (s *Server) customEngineClientLong(ctx context.Context, upstream *store.Upstream) *http.Client {
	return sameHostRedirects(headerpolicy.Client(s.upstreamHTTPClientFor(ctx, adapter.ModalityImage), upstream.BaseURL, s.upstreamPolicy(upstream.ID)))
}

// sameHostRedirects copies a client to follow redirects on its host only.
func sameHostRedirects(base *http.Client) *http.Client {
	c := *base
	c.Jar = nil
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
			return errRedirectElsewhere
		}
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	}
	return &c
}

// errRedirectElsewhere: the engine sent Janus to another host.
var errRedirectElsewhere = errors.New("the engine redirected to another host; Janus does not follow that")

// customEngineJob is the custom engine media job adapter for one create:
// bound to its job reference, carrying the engine's create answer (the
// relayed body is Janus's own object, never the engine's), the minimal
// video object Janus records, and for a sync engine the finished video.
type customEngineJob struct {
	mediajob.Adapter
	engineBody []byte
	object     []byte
	result     *customengine.Media
	seconds    float64
}

// Adopt reads the engine's create answer, whatever body is relayed.
func (j *customEngineJob) Adopt([]byte) (string, mediajob.Status, error) {
	return j.Adapter.Adopt(j.engineBody)
}

// Download serves a sync job's video from the create answer.
func (j *customEngineJob) Download(ctx context.Context, c mediajob.Caller, id string) (*mediajob.Result, error) {
	if j.result != nil {
		return &mediajob.Result{Body: io.NopCloser(bytes.NewReader(j.result.Bytes)), ContentType: j.result.ContentType, Size: int64(len(j.result.Bytes))}, nil
	}
	return j.Adapter.Download(ctx, c, id)
}

// preloaded reports a media job adapter that already holds the finished
// file (a sync custom engine video).
func preloaded(a mediajob.Adapter) bool {
	j, ok := a.(*customEngineJob)
	return ok && j.result != nil
}

// customEngineSend runs a request on a custom engine upstream in place of
// the single upstream call other adapters make. For a video it also returns
// the media job adapter that adopts the answer; for speech, transcription,
// embeddings and reranking the usage the engine reported (nil: the proxy
// measures or estimates it as for any upstream); for chat the adapter that
// reads the engine's answer and writes the OpenAI one, which replaces the
// upstream's adapter for this request.
func (s *Server) customEngineSend(ctx context.Context, r *http.Request, upstream *store.Upstream, apiKey string, model *store.Model, requestedModel string, event *store.UsageEvent, body []byte) (*http.Response, mediajob.Adapter, *adapter.Usage, adapter.Adapter, *APIError) {
	row, err := s.Store.GetCustomEngineModelByName(ctx, model.UpstreamID, model.Name)
	if err != nil {
		return nil, nil, nil, nil, ErrUpstreamUnavailable(upstream.Name).WithReason("The model " + model.PublicName() + " has no engine template; an administrator removed it.")
	}
	tpl, err := customengine.Parse([]byte(row.Template))
	if err != nil {
		return nil, nil, nil, nil, ErrUpstreamUnavailable(upstream.Name).WithReason("The template of " + model.PublicName() + " cannot be read: " + err.Error())
	}
	op := customEngineOperation(r.Method, event.EndpointPath)
	sec := tpl.Section(op)
	if op == "" || sec == nil || !customengine.SupportedOperations[op] {
		endpoint := r.Method + " " + event.EndpointPath
		offers := customEngineOffers(tpl)
		msg := "This model does not offer " + endpoint + "."
		if len(offers) > 0 {
			msg += " It offers " + strings.Join(offers, ", ") + "."
		}
		return nil, nil, nil, nil, ErrInvalidRequest(msg)
	}
	if op == customengine.OpChat {
		resp, chat, apiErr := s.customEngineChatSend(ctx, upstream, apiKey, model, requestedModel, tpl, sec, event, body)
		return resp, nil, nil, chat, apiErr
	}
	if !customengine.MediaOperation(op) {
		resp, reported, apiErr := s.customEngineDataSend(ctx, r, upstream, apiKey, model, requestedModel, tpl, op, sec, event, body)
		return resp, nil, reported, nil, apiErr
	}
	resp, job, apiErr := s.customEngineMediaSend(ctx, r, upstream, apiKey, model, tpl, op, sec, row, event, body)
	return resp, job, nil, nil, apiErr
}

// customEngineMediaSend answers image and video requests.
func (s *Server) customEngineMediaSend(ctx context.Context, r *http.Request, upstream *store.Upstream, apiKey string, model *store.Model,
	tpl *customengine.Template, op string, sec *customengine.Section, row *store.CustomEngineModel, event *store.UsageEvent, body []byte,
) (*http.Response, mediajob.Adapter, *APIError) {
	q, rerr := readComfyRequest(r.Header.Get("Content-Type"), body)
	if rerr != nil {
		return nil, nil, ErrInvalidRequest(rerr.Error() + ".")
	}
	values, sent, apiErr := customEngineValues(q, op, model.Name)
	if apiErr != nil {
		return nil, nil, apiErr
	}
	if op == customengine.OpImageEdit && values[customengine.PhImage] == nil {
		return nil, nil, ErrInvalidRequest("An image edit needs an input image (form field image).").WithParam("image")
	}
	ignored, err := sec.CheckUnmapped(sent)
	if err != nil {
		if e := customEngineInputErr(err); e != nil {
			return nil, nil, e
		}
		return nil, nil, ErrInvalidRequest(err.Error())
	}
	rendered, err := customengine.Render(sec, values)
	if err != nil {
		if e := customEngineInputErr(err); e != nil {
			return nil, nil, e
		}
		return nil, nil, ErrUpstreamUnavailable(upstream.Name).WithReason("The template of " + model.PublicName() + " cannot be filled: " + err.Error())
	}
	extra := map[string]string{}
	if len(ignored) > 0 {
		extra[headerIgnoredParams] = strings.Join(ignored, ",")
	}
	// The answer is one buffered body, whatever the caller asked for.
	event.Streaming = false

	payload, ctype, apiErr := s.customEngineCall(ctx, upstream, apiKey, model, sec, rendered)
	if apiErr != nil {
		return nil, nil, apiErr
	}
	limit := sec.Limits.ResponseCap()
	var doc any
	if strings.Contains(ctype, "json") || sec.Response.Result.Type != customengine.ResultRaw {
		doc, _ = customengine.DecodeJSON(payload)
	}
	used := map[string]float64{}
	if doc != nil {
		used = customengine.Usage(doc, sec.Usage)
	}

	if op == customengine.OpVideo {
		return s.customEngineVideo(ctx, upstream, model, tpl, sec, row, rendered, payload, ctype, used, extra, event)
	}

	media, err := customengine.ExtractResult(payload, ctype, sec.Response.Result, sec.Response.ResultMany)
	if err != nil {
		return nil, nil, errCustomEngine(upstream.Name, err.Error())
	}
	data := make([]map[string]any, 0, len(media))
	format := ""
	total := int64(0)
	for _, m := range media {
		b, ct, err := s.customEngineMedia(ctx, upstream, model, tpl, m, limit)
		if err != nil {
			return nil, nil, errCustomEngine(upstream.Name, err.Error())
		}
		if total += int64(len(b)); total > limit {
			return nil, nil, errCustomEngine(upstream.Name, fmt.Sprintf("the results are larger than the template's limit of %d bytes", limit))
		}
		if format == "" {
			format = strings.TrimPrefix(ct, "image/")
		}
		data = append(data, map[string]any{"b64_json": base64.StdEncoding.EncodeToString(b)})
	}
	out := map[string]any{"created": time.Now().Unix(), "data": data}
	if format != "" && !strings.Contains(format, "/") {
		out["output_format"] = format
	}
	if seed, ok := rendered.Values[customengine.PhSeed]; ok {
		out["seed"] = seed
	}
	b, _ := json.Marshal(out)
	return synthesized(http.StatusOK, "application/json", b, extra), nil, nil
}

// customEngineCall sends the rendered request and returns the engine's 2xx
// answer, capped at the template's response limit.
func (s *Server) customEngineCall(ctx context.Context, upstream *store.Upstream, apiKey string, model *store.Model, sec *customengine.Section, rendered *customengine.Rendered) ([]byte, string, *APIError) {
	return s.customEngineCallWith(ctx, s.customEngineClient(ctx, upstream), upstream, apiKey, model, sec, rendered)
}

// customEngineCallWith is customEngineCall with a given client.
func (s *Server) customEngineCallWith(ctx context.Context, client *http.Client, upstream *store.Upstream, apiKey string, model *store.Model, sec *customengine.Section, rendered *customengine.Rendered) ([]byte, string, *APIError) {
	timeout := customEngineTimeout(sec)
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := s.customEngineRequest(callCtx, upstream, apiKey, model.Name, rendered, client)
	if err != nil {
		return nil, "", ErrUpstreamUnavailable(upstream.Name).WithReason(err.Error())
	}
	timedOut := func() bool {
		return errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	}
	resp, err := client.Do(req)
	if err != nil {
		if timedOut() {
			return nil, "", errCustomEngineTimeout(upstream.Name, timeout)
		}
		if ctx.Err() != nil {
			return nil, "", ErrUpstreamUnavailable(upstream.Name)
		}
		s.Metrics.UpstreamErrors.WithLabelValues(upstream.Name, "unreachable").Inc()
		if errors.Is(err, errRedirectElsewhere) {
			return nil, "", errCustomEngine(upstream.Name, errRedirectElsewhere.Error())
		}
		return nil, "", errCustomEngine(upstream.Name, "the engine could not be reached")
	}
	defer func() { _ = resp.Body.Close() }()
	limit := sec.Limits.ResponseCap()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if timedOut() {
			return nil, "", errCustomEngineTimeout(upstream.Name, timeout)
		}
		return nil, "", ErrUpstreamUnavailable(upstream.Name)
	}
	ctype := resp.Header.Get("Content-Type")
	switch {
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return nil, "", errCustomEngineRefused(customengine.ErrorMessage(payload, sec.Response.Error))
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		s.Metrics.UpstreamErrors.WithLabelValues(upstream.Name, strconv.Itoa(resp.StatusCode)).Inc()
		return nil, "", errCustomEngine(upstream.Name, "HTTP "+strconv.Itoa(resp.StatusCode)+": "+customengine.ErrorMessage(payload, sec.Response.Error))
	}
	if int64(len(payload)) > limit {
		return nil, "", errCustomEngine(upstream.Name, fmt.Sprintf("the answer is larger than the template's limit of %d bytes", limit))
	}
	return payload, ctype, nil
}

// customEngineRequest builds the call for a rendered request: the
// upstream's credential and URL (the adapter's Prepare) plus the template's
// non-secret headers, which never replace the credential.
func (s *Server) customEngineRequest(ctx context.Context, upstream *store.Upstream, apiKey, modelName string, rendered *customengine.Rendered, client *http.Client) (*http.Request, error) {
	providerAdapter, err := adapter.Get(upstream.AdapterType)
	if err != nil {
		return nil, err
	}
	prepared, err := providerAdapter.Prepare(adapter.Upstream{
		ID: upstream.ID, Name: upstream.Name, BaseURL: upstream.BaseURL, APIKey: apiKey, AdapterType: upstream.AdapterType,
	}, &adapter.Request{Method: rendered.Method, Path: rendered.Path, Header: http.Header{}, Body: rendered.Body, Model: modelName, Context: ctx, Client: client})
	if err != nil {
		return nil, err
	}
	var rd io.Reader
	if len(rendered.Body) > 0 {
		rd = bytes.NewReader(rendered.Body)
	}
	req, err := http.NewRequestWithContext(ctx, rendered.Method, prepared.URL, rd)
	if err != nil {
		return nil, err
	}
	req.Header = prepared.Header
	for k, v := range rendered.Headers {
		if req.Header.Get(k) == "" {
			req.Header.Set(k, v)
		}
	}
	if rendered.ContentType != "" {
		req.Header.Set("Content-Type", rendered.ContentType)
	}
	return req, nil
}

// customEngineMedia returns one result's bytes, fetching a URL result under
// the host rule (the upstream's own host with its credential, a
// fetch_hosts entry without).
func (s *Server) customEngineMedia(ctx context.Context, upstream *store.Upstream, model *store.Model, tpl *customengine.Template, m customengine.Media, limit int64) ([]byte, string, error) {
	data, ct := m.Bytes, m.ContentType
	if m.URL != "" {
		res, err := mediajob.CustomEngineFetch(ctx, s.mediaCaller(model), s.upstreamHTTPClient(ctx), tpl.FetchHosts, m.URL, limit)
		if err != nil {
			return nil, "", err
		}
		defer func() { _ = res.Body.Close() }()
		if data, err = io.ReadAll(res.Body); err != nil {
			return nil, "", err
		}
		ct = res.ContentType
	}
	if len(data) == 0 {
		return nil, "", errors.New("the result is empty")
	}
	if sniffed := http.DetectContentType(data); sniffed != "application/octet-stream" && !strings.HasPrefix(sniffed, "text/") {
		ct = sniffed
	}
	return data, ct, nil
}

// customEngineVideo answers a video create: a Janus media job (adopted by
// adoptMediaJob through the returned adapter), billed per second when it
// finishes.
func (s *Server) customEngineVideo(ctx context.Context, upstream *store.Upstream, model *store.Model, tpl *customengine.Template, sec *customengine.Section,
	row *store.CustomEngineModel, rendered *customengine.Rendered, payload []byte, ctype string, used map[string]float64, extra map[string]string, event *store.UsageEvent,
) (*http.Response, mediajob.Adapter, *APIError) {
	vals := rendered.Values
	ref := customengine.NewJobRef(tpl, sec, "", model.Name, row.Version)
	job := &customEngineJob{engineBody: payload}
	if sec.Response.Mode == "job" {
		ref.Sync = false
		// Read the job id now: a create answer Janus cannot follow is the
		// engine's fault, never relayed as it is.
		if _, _, err := mediajob.CustomEngineAdopt(ref, payload); err != nil {
			return nil, nil, errCustomEngine(upstream.Name, err.Error())
		}
	} else {
		ref.Sync = true
		media, err := customengine.ExtractResult(payload, ctype, sec.Response.Result, "")
		if err != nil {
			return nil, nil, errCustomEngine(upstream.Name, err.Error())
		}
		b, ct, err := s.customEngineMedia(ctx, upstream, model, tpl, media[0], sec.Limits.ResponseCap())
		if err != nil {
			return nil, nil, errCustomEngine(upstream.Name, err.Error())
		}
		job.result = &customengine.Media{Bytes: b, ContentType: ct}
		job.engineBody = nil
	}
	job.Adapter = mediajob.CustomEngineFor(ref)

	// Billed per second: what the engine reports, else the length the
	// template makes (seconds, or frames at fps).
	secs, fromEngine := used["seconds"], true
	if secs <= 0 {
		fromEngine = false
		secs, _ = numberOf(vals[customengine.PhSeconds])
		if secs <= 0 {
			frames, fok := numberOf(vals[customengine.PhFrames])
			fps, pok := numberOf(vals[customengine.PhFPS])
			if fok && pok && fps > 0 {
				secs = sec.Limits.SecondsFor(int(frames), fps)
			}
		}
	}
	w, _ := numberOf(vals[customengine.PhWidth])
	h, _ := numberOf(vals[customengine.PhHeight])
	if secs > 0 {
		src := usage.MeasureRequest
		if fromEngine {
			src = usage.MeasureResponse
			job.seconds = secs
		}
		event.Measured = &usage.UnitUse{Base: usage.LineVideoSecond, Quantity: secs, Attrs: map[string]string{}, Source: src}
		if h > 0 && w > 0 {
			event.Measured.Attrs["resolution"] = strconv.Itoa(int(min(w, h))) + "p"
		}
	}
	obj := map[string]any{}
	if secs > 0 {
		obj["seconds"] = strconv.FormatFloat(secs, 'f', -1, 64)
	}
	if w > 0 && h > 0 {
		obj["size"] = strconv.Itoa(int(w)) + "x" + strconv.Itoa(int(h))
	}
	job.object, _ = json.Marshal(obj)
	answer := map[string]any{"object": "video", "status": mediajob.StateQueued, "progress": 0, "model": event.RequestedModelName, "created_at": time.Now().Unix()}
	for k, v := range obj {
		answer[k] = v
	}
	b, _ := json.Marshal(answer)
	return synthesized(http.StatusOK, "application/json", b, extra), job, nil
}

// customEngineVideoObject keeps only Janus's own fields of a custom engine
// job's recorded object: the engine's answers are never shown.
func customEngineVideoObject(object string) map[string]any {
	out := map[string]any{}
	var rec map[string]any
	if json.Unmarshal([]byte(object), &rec) == nil {
		for _, k := range []string{"seconds", "size"} {
			if v, ok := rec[k]; ok {
				out[k] = v
			}
		}
	}
	return out
}
