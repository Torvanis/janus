package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/comfyui"
	"github.com/torvanis/janus/internal/mediajob"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// ComfyUI workflow templates as models.
//
// A request to a ComfyUI model goes through the whole proxy pipeline (auth,
// grants, rules, rate limits, quotas, Security Gateway, Child Safety) like
// any other. Where another upstream gets one HTTP call, a ComfyUI upstream
// gets comfySend: Janus fills the administrator's template with the
// request, queues it (POST /prompt), and then
//
//   - images (and audio): waits for it (GET /history), fetches the files
//     (GET /view) and answers in the OpenAI shape. That answer is relayed
//     by relayBuffered like any engine's, so image safety, response_format=url
//     (kept files) and per-image metering apply unchanged;
//   - video: answers at once with a job the media-job follower runs
//     (mediajob.ComfyUI), billed per second when it finishes.
//
// Callers never send a workflow: only the fields a template maps.

// comfyPollSchedule is how often a synchronous wait asks for the result:
// quickly at first (small images finish in seconds), then backing off.
func comfyPollDelay(elapsed time.Duration) time.Duration {
	switch {
	case elapsed < 10*time.Second:
		return 400 * time.Millisecond
	case elapsed < time.Minute:
		return time.Second
	default:
		return 2 * time.Second
	}
}

// comfyMaxResultBytes bounds what one synchronous answer may carry.
const comfyMaxResultBytes = 64 << 20

// comfyTemplate is a template ready to run.
type comfyTemplate struct {
	row    *store.ComfyWorkflow
	graph  comfyui.Graph
	config comfyui.Config
}

func parseComfyTemplate(w *store.ComfyWorkflow) (*comfyTemplate, error) {
	g, err := comfyui.ParseGraph([]byte(w.Workflow))
	if err != nil {
		return nil, err
	}
	var c comfyui.Config
	if w.Config != "" {
		if err := json.Unmarshal([]byte(w.Config), &c); err != nil {
			return nil, err
		}
	}
	return &comfyTemplate{row: w, graph: g, config: c}, nil
}

// comfyClient is Janus's own client for a ComfyUI upstream: the upstream's
// header policy (ownUpstreamClient) and its credential as a bearer token
// for an authenticating proxy in front of ComfyUI.
func (s *Server) comfyClient(ctx context.Context, upstream *store.Upstream, apiKey string) comfyui.Client {
	h := http.Header{}
	if apiKey != "" {
		h.Set("Authorization", "Bearer "+apiKey)
	}
	return comfyui.Client{D: comfyui.HTTPDoer{BaseURL: upstream.BaseURL, Client: s.ownUpstreamClient(ctx, upstream.ID, upstream.BaseURL), Header: h}}
}

// comfyRequest is a caller's request read from JSON or a multipart form.
type comfyRequest struct {
	fields map[string]any
	image  []byte
	// imageName is the input image's file name; mask is an edit's mask
	// file (custom engines place both).
	imageName string
	mask      []byte
}

func (q comfyRequest) str(keys ...string) (string, bool) {
	for _, k := range keys {
		switch v := q.fields[k].(type) {
		case string:
			return v, true
		case float64:
			return strconv.FormatFloat(v, 'f', -1, 64), true
		}
	}
	return "", false
}

func (q comfyRequest) num(keys ...string) (*float64, string, error) {
	for _, k := range keys {
		v, ok := q.fields[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case float64:
			return &t, k, nil
		case string:
			if strings.TrimSpace(t) == "" {
				continue
			}
			f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
			if err != nil {
				return nil, k, errors.New(k + " must be a number")
			}
			return &f, k, nil
		default:
			return nil, k, errors.New(k + " must be a number")
		}
	}
	return nil, "", nil
}

func (q comfyRequest) integer(keys ...string) (*int, string, error) {
	f, k, err := q.num(keys...)
	if err != nil || f == nil {
		return nil, k, err
	}
	if *f != float64(int64(*f)) || *f > 1<<40 || *f < -(1<<40) {
		return nil, k, errors.New(k + " must be a whole number")
	}
	i := int(*f)
	return &i, k, nil
}

// readComfyRequest reads JSON, or a multipart form (images/edits, video
// with an input_reference) with its first image file.
func readComfyRequest(contentType string, body []byte) (comfyRequest, error) {
	q := comfyRequest{fields: map[string]any{}}
	mt, params, _ := mime.ParseMediaType(contentType)
	if strings.HasPrefix(mt, "multipart/") {
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for i := 0; i < 200; i++ {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return q, errors.New("the form could not be read: " + err.Error())
			}
			name := strings.TrimSuffix(part.FormName(), "[]")
			if part.FileName() != "" {
				data, err := io.ReadAll(io.LimitReader(part, 50<<20))
				if err != nil {
					return q, err
				}
				if q.image == nil && (name == "image" || name == "input_reference" || name == "reference_image") {
					q.image, q.imageName = data, part.FileName()
				}
				if q.mask == nil && name == "mask" {
					q.mask = data
				}
				continue
			}
			v, _ := io.ReadAll(io.LimitReader(part, 1<<20))
			q.fields[name] = string(v)
		}
		return q, nil
	}
	if err := json.Unmarshal(body, &q.fields); err != nil {
		return q, errors.New("the request body is not a JSON object")
	}
	return q, nil
}

// comfyInputs turns the request into template inputs.
func comfyInputs(q comfyRequest, promptKeys ...string) (comfyui.Inputs, *APIError) {
	var in comfyui.Inputs
	bad := func(param, msg string) (comfyui.Inputs, *APIError) {
		return in, ErrInvalidRequest(msg).WithParam(param)
	}
	in.Prompt, _ = q.str(promptKeys...)
	if v, ok := q.str("negative_prompt"); ok {
		in.NegativePrompt = &v
	}
	if size, ok := q.str("size"); ok && size != "" && size != "auto" {
		w, h, found := strings.Cut(strings.ToLower(size), "x")
		wi, e1 := strconv.Atoi(strings.TrimSpace(w))
		hi, e2 := strconv.Atoi(strings.TrimSpace(h))
		if !found || e1 != nil || e2 != nil || wi <= 0 || hi <= 0 {
			return bad("size", "size must be WIDTHxHEIGHT, for example 1024x1024.")
		}
		in.Width, in.Height = &wi, &hi
	}
	for _, f := range []struct {
		dst  **int
		keys []string
	}{{&in.Width, []string{"width"}}, {&in.Height, []string{"height"}}, {&in.Batch, []string{"n"}},
		{&in.Steps, []string{"steps", "num_inference_steps"}}, {&in.Frames, []string{"num_frames", "frames"}}} {
		v, k, err := q.integer(f.keys...)
		if err != nil {
			return bad(k, err.Error()+".")
		}
		if v != nil {
			*f.dst = v
		}
	}
	if v, k, err := q.integer("seed"); err != nil {
		return bad(k, err.Error()+".")
	} else if v != nil {
		s := int64(*v)
		in.Seed = &s
	}
	for _, f := range []struct {
		dst  **float64
		keys []string
	}{{&in.CFG, []string{"guidance_scale", "cfg_scale", "cfg"}}, {&in.Denoise, []string{"strength", "denoise"}},
		{&in.FPS, []string{"fps"}}, {&in.Seconds, []string{"seconds", "duration"}}} {
		v, k, err := q.num(f.keys...)
		if err != nil {
			return bad(k, err.Error()+".")
		}
		if v != nil {
			*f.dst = v
		}
	}
	return in, nil
}

// comfyEndpointFits checks the endpoint matches what the template makes.
func comfyEndpointFits(modality, method, path string) bool {
	p := strings.TrimRight(path, "/")
	if method != http.MethodPost {
		return false
	}
	switch modality {
	case comfyui.ModalityImage:
		return strings.HasSuffix(p, "/images/generations") || strings.HasSuffix(p, "/images/edits")
	case comfyui.ModalityVideo:
		return p == "/v1/videos"
	case comfyui.ModalityAudio:
		return strings.HasSuffix(p, "/audio/speech")
	}
	return false
}

func comfyEndpointFor(modality string) string {
	return map[string]string{comfyui.ModalityImage: "/v1/images/generations (or /v1/images/edits)",
		comfyui.ModalityVideo: "/v1/videos", comfyui.ModalityAudio: "/v1/audio/speech"}[modality]
}

// errComfyBusy refuses work while the engine's queue is full.
func errComfyBusy(name string, n int) *APIError {
	e := newError(http.StatusServiceUnavailable, CodeUpstreamDown, "server_error",
		"The ComfyUI engine "+name+" is busy ("+strconv.Itoa(n)+" jobs running or waiting). Retry shortly.")
	e.RetryAfter = 30
	return e
}

// errComfyTimeout: the engine did not finish in time; the prompt was cancelled.
func errComfyTimeout(name string, d time.Duration) *APIError {
	return newError(http.StatusGatewayTimeout, CodeUpstreamDown, "server_error",
		"The ComfyUI engine "+name+" did not finish within "+strconv.Itoa(int(d.Seconds()))+" seconds, so Janus cancelled the job. Retry, or ask an administrator to raise the workflow's time limit.")
}

func errComfyEngine(name, msg string) *APIError {
	return newError(http.StatusBadGateway, CodeUpstreamDown, "server_error", "The ComfyUI engine "+name+" could not run the workflow: "+msg)
}

// comfyRun is one queued prompt.
type comfyRun struct {
	promptID string
	resolved comfyui.Resolved
}

// comfyStart fills the template and queues it.
func (s *Server) comfyStart(ctx context.Context, cl comfyui.Client, upName string, t *comfyTemplate, in comfyui.Inputs, image []byte) (*comfyRun, *APIError) {
	if n := t.config.Limits.MaxQueue; n > 0 {
		if q, err := cl.Queue(ctx); err == nil && q.Len() >= n {
			return nil, errComfyBusy(upName, q.Len())
		}
	}
	promptID := store.NewID()
	if len(image) > 0 {
		if !t.config.Mapped(comfyui.ParamImage) {
			return nil, ErrInvalidRequest("The model " + t.row.Name + " does not take an input image.").WithParam("image")
		}
		ct := http.DetectContentType(image)
		if !strings.HasPrefix(ct, "image/") {
			return nil, ErrInvalidRequest("The input image is not a PNG, JPEG, WebP or GIF image.").WithParam("image")
		}
		name, err := cl.UploadImage(ctx, "janus_"+strings.ReplaceAll(promptID, "-", "")+mediaExt(ct), image)
		if err != nil {
			return nil, errComfyEngine(upName, err.Error())
		}
		in.Image = name
	}
	g, res, err := comfyui.Fill(t.graph, t.config, in, "janus/"+strings.ReplaceAll(promptID, "-", "")[:12])
	if err != nil {
		var ie *comfyui.InputError
		if errors.As(err, &ie) {
			return nil, ErrInvalidRequest(ie.Message + ".").WithParam(ie.Param)
		}
		return nil, ErrInvalidRequest(err.Error())
	}
	if err := cl.Submit(ctx, g, promptID, "janus"); err != nil {
		var se *comfyui.SubmitError
		if errors.As(err, &se) {
			return nil, errComfyEngine(upName, se.Message)
		}
		return nil, ErrUpstreamUnavailable(upName)
	}
	return &comfyRun{promptID: promptID, resolved: res}, nil
}

// comfyFile is one fetched result.
type comfyFile struct {
	data        []byte
	contentType string
}

// comfyWait waits for a prompt, fetches its result files and forgets the
// prompt on the engine. On timeout or a caller that left, the prompt is
// cancelled on the engine.
func (s *Server) comfyWait(ctx context.Context, cl comfyui.Client, upName string, t *comfyTemplate, run *comfyRun, timeout time.Duration) ([]comfyFile, time.Duration, *APIError) {
	started := time.Now()
	deadline := started.Add(timeout)
	cancelAtEngine := func() {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := cl.Cancel(bg, run.promptID); err != nil {
			s.Logger.WarnContext(bg, "cancel a ComfyUI prompt", "error", err.Error(), "prompt_id", run.promptID)
		}
	}
	for {
		h, found, err := cl.History(ctx, run.promptID)
		if err == nil && found {
			defer func() {
				bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				_ = cl.Forget(bg, run.promptID)
			}()
			if !h.Succeeded() {
				return nil, 0, errComfyEngine(upName, h.Failure())
			}
			refs := h.Files(t.config.Outputs, t.row.Modality)
			if len(refs) == 0 {
				return nil, 0, errComfyEngine(upName, "the workflow finished but its output node made no "+t.row.Modality+" file")
			}
			var out []comfyFile
			total := 0
			for _, ref := range refs {
				resp, err := cl.View(ctx, ref)
				if err != nil {
					return nil, 0, errComfyEngine(upName, "an output file could not be read: "+err.Error())
				}
				data, rerr := io.ReadAll(io.LimitReader(resp.Body, comfyMaxResultBytes+1))
				ct := resp.Header.Get("Content-Type")
				_ = resp.Body.Close()
				if rerr != nil {
					return nil, 0, errComfyEngine(upName, "an output file could not be read")
				}
				total += len(data)
				if total > comfyMaxResultBytes {
					return nil, 0, errComfyEngine(upName, "the results are larger than 64 MB")
				}
				if sniffed := http.DetectContentType(data); sniffed != "application/octet-stream" && !strings.HasPrefix(sniffed, "text/") {
					ct = sniffed
				}
				out = append(out, comfyFile{data: data, contentType: ct})
			}
			return out, h.EngineTime(), nil
		}
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.Logger.WarnContext(ctx, "read ComfyUI history", "error", err.Error(), "prompt_id", run.promptID)
		}
		if ctx.Err() != nil {
			cancelAtEngine()
			return nil, 0, ErrUpstreamUnavailable(upName)
		}
		if time.Now().After(deadline) {
			cancelAtEngine()
			return nil, 0, errComfyTimeout(upName, timeout)
		}
		wait := comfyPollDelay(time.Since(started))
		if rem := time.Until(deadline); rem < wait {
			wait = max(rem, 10*time.Millisecond)
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// comfyTimeout is how long a synchronous request waits.
func (s *Server) comfyTimeout(ctx context.Context, t *comfyTemplate) time.Duration {
	total := s.effectiveUpstreamTimeouts(ctx).Total
	if total <= 0 {
		total = 10 * time.Minute
	}
	if l := t.config.Limits.TimeoutSeconds; l > 0 && time.Duration(l)*time.Second < total {
		return time.Duration(l) * time.Second
	}
	return total
}

// synthesized makes the response the rest of the pipeline relays.
func synthesized(status int, contentType string, body []byte, extra map[string]string) *http.Response {
	h := http.Header{}
	h.Set("Content-Type", contentType)
	for k, v := range extra {
		h.Set(k, v)
	}
	return &http.Response{StatusCode: status, Status: strconv.Itoa(status) + " " + http.StatusText(status), Header: h,
		Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), ProtoMajor: 1, ProtoMinor: 1}
}

// comfySend runs a request on a ComfyUI upstream in place of the single
// upstream call other adapters make.
func (s *Server) comfySend(ctx context.Context, r *http.Request, upstream *store.Upstream, apiKey string, model *store.Model, requestedModel string, event *store.UsageEvent, body []byte) (*http.Response, *APIError) {
	w, err := s.Store.ComfyWorkflowByName(ctx, model.UpstreamID, model.Name)
	if err != nil {
		return nil, ErrUpstreamUnavailable(upstream.Name).WithReason("The model " + model.PublicName() + " has no ComfyUI workflow; an administrator removed it.")
	}
	t, err := parseComfyTemplate(w)
	if err != nil {
		return nil, ErrUpstreamUnavailable(upstream.Name).WithReason("The workflow of " + model.PublicName() + " cannot be read: " + err.Error())
	}
	if !comfyEndpointFits(w.Modality, r.Method, event.EndpointPath) {
		return nil, ErrInvalidRequest("The model " + requestedModel + " is a ComfyUI " + w.Modality + " workflow; call " + comfyEndpointFor(w.Modality) + ".")
	}
	q, rerr := readComfyRequest(r.Header.Get("Content-Type"), body)
	if rerr != nil {
		return nil, ErrInvalidRequest(rerr.Error() + ".")
	}
	promptKeys := []string{"prompt"}
	if w.Modality == comfyui.ModalityAudio {
		promptKeys = []string{"input", "prompt"}
	}
	in, apiErr := comfyInputs(q, promptKeys...)
	if apiErr != nil {
		return nil, apiErr
	}
	if strings.HasSuffix(strings.TrimRight(event.EndpointPath, "/"), "/images/edits") && len(q.image) == 0 {
		return nil, ErrInvalidRequest("An image edit needs an input image (form field image).").WithParam("image")
	}
	// The answer is one buffered body, whatever the caller asked for.
	event.Streaming = false
	cl := s.comfyClient(ctx, upstream, apiKey)
	run, apiErr := s.comfyStart(ctx, cl, upstream.Name, t, in, q.image)
	if apiErr != nil {
		return nil, apiErr
	}
	res := run.resolved

	if w.Modality == comfyui.ModalityVideo {
		// Billed per second when the job finishes, for the length the
		// template makes.
		if res.Seconds > 0 {
			event.Measured = &usage.UnitUse{Base: usage.LineVideoSecond, Quantity: res.Seconds,
				Attrs: map[string]string{}, Source: usage.MeasureRequest}
			if res.Height > 0 {
				event.Measured.Attrs["resolution"] = strconv.Itoa(min(res.Width, res.Height)) + "p"
			}
		}
		obj := map[string]any{
			"id": mediajob.ComfyUIJobID(run.promptID, comfyui.ModalityVideo, t.config.Outputs), "object": "video",
			"status": mediajob.StateQueued, "progress": 0, "model": requestedModel, "created_at": time.Now().Unix(),
		}
		if res.Seconds > 0 {
			obj["seconds"] = strconv.FormatFloat(res.Seconds, 'f', -1, 64)
		}
		if res.Width > 0 {
			obj["size"] = strconv.Itoa(res.Width) + "x" + strconv.Itoa(res.Height)
		}
		if res.SeedSet {
			obj["seed"] = res.Seed
		}
		b, _ := json.Marshal(obj)
		return synthesized(http.StatusOK, "application/json", b, nil), nil
	}

	files, engine, apiErr := s.comfyWait(ctx, cl, upstream.Name, t, run, s.comfyTimeout(ctx, t))
	if apiErr != nil {
		return nil, apiErr
	}
	extra := map[string]string{}
	if engine > 0 {
		extra["X-Janus-Engine-Ms"] = strconv.FormatInt(engine.Milliseconds(), 10)
	}
	if w.Modality == comfyui.ModalityAudio {
		f := files[0]
		ct := f.contentType
		if !strings.HasPrefix(ct, "audio/") {
			ct = "application/octet-stream"
		}
		return synthesized(http.StatusOK, ct, f.data, extra), nil
	}
	data := make([]map[string]any, 0, len(files))
	for _, f := range files {
		data = append(data, map[string]any{"b64_json": base64.StdEncoding.EncodeToString(f.data)})
	}
	out := map[string]any{"created": time.Now().Unix(), "data": data}
	if res.SeedSet {
		out["seed"] = res.Seed
	}
	if len(files) > 0 {
		out["output_format"] = strings.TrimPrefix(files[0].contentType, "image/")
	}
	b, _ := json.Marshal(out)
	return synthesized(http.StatusOK, "application/json", b, extra), nil
}

// isComfyUpstream reports a ComfyUI upstream.
func isComfyUpstream(up *store.Upstream) bool {
	return up != nil && up.AdapterType == adapter.ComfyUIType
}
