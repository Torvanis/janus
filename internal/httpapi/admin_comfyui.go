package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/comfyui"
	"github.com/torvanis/janus/internal/store"
)

// Admin: ComfyUI workflow templates (Upstreams → a ComfyUI upstream →
// Workflows). Each template is a model of its upstream: saving one runs
// discovery so the model appears (pending approval, like any discovered
// model) for the administrator to price, enable and grant.

func (s *Server) mountComfyAdminRoutes(r chi.Router) {
	r.Get("/admin/upstreams/{id}/comfyui/workflows", s.handleListComfyWorkflows)
	r.Post("/admin/upstreams/{id}/comfyui/workflows", s.gateCreate("model", s.handleCreateComfyWorkflow))
	r.Put("/admin/upstreams/{id}/comfyui/workflows/{wid}", s.handleUpdateComfyWorkflow)
	r.Delete("/admin/upstreams/{id}/comfyui/workflows/{wid}", s.handleDeleteComfyWorkflow)
	r.Post("/admin/upstreams/{id}/comfyui/workflows/{wid}/test", s.handleTestComfyWorkflow)
	r.Post("/admin/upstreams/{id}/comfyui/check", s.handleCheckComfyWorkflow)
	r.Get("/admin/upstreams/{id}/comfyui/status", s.handleComfyStatus)
}

// comfyWorkflowView is a template as the admin UI reads it.
type comfyWorkflowView struct {
	ID               string            `json:"id"`
	UpstreamID       string            `json:"upstream_id"`
	Name             string            `json:"name"`
	Description      string            `json:"description"`
	Modality         string            `json:"modality"`
	Workflow         json.RawMessage   `json:"workflow"`
	Config           comfyui.Config    `json:"config"`
	AllowUnsafeNodes bool              `json:"allow_unsafe_nodes"`
	Warnings         []comfyui.Problem `json:"warnings"`
	Example          bool              `json:"example"`
	ModelID          string            `json:"model_id,omitempty"`
	ModelStatus      string            `json:"model_status,omitempty"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

func (s *Server) comfyWorkflowView(ctx context.Context, w *store.ComfyWorkflow) comfyWorkflowView {
	v := comfyWorkflowView{ID: w.ID, UpstreamID: w.UpstreamID, Name: w.Name, Description: w.Description, Modality: w.Modality,
		Workflow: json.RawMessage(w.Workflow), AllowUnsafeNodes: w.AllowUnsafeNodes, Example: w.Example,
		CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt, Warnings: []comfyui.Problem{}}
	_ = json.Unmarshal([]byte(w.Config), &v.Config)
	if v.Config.Params == nil {
		v.Config.Params = map[string][]string{}
	}
	if v.Config.Outputs == nil {
		v.Config.Outputs = []string{}
	}
	_ = json.Unmarshal([]byte(w.Warnings), &v.Warnings)
	if !json.Valid(v.Workflow) {
		v.Workflow = json.RawMessage(`{}`)
	}
	if m, err := s.Store.ModelByUpstreamAndName(ctx, w.UpstreamID, w.Name); err == nil {
		v.ModelID, v.ModelStatus = m.ID, m.Status
	}
	return v
}

// comfyUpstream loads the {id} upstream and checks it is a ComfyUI one.
func (s *Server) comfyUpstream(w http.ResponseWriter, r *http.Request) *store.Upstream {
	up, err := s.Store.UpstreamByID(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, ErrNotFoundf("That upstream"))
		return nil
	}
	if err != nil {
		WriteError(w, r, err)
		return nil
	}
	if !isComfyUpstream(up) {
		WriteError(w, r, ErrInvalidRequest("Workflows belong to ComfyUI upstreams; "+up.Name+" is not one."))
		return nil
	}
	return up
}

func (s *Server) handleListComfyWorkflows(w http.ResponseWriter, r *http.Request) {
	up := s.comfyUpstream(w, r)
	if up == nil {
		return
	}
	rows, err := s.Store.ComfyWorkflowsForUpstream(r.Context(), up.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	views := make([]comfyWorkflowView, 0, len(rows))
	for _, row := range rows {
		views = append(views, s.comfyWorkflowView(r.Context(), row))
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"workflows":    views,
		"starters":     comfyui.Starters(),
		"params":       comfyui.Params,
		"denied_nodes": comfyui.DeniedNodeClasses(),
	})
}

// comfyWorkflowPayload is a create or update. Workflow may be the JSON
// object itself or a string holding it (pasted text).
type comfyWorkflowPayload struct {
	Name             string          `json:"name"`
	Description      string          `json:"description"`
	Modality         string          `json:"modality"`
	Workflow         json.RawMessage `json:"workflow"`
	Config           comfyui.Config  `json:"config"`
	AllowUnsafeNodes bool            `json:"allow_unsafe_nodes"`
	Example          bool            `json:"example"`
	// Starter, on create, copies a built-in example template.
	Starter string `json:"starter,omitempty"`
}

func (p comfyWorkflowPayload) workflowBytes() []byte {
	raw := []byte(strings.TrimSpace(string(p.Workflow)))
	var text string
	if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &text) == nil {
		return []byte(strings.TrimSpace(text))
	}
	return raw
}

// comfyObjectInfo reads the engine's node list, or nil when it cannot be
// reached in a few seconds (the checks then say so).
func (s *Server) comfyObjectInfo(ctx context.Context, up *store.Upstream) map[string]comfyui.NodeInfo {
	key, err := s.Cipher.Decrypt(up.EncryptedKey())
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := s.comfyClient(ctx, up, key).ObjectInfo(ctx)
	if err != nil {
		s.Logger.InfoContext(ctx, "read ComfyUI object_info", "upstream", up.Name, "error", err.Error())
		return nil
	}
	return info
}

// checkComfyPayload parses and validates a payload. It returns the graph
// (canonical JSON), the report, and an APIError for unreadable input.
func (s *Server) checkComfyPayload(ctx context.Context, up *store.Upstream, p *comfyWorkflowPayload) ([]byte, comfyui.Report, *APIError) {
	if p.Starter != "" {
		st, ok := comfyui.StarterByKey(p.Starter)
		if !ok {
			return nil, comfyui.Report{}, ErrInvalidRequest("There is no example workflow named " + p.Starter + ".").WithParam("starter")
		}
		if p.Name == "" {
			p.Name = st.Name
		}
		if p.Description == "" {
			p.Description = st.Description
		}
		p.Modality, p.Workflow, p.Config, p.Example = st.Modality, st.Workflow, st.Config, true
	}
	g, err := comfyui.ParseGraph(p.workflowBytes())
	if err != nil {
		return nil, comfyui.Report{}, ErrInvalidRequest(err.Error() + ".").WithParam("workflow")
	}
	if p.Config.Params == nil {
		p.Config.Params = map[string][]string{}
	}
	report := comfyui.Validate(g, p.Modality, p.Config, s.comfyObjectInfo(ctx, up), p.AllowUnsafeNodes)
	canonical, _ := json.Marshal(g)
	return canonical, report, nil
}

func (s *Server) handleCheckComfyWorkflow(w http.ResponseWriter, r *http.Request) {
	up := s.comfyUpstream(w, r)
	if up == nil {
		return
	}
	var p comfyWorkflowPayload
	if err := decodeJSON(r, &p); err != nil {
		WriteError(w, r, err)
		return
	}
	g, err := comfyui.ParseGraph(p.workflowBytes())
	if err != nil {
		WriteError(w, r, ErrInvalidRequest(err.Error()+".").WithParam("workflow"))
		return
	}
	suggestion := comfyui.Suggest(g)
	if p.Modality == "" {
		p.Modality = suggestion.Modality
	}
	if len(p.Config.Params) == 0 && len(p.Config.Outputs) == 0 {
		p.Config = suggestion.Config
	}
	report := comfyui.Validate(g, p.Modality, p.Config, s.comfyObjectInfo(r.Context(), up), p.AllowUnsafeNodes)
	WriteJSON(w, http.StatusOK, map[string]any{"report": report, "suggestion": suggestion})
}

// errComfyReport refuses a template with the checks' findings.
func writeComfyReport(w http.ResponseWriter, r *http.Request, report comfyui.Report) {
	first := report.Errors[0]
	apiErr := ErrInvalidRequest(first.Message + ".").WithParam(first.Field)
	WriteJSON(w, apiErr.Status(), map[string]any{"error": apiErr, "report": report})
}

// rediscoverComfy refreshes the upstream's models after a template change.
func (s *Server) rediscoverComfy(r *http.Request, up *store.Upstream) {
	s.afterCommit(r.Context(), func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
		defer cancel()
		s.Discovery.RunFor(ctx, up)
		s.InvalidateConfigCache()
	})
}

func (s *Server) saveComfyWorkflow(w http.ResponseWriter, r *http.Request, up *store.Upstream, existing *store.ComfyWorkflow) {
	var p comfyWorkflowPayload
	if err := decodeJSON(r, &p); err != nil {
		WriteError(w, r, err)
		return
	}
	if existing != nil && p.Starter != "" {
		WriteError(w, r, ErrInvalidRequest("An example can only be added as a new workflow.").WithParam("starter"))
		return
	}
	graph, report, apiErr := s.checkComfyPayload(r.Context(), up, &p)
	if apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	if !report.OK() {
		writeComfyReport(w, r, report)
		return
	}
	cfg, _ := json.Marshal(p.Config)
	warnings, _ := json.Marshal(report.Warnings)
	row := &store.ComfyWorkflow{UpstreamID: up.ID, Name: p.Name, Description: strings.TrimSpace(p.Description), Modality: p.Modality,
		Workflow: string(graph), Config: string(cfg), AllowUnsafeNodes: p.AllowUnsafeNodes && len(report.Denied) > 0,
		Warnings: string(warnings), Example: p.Example}
	if u := UserFrom(r.Context()); u != nil {
		row.CreatedBy = u.ID
	}
	var err error
	action, status := "comfyui_workflow_created", http.StatusCreated
	if existing != nil {
		row.ID, row.CreatedBy = existing.ID, existing.CreatedBy
		err = s.Store.UpdateComfyWorkflow(r.Context(), row)
		action, status = "comfyui_workflow_updated", http.StatusOK
	} else {
		err = s.Store.CreateComfyWorkflow(r.Context(), row)
	}
	var ve *store.ValidationError
	if errors.As(err, &ve) {
		WriteError(w, r, ErrInvalidRequest(ve.Message+".").WithParam(ve.Field))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	detail := map[string]any{"upstream_id": up.ID, "name": row.Name, "modality": row.Modality, "allow_unsafe_nodes": row.AllowUnsafeNodes}
	if len(report.Denied) > 0 {
		detail["unsafe_nodes"] = report.Denied
	}
	var old any
	if existing != nil {
		old = map[string]any{"name": existing.Name, "modality": existing.Modality, "allow_unsafe_nodes": existing.AllowUnsafeNodes}
	}
	s.audit(r, action, "comfyui_workflow", row.ID, old, detail)
	if existing != nil && existing.Name != row.Name {
		// The old name's model goes stale at the next discovery; say so.
		s.Logger.InfoContext(r.Context(), "ComfyUI workflow renamed; its old model is no longer listed", "old", existing.Name, "new", row.Name)
	}
	s.rediscoverComfy(r, up)
	saved, _ := s.Store.ComfyWorkflowByID(r.Context(), row.ID)
	if saved == nil {
		saved = row
	}
	WriteJSON(w, status, map[string]any{"workflow": s.comfyWorkflowView(r.Context(), saved), "report": report})
}

func (s *Server) handleCreateComfyWorkflow(w http.ResponseWriter, r *http.Request) {
	if up := s.comfyUpstream(w, r); up != nil {
		s.saveComfyWorkflow(w, r, up, nil)
	}
}

func (s *Server) comfyWorkflowOf(w http.ResponseWriter, r *http.Request, up *store.Upstream) *store.ComfyWorkflow {
	row, err := s.Store.ComfyWorkflowByID(r.Context(), chi.URLParam(r, "wid"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && row.UpstreamID != up.ID) {
		WriteError(w, r, ErrNotFoundf("That workflow"))
		return nil
	}
	if err != nil {
		WriteError(w, r, err)
		return nil
	}
	return row
}

func (s *Server) handleUpdateComfyWorkflow(w http.ResponseWriter, r *http.Request) {
	up := s.comfyUpstream(w, r)
	if up == nil {
		return
	}
	if existing := s.comfyWorkflowOf(w, r, up); existing != nil {
		s.saveComfyWorkflow(w, r, up, existing)
	}
}

func (s *Server) handleDeleteComfyWorkflow(w http.ResponseWriter, r *http.Request) {
	up := s.comfyUpstream(w, r)
	if up == nil {
		return
	}
	row := s.comfyWorkflowOf(w, r, up)
	if row == nil {
		return
	}
	if err := s.Store.DeleteComfyWorkflow(r.Context(), up.ID, row.ID); err != nil {
		WriteError(w, r, err)
		return
	}
	s.audit(r, "comfyui_workflow_deleted", "comfyui_workflow", row.ID, map[string]any{"upstream_id": up.ID, "name": row.Name}, nil)
	s.rediscoverComfy(r, up)
	w.WriteHeader(http.StatusNoContent)
}

// handleTestComfyWorkflow runs a template once with a short prompt and
// returns the result to the administrator. It is not billed and not
// recorded as usage. A video is waited for like an image (up to the
// template's time limit), so test video templates with a short length.
func (s *Server) handleTestComfyWorkflow(w http.ResponseWriter, r *http.Request) {
	up := s.comfyUpstream(w, r)
	if up == nil {
		return
	}
	row := s.comfyWorkflowOf(w, r, up)
	if row == nil {
		return
	}
	var body struct {
		Prompt string `json:"prompt"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &body); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	if strings.TrimSpace(body.Prompt) == "" {
		body.Prompt = "a red apple on a wooden table, soft daylight"
	}
	t, err := parseComfyTemplate(row)
	if err != nil {
		WriteError(w, r, ErrInvalidRequest("The saved workflow cannot be read: "+err.Error()+"."))
		return
	}
	key, err := s.Cipher.Decrypt(up.EncryptedKey())
	if err != nil {
		WriteError(w, r, ErrUpstreamUnavailable(up.Name))
		return
	}
	ctx := r.Context()
	cl := s.comfyClient(ctx, up, key)
	started := time.Now()
	in := comfyui.Inputs{Prompt: body.Prompt}
	if t.config.Mapped(comfyui.ParamImage) {
		WriteError(w, r, ErrInvalidRequest("This workflow needs an input image; test it with a real /v1/images/edits request."))
		return
	}
	run, apiErr := s.comfyStart(ctx, cl, up.Name, t, in, nil)
	if apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	files, engine, apiErr := s.comfyWait(ctx, cl, up.Name, t, run, s.comfyTimeout(ctx, t))
	if apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	s.audit(r, "comfyui_workflow_tested", "comfyui_workflow", row.ID, nil, map[string]any{"upstream_id": up.ID, "name": row.Name})
	out := map[string]any{"ok": true, "files": len(files), "elapsed_ms": time.Since(started).Milliseconds(), "engine_ms": engine.Milliseconds()}
	if run.resolved.SeedSet {
		out["seed"] = run.resolved.Seed
	}
	if f := files[0]; len(f.data) <= 16<<20 {
		out["content_type"] = f.contentType
		out["data_url"] = "data:" + f.contentType + ";base64," + base64.StdEncoding.EncodeToString(f.data)
	}
	WriteJSON(w, http.StatusOK, out)
}

// handleComfyStatus shows the engine: version, devices and queue.
func (s *Server) handleComfyStatus(w http.ResponseWriter, r *http.Request) {
	up := s.comfyUpstream(w, r)
	if up == nil {
		return
	}
	key, err := s.Cipher.Decrypt(up.EncryptedKey())
	if err != nil {
		WriteError(w, r, ErrUpstreamUnavailable(up.Name))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	cl := s.comfyClient(ctx, up, key)
	stats, err := cl.SystemStats(ctx)
	if err != nil {
		WriteJSON(w, http.StatusOK, map[string]any{"reachable": false, "error": err.Error()})
		return
	}
	out := map[string]any{"reachable": true, "version": stats.System.Version, "devices": stats.Devices,
		"ram_total": stats.System.RAMTotal, "ram_free": stats.System.RAMFree}
	if q, err := cl.Queue(ctx); err == nil {
		out["queue_running"], out["queue_pending"] = len(q.Running), len(q.Pending)
	}
	WriteJSON(w, http.StatusOK, out)
}
