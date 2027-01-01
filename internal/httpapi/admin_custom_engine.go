package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/mediajob"
	"github.com/torvanis/janus/internal/store"
)

// Admin: custom engine templates (Upstreams → a custom engine upstream →
// Models). Each template is a model of its upstream: saving one runs
// discovery so the model appears (pending approval, like any discovered
// model) for the administrator to price, enable and grant. The test
// endpoints run a template once against the engine and show what was sent,
// what came back and what Janus would answer; they are never billed and
// make no usage rows or media jobs.

func (s *Server) mountCustomEngineAdminRoutes(r chi.Router) {
	r.Get("/admin/upstreams/{id}/custom-engine/models", s.handleListCustomEngineModels)
	r.Post("/admin/upstreams/{id}/custom-engine/models", s.gateCreate("model", s.handleCreateCustomEngineModel))
	r.Put("/admin/upstreams/{id}/custom-engine/models/{mid}", s.handleUpdateCustomEngineModel)
	r.Delete("/admin/upstreams/{id}/custom-engine/models/{mid}", s.handleDeleteCustomEngineModel)
	r.Post("/admin/upstreams/{id}/custom-engine/models/{mid}/test", s.handleTestCustomEngineModel)
	r.Post("/admin/upstreams/{id}/custom-engine/test", s.handleTestCustomEngineTemplate)
	r.Get("/admin/upstreams/{id}/custom-engine/engine-models", s.handleCustomEngineEngineModels)
	r.Get("/admin/custom-engine/presets", s.handleCustomEnginePresets)
	r.Post("/admin/custom-engine/import-curl", s.handleCustomEngineImportCurl)
}

// Test limits.
const (
	customEngineTestMaxWait       = 10 * time.Minute
	customEngineTestRawLimit      = 64 << 10
	customEngineTestImagePreview  = 2 << 20
	customEngineTestVideoPreview  = 10 << 20
	customEngineTestDefaultPrompt = "a red ball on a white table"
	customEngineTestDefaultSide   = 256
)

// customEngineModelView is a template as the admin UI reads it.
type customEngineModelView struct {
	ID          string          `json:"id"`
	UpstreamID  string          `json:"upstream_id"`
	Name        string          `json:"name"`
	DisplayName string          `json:"display_name"`
	Description string          `json:"description"`
	Template    json.RawMessage `json:"template"`
	Operations  []string        `json:"operations"`
	Warnings    []string        `json:"warnings"`
	Version     int             `json:"version"`
	ModelID     string          `json:"model_id,omitempty"`
	ModelStatus string          `json:"model_status,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// templateOperations lists the operations a template describes, in display
// order.
func templateOperations(t *customengine.Template) []string {
	out := []string{}
	for _, op := range customengine.Operations {
		if t.Section(op) != nil {
			out = append(out, op)
		}
	}
	return out
}

func (s *Server) customEngineModelView(ctx context.Context, m *store.CustomEngineModel) customEngineModelView {
	v := customEngineModelView{ID: m.ID, UpstreamID: m.UpstreamID, Name: m.Name, DisplayName: m.DisplayName, Description: m.Description,
		Template: json.RawMessage(m.Template), Operations: []string{}, Warnings: []string{}, Version: m.Version,
		CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt}
	if t, err := customengine.Parse([]byte(m.Template)); err == nil {
		v.Operations = templateOperations(t)
	}
	if !json.Valid(v.Template) {
		v.Template = json.RawMessage(`{}`)
	}
	_ = json.Unmarshal([]byte(m.Warnings), &v.Warnings)
	if v.Warnings == nil {
		v.Warnings = []string{}
	}
	if mod, err := s.Store.ModelByUpstreamAndName(ctx, m.UpstreamID, m.Name); err == nil {
		v.ModelID, v.ModelStatus = mod.ID, mod.Status
	}
	return v
}

// customEngineUpstream loads the {id} upstream; 404 unless it is a custom
// engine one.
func (s *Server) customEngineUpstream(w http.ResponseWriter, r *http.Request) *store.Upstream {
	up, err := s.Store.UpstreamByID(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && !isCustomEngineUpstream(up)) {
		WriteError(w, r, ErrNotFoundf("That custom engine upstream"))
		return nil
	}
	if err != nil {
		WriteError(w, r, err)
		return nil
	}
	return up
}

func (s *Server) customEngineModelOf(w http.ResponseWriter, r *http.Request, up *store.Upstream) *store.CustomEngineModel {
	row, err := s.Store.GetCustomEngineModel(r.Context(), chi.URLParam(r, "mid"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && row.UpstreamID != up.ID) {
		WriteError(w, r, ErrNotFoundf("That custom engine model"))
		return nil
	}
	if err != nil {
		WriteError(w, r, err)
		return nil
	}
	return row
}

func (s *Server) handleListCustomEngineModels(w http.ResponseWriter, r *http.Request) {
	up := s.customEngineUpstream(w, r)
	if up == nil {
		return
	}
	rows, err := s.Store.ListCustomEngineModels(r.Context(), up.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	views := make([]customEngineModelView, 0, len(rows))
	for _, row := range rows {
		views = append(views, s.customEngineModelView(r.Context(), row))
	}
	WriteJSON(w, http.StatusOK, map[string]any{"models": views})
}

// customEnginePayload is a create or update. Template may be the JSON
// object itself or a string holding it (pasted text).
type customEnginePayload struct {
	Name        string          `json:"name"`
	DisplayName string          `json:"display_name"`
	Description string          `json:"description"`
	Template    json.RawMessage `json:"template"`
}

// rawTemplate unwraps a template given as an object or as a JSON string.
func rawTemplate(raw json.RawMessage) []byte {
	b := bytes.TrimSpace(raw)
	var text string
	if len(b) > 0 && b[0] == '"' && json.Unmarshal(b, &text) == nil {
		return []byte(strings.TrimSpace(text))
	}
	return b
}

// checkCustomEngineTemplate parses and validates a template. It returns the
// template, its canonical JSON and the warnings, or the problems refusing
// it.
func checkCustomEngineTemplate(raw []byte) (*customengine.Template, []byte, []string, []customengine.Problem) {
	t, err := customengine.Parse(raw)
	if err != nil {
		return nil, nil, nil, []customengine.Problem{{Where: "template", Message: err.Error()}}
	}
	warnings, err := customengine.Validate(t)
	var inv *customengine.InvalidError
	if errors.As(err, &inv) {
		return nil, nil, nil, inv.Problems
	}
	if err != nil {
		return nil, nil, nil, []customengine.Problem{{Where: "template", Message: err.Error()}}
	}
	canonical, err := t.Marshal()
	if err != nil {
		return nil, nil, nil, []customengine.Problem{{Where: "template", Message: err.Error()}}
	}
	if warnings == nil {
		warnings = []string{}
	}
	return t, canonical, warnings, nil
}

// customEngineProblemsError is the 400 refusing a template: the usual error
// envelope with every problem listed.
type customEngineProblemsError struct {
	*APIError
	Problems []customengine.Problem `json:"problems"`
}

func writeCustomEngineProblems(w http.ResponseWriter, problems []customengine.Problem) {
	first := problems[0]
	msg := strings.TrimSuffix(first.Message, ".")
	if first.Where != "" {
		msg = first.Where + ": " + msg
	}
	if len(problems) > 1 {
		msg = fmt.Sprintf("The template has %d problems; the first: %s.", len(problems), msg)
	} else {
		msg = "The template is not valid: " + msg + "."
	}
	apiErr := ErrInvalidRequest(msg).WithParam("template")
	WriteJSON(w, apiErr.Status(), map[string]any{"error": customEngineProblemsError{APIError: apiErr, Problems: problems}})
}

func (s *Server) saveCustomEngineModel(w http.ResponseWriter, r *http.Request, up *store.Upstream, existing *store.CustomEngineModel) {
	var p customEnginePayload
	if err := decodeJSON(r, &p); err != nil {
		WriteError(w, r, err)
		return
	}
	t, canonical, warnings, problems := checkCustomEngineTemplate(rawTemplate(p.Template))
	if len(problems) > 0 {
		writeCustomEngineProblems(w, problems)
		return
	}
	warnJSON, _ := json.Marshal(warnings)
	row := &store.CustomEngineModel{UpstreamID: up.ID, Name: strings.TrimSpace(p.Name), DisplayName: strings.TrimSpace(p.DisplayName),
		Description: strings.TrimSpace(p.Description), Template: string(canonical), Warnings: string(warnJSON)}
	if u := UserFrom(r.Context()); u != nil {
		row.CreatedBy = u.ID
	}
	var err error
	action, status := "custom_engine_model_created", http.StatusCreated
	if existing != nil {
		row.ID = existing.ID
		err = s.Store.UpdateCustomEngineModel(r.Context(), row)
		action, status = "custom_engine_model_updated", http.StatusOK
	} else {
		err = s.Store.CreateCustomEngineModel(r.Context(), row)
	}
	var ve *store.ValidationError
	if errors.As(err, &ve) {
		WriteError(w, r, ErrInvalidRequest(strings.TrimSuffix(ve.Message, ".")+".").WithParam(ve.Field))
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, ErrNotFoundf("That custom engine model"))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	ops := templateOperations(t)
	var old any
	if existing != nil {
		old = map[string]any{"name": existing.Name, "version": existing.Version}
	}
	s.audit(r, action, "custom_engine_model", row.ID, old, map[string]any{"upstream_id": up.ID, "name": row.Name, "operations": ops, "version": row.Version})
	s.rediscoverComfy(r, up)
	saved, _ := s.Store.GetCustomEngineModel(r.Context(), row.ID)
	if saved == nil {
		saved = row
	}
	WriteJSON(w, status, map[string]any{"model": s.customEngineModelView(r.Context(), saved)})
}

func (s *Server) handleCreateCustomEngineModel(w http.ResponseWriter, r *http.Request) {
	if up := s.customEngineUpstream(w, r); up != nil {
		s.saveCustomEngineModel(w, r, up, nil)
	}
}

func (s *Server) handleUpdateCustomEngineModel(w http.ResponseWriter, r *http.Request) {
	up := s.customEngineUpstream(w, r)
	if up == nil {
		return
	}
	if existing := s.customEngineModelOf(w, r, up); existing != nil {
		s.saveCustomEngineModel(w, r, up, existing)
	}
}

func (s *Server) handleDeleteCustomEngineModel(w http.ResponseWriter, r *http.Request) {
	up := s.customEngineUpstream(w, r)
	if up == nil {
		return
	}
	row := s.customEngineModelOf(w, r, up)
	if row == nil {
		return
	}
	if err := s.Store.DeleteCustomEngineModel(r.Context(), up.ID, row.ID); err != nil {
		WriteError(w, r, err)
		return
	}
	s.audit(r, "custom_engine_model_deleted", "custom_engine_model", row.ID, map[string]any{"upstream_id": up.ID, "name": row.Name, "version": row.Version}, nil)
	s.rediscoverComfy(r, up)
	w.WriteHeader(http.StatusNoContent)
}

// --- presets and curl import ---------------------------------------------------------

func (s *Server) handleCustomEnginePresets(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, customengine.Presets())
}

func (s *Server) handleCustomEngineImportCurl(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Curl      string `json:"curl"`
		Operation string `json:"operation"`
	}
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if body.Operation == "" {
		body.Operation = customengine.OpImage
	}
	if !slices.Contains(customengine.Operations, body.Operation) {
		WriteError(w, r, ErrInvalidRequest("Unknown operation "+body.Operation+"; known: "+strings.Join(customengine.Operations, ", ")+".").WithParam("operation"))
		return
	}
	sec, guesses, warnings, err := customengine.ImportCurl(body.Curl, body.Operation)
	if err != nil {
		WriteError(w, r, ErrInvalidRequest("The curl command cannot be read: "+strings.TrimSuffix(err.Error(), ".")+".").WithParam("curl"))
		return
	}
	if guesses == nil {
		guesses = []customengine.Guess{}
	}
	if warnings == nil {
		warnings = []string{}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"section": sec, "guesses": guesses, "warnings": warnings})
}

// --- engine model list ---------------------------------------------------------------

// handleCustomEngineEngineModels asks the engine which models it serves
// (GET /v1/models, then /models) for the "Add model" picker. An engine that
// does not list its models is not an error: the list is empty and the
// message says why.
func (s *Server) handleCustomEngineEngineModels(w http.ResponseWriter, r *http.Request) {
	up := s.customEngineUpstream(w, r)
	if up == nil {
		return
	}
	key, err := s.Cipher.Decrypt(up.EncryptedKey())
	if err != nil {
		WriteJSON(w, http.StatusOK, map[string]any{"models": []string{}, "message": "The upstream's key cannot be read."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	client := s.customEngineClient(ctx, up)
	message := ""
	for _, path := range []string{"/v1/models", "/models"} {
		ids, msg := s.customEngineListModels(ctx, up, key, client, path)
		if ids != nil {
			WriteJSON(w, http.StatusOK, map[string]any{"models": ids, "message": msg, "source": path})
			return
		}
		if message != "" {
			message += "; "
		}
		message += msg
	}
	WriteJSON(w, http.StatusOK, map[string]any{"models": []string{}, "message": "The engine does not list its models (" + message + "). Type the model name."})
}

func (s *Server) customEngineListModels(ctx context.Context, up *store.Upstream, key string, client *http.Client, path string) ([]string, string) {
	req, err := s.customEngineRequest(ctx, up, key, "", &customengine.Rendered{Method: http.MethodGet, Path: path}, client)
	if err != nil {
		return nil, "GET " + path + ": " + err.Error()
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "GET " + path + ": the engine could not be reached"
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Sprintf("GET %s answered HTTP %d", path, resp.StatusCode)
	}
	ids, ok := parseModelList(body)
	if !ok {
		return nil, "GET " + path + " did not answer with a model list"
	}
	msg := ""
	if len(ids) == 0 {
		msg = "The engine lists no models."
	}
	return ids, msg
}

// parseModelList reads an OpenAI model list ({data:[{id}]}, also
// {models:[…]}) or a plain array of names or objects with id or name.
func parseModelList(body []byte) ([]string, bool) {
	var doc any
	if json.Unmarshal(body, &doc) != nil {
		return nil, false
	}
	var list []any
	switch d := doc.(type) {
	case []any:
		list = d
	case map[string]any:
		found := false
		for _, k := range []string{"data", "models"} {
			if l, ok := d[k].([]any); ok {
				list, found = l, true
				break
			}
		}
		if !found {
			return nil, false
		}
	default:
		return nil, false
	}
	ids := []string{}
	seen := map[string]bool{}
	for _, item := range list {
		var id string
		switch it := item.(type) {
		case string:
			id = it
		case map[string]any:
			if v, ok := it["id"].(string); ok {
				id = v
			} else if v, ok := it["name"].(string); ok {
				id = v
			}
		}
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, true
}

// --- test ----------------------------------------------------------------------------

// customEngineTestInputs override the smallest request a test sends.
type customEngineTestInputs struct {
	Prompt  string   `json:"prompt"`
	Size    string   `json:"size"`
	N       *int     `json:"n"`
	Seconds *float64 `json:"seconds"`
	Frames  *int     `json:"frames"`
	// Image is base64 or a data URL.
	Image string `json:"image"`
	// Input is the text to speak (speech); Texts the texts to embed.
	Input string   `json:"input"`
	Texts []string `json:"texts"`
	// File is the audio to transcribe, base64 or a data URL (default: a
	// generated one-second WAV tone).
	File string `json:"file"`
	// Query and Documents are what a rerank test ranks.
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
}

type customEngineTestPayload struct {
	Operation string                 `json:"operation"`
	Template  json.RawMessage        `json:"template"`
	ModelName string                 `json:"model_name"`
	Inputs    customEngineTestInputs `json:"inputs"`
}

func (s *Server) decodeCustomEngineTest(w http.ResponseWriter, r *http.Request) (*customEngineTestPayload, bool) {
	var p customEngineTestPayload
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &p); err != nil {
			WriteError(w, r, err)
			return nil, false
		}
	}
	return &p, true
}

func (s *Server) handleTestCustomEngineModel(w http.ResponseWriter, r *http.Request) {
	up := s.customEngineUpstream(w, r)
	if up == nil {
		return
	}
	row := s.customEngineModelOf(w, r, up)
	if row == nil {
		return
	}
	p, ok := s.decodeCustomEngineTest(w, r)
	if !ok {
		return
	}
	t, err := customengine.Parse([]byte(row.Template))
	if err != nil {
		WriteError(w, r, ErrInvalidRequest("The saved template cannot be read: "+err.Error()+"."))
		return
	}
	s.runCustomEngineTest(w, r, up, t, row.Name, row.Version, row.ID, p)
}

func (s *Server) handleTestCustomEngineTemplate(w http.ResponseWriter, r *http.Request) {
	up := s.customEngineUpstream(w, r)
	if up == nil {
		return
	}
	p, ok := s.decodeCustomEngineTest(w, r)
	if !ok {
		return
	}
	t, _, _, problems := checkCustomEngineTemplate(rawTemplate(p.Template))
	if len(problems) > 0 {
		writeCustomEngineProblems(w, problems)
		return
	}
	name := strings.TrimSpace(p.ModelName)
	if name == "" {
		name = "test"
	}
	s.runCustomEngineTest(w, r, up, t, name, 0, "", p)
}

// customEngineTestPNG is the input image a test sends when none is given.
func customEngineTestPNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// customEngineTestValues is the smallest request a section accepts: one
// image at the smallest size (the template's minimum, else 256x256,
// snapped to its size multiple), the shortest video its frame rule allows,
// a short prompt; inputs override.
func customEngineTestValues(sec *customengine.Section, op, modelName string, in customEngineTestInputs) (map[string]any, *APIError) {
	v := map[string]any{customengine.PhModel: modelName}
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" {
		prompt = customEngineTestDefaultPrompt
	}
	v[customengine.PhPrompt] = prompt
	placed := sec.Placed()
	if in.Size != "" {
		v[customengine.PhSize] = in.Size
	} else {
		side := func(name string) int {
			n := customEngineTestDefaultSide
			p := sec.Params[name]
			if p.Min != nil {
				n = max(int(math.Ceil(*p.Min)), 1)
			}
			if p.Max != nil && float64(n) > *p.Max {
				n = int(*p.Max)
			}
			if m := sec.Limits.SizeMultiple; m > 1 {
				n = (n + m - 1) / m * m
			}
			return n
		}
		v[customengine.PhWidth], v[customengine.PhHeight] = side(customengine.PhWidth), side(customengine.PhHeight)
	}
	if op != customengine.OpVideo {
		n := 1
		if in.N != nil {
			n = *in.N
		}
		v[customengine.PhN] = n
	} else {
		switch {
		case in.Frames != nil:
			v[customengine.PhFrames] = *in.Frames
		case in.Seconds != nil:
			v[customengine.PhSeconds] = *in.Seconds
		default:
			step, offset, _ := customengine.ParseFramesRule(sec.Limits.FramesRule)
			if placed[customengine.PhFrames] && step > 0 {
				frames := step + offset
				if p := sec.Params[customengine.PhFrames]; p.Min != nil {
					for float64(frames) < *p.Min {
						frames += step
					}
				}
				v[customengine.PhFrames] = frames
			} else {
				secs := 1.0
				if p := sec.Params[customengine.PhSeconds]; p.Min != nil && *p.Min > secs {
					secs = *p.Min
				}
				v[customengine.PhSeconds] = secs
			}
		}
	}
	if in.Image != "" {
		f, apiErr := inlineFile("image", in.Image)
		if apiErr != nil {
			return nil, apiErr
		}
		if f != nil {
			v[customengine.PhImage] = f
		}
	} else if op == customengine.OpImageEdit || (placed[customengine.PhImage] && sec.Params[customengine.PhImage].Required) {
		data := customEngineTestPNG()
		v[customengine.PhImage] = &customengine.File{Data: data, ContentType: "image/png", Filename: "test.png"}
	}
	return v, nil
}

// redactLongStrings replaces file-sized base64 and data: URL strings in a
// decoded JSON document with "<N bytes>" + suffix.
func redactLongStrings(node any, suffix string) any {
	switch n := node.(type) {
	case map[string]any:
		for k, x := range n {
			n[k] = redactLongStrings(x, suffix)
		}
		return n
	case []any:
		for i, x := range n {
			n[i] = redactLongStrings(x, suffix)
		}
		return n
	case string:
		if len(n) < 64 {
			return n
		}
		if strings.HasPrefix(n, "data:") {
			if m, err := customengine.ParseDataURL(n); err == nil {
				return fmt.Sprintf("<%d bytes%s>", len(m.Bytes), suffix)
			}
		}
		if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(n)); err == nil {
			return fmt.Sprintf("<%d bytes%s>", len(b), suffix)
		}
		if b, err := base64.RawStdEncoding.DecodeString(strings.TrimSpace(n)); err == nil {
			return fmt.Sprintf("<%d bytes%s>", len(b), suffix)
		}
		return n
	}
	return node
}

// customEngineTestRaw shows an engine answer: JSON with file-sized base64
// replaced, text as it is, binary as its size; at most 64 KB.
func customEngineTestRaw(body []byte, ctype string) string {
	var out string
	if doc, err := customengine.DecodeJSON(body); err == nil && (strings.Contains(ctype, "json") || len(body) > 0 && (body[0] == '{' || body[0] == '[')) {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(redactLongStrings(doc, " base64"))
		out = strings.TrimSpace(buf.String())
	} else if strings.HasPrefix(ctype, "text/") || (ctype == "" && http.DetectContentType(body) == "text/plain; charset=utf-8") {
		out = string(body)
	} else {
		ct := ctype
		if ct == "" {
			ct = http.DetectContentType(body)
		}
		return fmt.Sprintf("<%d bytes %s>", len(body), ct)
	}
	if len(out) > customEngineTestRawLimit {
		out = out[:customEngineTestRawLimit] + "…(truncated)"
	}
	return out
}

// customEngineTestRequestView shows the request sent: header names only,
// the body with file bytes replaced by their size.
func customEngineTestRequestView(req *http.Request, rendered *customengine.Rendered) map[string]any {
	names := make([]string, 0, len(req.Header))
	for k := range req.Header {
		names = append(names, k)
	}
	sort.Strings(names)
	view := map[string]any{"method": rendered.Method, "path": rendered.Path, "content_type": rendered.ContentType, "headers": names}
	switch {
	case len(rendered.Parts) > 0:
		parts := make([]map[string]any, 0, len(rendered.Parts))
		for _, p := range rendered.Parts {
			if p.IsFile {
				parts = append(parts, map[string]any{"field": p.Field, "filename": p.Filename, "content_type": p.ContentType, "value": fmt.Sprintf("<%d bytes>", len(p.Data))})
			} else {
				parts = append(parts, map[string]any{"field": p.Field, "value": p.Value})
			}
		}
		view["body"] = parts
	case len(rendered.Body) == 0:
	case strings.Contains(rendered.ContentType, "json"):
		if doc, err := customengine.DecodeJSON(rendered.Body); err == nil {
			view["body"] = redactLongStrings(doc, "")
		}
	default:
		b := string(rendered.Body)
		if len(b) > customEngineTestRawLimit {
			b = b[:customEngineTestRawLimit] + "…(truncated)"
		}
		view["body"] = b
	}
	return view
}

// customEngineTestMedia is one normalized result.
func customEngineTestMedia(kind string, data []byte, ct string) map[string]any {
	m := map[string]any{"content_type": ct, "bytes": len(data)}
	limit := customEngineTestImagePreview
	if kind == "video" {
		limit = customEngineTestVideoPreview
	}
	if len(data) <= limit {
		m["preview_data_url"] = "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data)
	} else {
		m["note"] = fmt.Sprintf("No preview: the result is %d bytes (previews stop at %d).", len(data), limit)
	}
	return m
}

// runCustomEngineTest runs one operation of a template once and reports
// the request sent, the engine's answer and what Janus would answer. It
// makes no usage row, bill or media job.
func (s *Server) runCustomEngineTest(w http.ResponseWriter, r *http.Request, up *store.Upstream, t *customengine.Template, modelName string, version int, rowID string, p *customEngineTestPayload) {
	op := p.Operation
	if op == "" {
		for _, o := range customengine.Operations {
			if t.Section(o) != nil && customengine.SupportedOperations[o] {
				op = o
				break
			}
		}
	}
	sec := t.Section(op)
	if sec == nil || !customengine.SupportedOperations[op] {
		WriteError(w, r, ErrInvalidRequest("The template has no "+op+" operation to test.").WithParam("operation"))
		return
	}
	if op == customengine.OpChat {
		s.runCustomEngineChatTest(w, r, up, t, sec, modelName, version, rowID, p.Inputs)
		return
	}
	if !customengine.MediaOperation(op) {
		s.runCustomEngineDataTest(w, r, up, t, sec, op, modelName, version, rowID, p.Inputs)
		return
	}
	values, apiErr := customEngineTestValues(sec, op, modelName, p.Inputs)
	if apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	rendered, err := customengine.Render(sec, values)
	if err != nil {
		WriteError(w, r, ErrInvalidRequest("The test request cannot be filled in: "+strings.TrimSuffix(err.Error(), ".")+"."))
		return
	}
	key, err := s.Cipher.Decrypt(up.EncryptedKey())
	if err != nil {
		WriteError(w, r, ErrUpstreamUnavailable(up.Name))
		return
	}
	wait := min(customEngineTimeout(sec), customEngineTestMaxWait)
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	started := time.Now()
	errs := []string{}
	kind := "image"
	if op == customengine.OpVideo {
		kind = "video"
	}
	out := map[string]any{"operation": op, "errors": &errs}
	finish := func() {
		out["duration_ms"] = time.Since(started).Milliseconds()
		s.audit(r, "custom_engine_model_tested", "custom_engine_model", rowID, nil,
			map[string]any{"upstream_id": up.ID, "name": modelName, "operation": op, "version": version, "status": out["status"], "ok": len(errs) == 0})
		WriteJSON(w, http.StatusOK, out)
	}

	client := s.customEngineClient(ctx, up)
	req, err := s.customEngineRequest(ctx, up, key, modelName, rendered, client)
	if err != nil {
		WriteError(w, r, ErrUpstreamUnavailable(up.Name).WithReason(err.Error()))
		return
	}
	out["request"] = customEngineTestRequestView(req, rendered)
	resp, err := client.Do(req)
	if err != nil {
		switch {
		case errors.Is(err, errRedirectElsewhere):
			errs = append(errs, errRedirectElsewhere.Error())
		case ctx.Err() != nil:
			errs = append(errs, fmt.Sprintf("The engine did not answer within %d seconds.", int(wait.Seconds())))
		default:
			errs = append(errs, "The engine could not be reached: "+err.Error())
		}
		finish()
		return
	}
	limit := sec.Limits.ResponseCap()
	payload, rerr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	_ = resp.Body.Close()
	ctype := resp.Header.Get("Content-Type")
	out["status"] = resp.StatusCode
	out["raw_content_type"] = ctype
	out["raw_response"] = customEngineTestRaw(payload, ctype)
	switch {
	case rerr != nil:
		errs = append(errs, "Reading the engine's answer failed: "+rerr.Error())
	case int64(len(payload)) > limit:
		errs = append(errs, fmt.Sprintf("The answer is larger than the template's limit of %d bytes.", limit))
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		errs = append(errs, fmt.Sprintf("The engine answered HTTP %d: %s", resp.StatusCode, customengine.ErrorMessage(payload, sec.Response.Error)))
	}
	if len(errs) > 0 {
		finish()
		return
	}

	model := &store.Model{UpstreamID: up.ID, Name: modelName}
	normalized := map[string]any{"kind": kind}
	media := []map[string]any{}
	if sec.Response.Mode == customengine.ModeJob {
		job, data, ct, jerrs := s.customEngineTestJob(ctx, model, t, sec, modelName, version, payload, wait)
		normalized["job"] = job
		errs = append(errs, jerrs...)
		if data != nil {
			media = append(media, customEngineTestMedia(kind, data, ct))
		}
	} else {
		many := ""
		if kind == "image" {
			many = sec.Response.ResultMany
		}
		found, err := customengine.ExtractResult(payload, ctype, sec.Response.Result, many)
		if err != nil {
			errs = append(errs, "Reading the result: "+err.Error())
		}
		for _, m := range found {
			b, ct, err := s.customEngineMedia(ctx, up, model, t, m, limit)
			if err != nil {
				errs = append(errs, "Fetching the result: "+err.Error())
				continue
			}
			media = append(media, customEngineTestMedia(kind, b, ct))
		}
		if doc, err := customengine.DecodeJSON(payload); err == nil && len(sec.Usage) > 0 {
			normalized["usage"] = customengine.Usage(doc, sec.Usage)
		}
	}
	normalized["media"] = media
	out["normalized"] = normalized
	finish()
}

// customEngineTestJob follows a test's engine job to its end (the template's
// poll call and interval, at most wait) and downloads the result. Nothing
// is recorded: the job lives only for this request.
func (s *Server) customEngineTestJob(ctx context.Context, model *store.Model, t *customengine.Template, sec *customengine.Section, modelName string,
	version int, payload []byte, wait time.Duration,
) (map[string]any, []byte, string, []string) {
	job := map[string]any{"polls": 0}
	ref := customengine.NewJobRef(t, sec, "", modelName, version)
	ref.Sync = false
	id, st, err := mediajob.CustomEngineAdopt(ref, payload)
	if err != nil {
		return job, nil, "", []string{"Reading the job from the engine's answer: " + err.Error()}
	}
	if r, err := customengine.DecodeJobRef(id); err == nil {
		job["engine_job_id"] = r.EngineID
	}
	a := mediajob.CustomEngine{}
	caller := s.mediaCaller(model)
	interval := time.Duration(customengine.DefaultPollSeconds) * time.Second
	if sec.Response.Job != nil && sec.Response.Job.PollSeconds > 0 {
		interval = time.Duration(sec.Response.Job.PollSeconds) * time.Second
	}
	polls := 0
	var errs []string
	terminal := func(state string) bool {
		return state == mediajob.StateCompleted || state == mediajob.StateFailed || state == mediajob.StateCancelled
	}
	for !terminal(st.State) {
		if polls > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(interval):
			}
		}
		if ctx.Err() != nil {
			errs = append(errs, fmt.Sprintf("The job did not finish within %d seconds; Janus asked the engine to cancel it.", int(wait.Seconds())))
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_ = a.Cancel(cctx, caller, id)
			cancel()
			break
		}
		next, err := a.Poll(ctx, caller, id)
		polls++
		if err != nil {
			errs = append(errs, "Polling the job: "+err.Error())
			break
		}
		st = next
		job["last_poll_response"] = customEngineTestRaw(st.Object, "application/json")
	}
	job["polls"] = polls
	job["final_state"] = st.State
	if st.Seconds > 0 {
		job["usage_seconds"] = st.Seconds
	}
	if st.State == mediajob.StateFailed || st.State == mediajob.StateCancelled {
		errs = append(errs, "The engine reports the job failed: "+st.ErrorMessage)
	}
	if st.State != mediajob.StateCompleted || len(errs) > 0 {
		return job, nil, "", errs
	}
	res, err := a.Download(ctx, caller, id)
	if err != nil {
		return job, nil, "", append(errs, "Downloading the result: "+err.Error())
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return job, nil, "", append(errs, "Downloading the result: "+err.Error())
	}
	ct := res.ContentType
	if sniffed := http.DetectContentType(data); sniffed != "application/octet-stream" && !strings.HasPrefix(sniffed, "text/") {
		ct = sniffed
	}
	return job, data, ct, errs
}
