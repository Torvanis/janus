package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/endpoints"
	"github.com/torvanis/janus/internal/mediajob"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Media jobs Janus runs itself.
//
// A self-hosted engine's video job (vLLM-Omni, SGLang Diffusion, LocalAI;
// ComfyUI next) is created through the ordinary proxy path, so every check
// a request goes through (rules, rate limits, grants, quotas, Security
// Gateway, Child Safety) still applies. When the engine answers, Janus
// records its own job (store.MediaJob) and gives the caller a Janus id. From
// then on:
//
//   - GET /v1/videos/{id} answers from the record (OpenAI video shape);
//   - a background follower polls the engine, keeps the finished file in
//     the encrypted file store, and bills the job then (failed and cancelled
//     jobs are never billed);
//   - GET /v1/videos/{id}/content serves the kept file;
//   - DELETE /v1/videos/{id} cancels or removes it.
//
// Only the creator reaches a job. The record is durable, so a restart
// resumes following every unfinished job. Cloud providers (OpenAI, xAI,
// Google) keep the provider-id relay in proxy_objects.go.

// janusVideoIDPrefix starts every Janus job id; it still matches the
// OpenAI video id shape (video_…) clients expect.
const janusVideoIDPrefix = "video_janus_"

func isJanusMediaJobID(id string) bool {
	return strings.HasPrefix(id, janusVideoIDPrefix)
}

// Follower timing.
const (
	mediaJobPollInterval = 5 * time.Second
	mediaJobClaimHold    = 2 * time.Minute
	// mediaJobTimeout fails a job the engine never finished.
	mediaJobTimeout = 24 * time.Hour
)

// selfHostedJobAdapters are the upstream types whose video jobs Janus runs.
var selfHostedJobAdapters = map[string]bool{"openai_compatible": true, "vlm": true, "llama_cpp": true}

// mediaJobAdapterFor decides whether a request creates a Janus media job:
// POST /v1/videos on a video model of a self-hosted OpenAI-compatible
// engine (not a known cloud provider), with the admin setting on.
func (s *Server) mediaJobAdapterFor(ctx context.Context, method, path string, upstream *store.Upstream, model *store.Model, personal bool) mediajob.Adapter {
	if personal || upstream == nil || model == nil || method != http.MethodPost || strings.TrimRight(path, "/") != "/v1/videos" {
		return nil
	}
	if isComfyUpstream(upstream) {
		// ComfyUI has no job API of its own: its videos are always Janus
		// jobs, whatever the video_jobs setting says.
		a, _ := mediajob.Get(mediajob.ComfyUIName)
		return a
	}
	if isCustomEngineUpstream(upstream) {
		// Custom engine videos are always Janus jobs too; customEngineSend
		// swaps in the adapter bound to the template's job part.
		a, _ := mediajob.Get(mediajob.CustomEngineName)
		return a
	}
	if !selfHostedJobAdapters[upstream.AdapterType] || adapter.MetadataProvider(upstream.AdapterType, upstream.BaseURL) != "" {
		return nil
	}
	if !slices.Contains(model.Modalities, adapter.ModalityVideo) {
		return nil
	}
	if !s.mediaSetting(ctx).VideoJobs {
		return nil
	}
	a, _ := mediajob.Get(mediajob.OpenAIVideosName)
	return a
}

// adoptMediaJob turns the engine's answer to a create into a Janus job. It
// reports whether it did; when it did not, the answer is relayed as before
// and the create is billed as before.
func (s *Server) adoptMediaJob(ctx context.Context, a mediajob.Adapter, t *objectTrack, resp *http.Response, model *store.Model, accessID, requestedModel string, event *store.UsageEvent, video *videoCheck) bool {
	if a == nil || t == nil {
		return false
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return false
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(payload))
	fallback := func(why string) bool {
		s.Logger.WarnContext(ctx, "relaying a video job as the engine's own", "reason", why, "request_id", event.RequestID)
		event.BilledOnResult = false
		return false
	}
	if err != nil {
		return fallback(err.Error())
	}
	upstreamID, st, err := a.Adopt(payload)
	if err != nil {
		return fallback(err.Error())
	}
	jd := jobDetailFor(event)
	// The video check that applies now runs when the job finishes.
	jd.VideoSafety = video
	jd.RunsOnRequest = runBillFrom(ctx) != nil
	detail, _ := json.Marshal(jd)
	measured := ""
	if event.Measured != nil {
		b, _ := json.Marshal(event.Measured)
		measured = string(b)
	}
	object := string(payload)
	ce, _ := a.(*customEngineJob)
	if ce != nil {
		// Janus's own object: the engine's answer is never shown.
		object = string(ce.object)
	}
	status := st.State
	if store.MediaJobTerminal(status) {
		// An engine that finished at once is still followed up once, so
		// the result is kept and billed in the same place.
		status = store.MediaJobInProgress
	}
	job := &store.MediaJob{
		ID: janusVideoIDPrefix + strings.ReplaceAll(store.NewID(), "-", ""), OwnerType: t.ownerType, OwnerID: t.ownerID,
		Kind: store.MediaKindVideo, Adapter: a.Name(), UpstreamID: model.UpstreamID, ModelID: model.ID, AccessID: accessID,
		RequestedModel: requestedModel, UpstreamJobID: upstreamID, Status: status, Progress: st.Progress,
		Measured: measured, Detail: string(detail), Object: object,
	}
	if err := s.Store.InsertMediaJob(context.WithoutCancel(ctx), job); err != nil {
		return fallback("record the job: " + err.Error())
	}
	// The video is counted when the job ends: the request's media quota
	// hold passes to the job until then (settled by billMediaJob, given
	// back by FinishMediaJob when the job fails or is cancelled).
	event.MediaJobStarted = true
	if event.QuotaHoldRef != "" {
		if err := s.Store.MoveQuotaHolds(context.WithoutCancel(ctx), event.QuotaHoldRef, job.ID, time.Now().Add(mediaJobTimeout+time.Hour)); err != nil {
			s.Logger.WarnContext(ctx, "hand a video's media quota hold to its job", "error", err.Error(), "job_id", job.ID)
		} else {
			event.QuotaHoldRef = ""
		}
	}
	if preloaded(a) {
		// A sync engine answered with the video itself: finish the job
		// now (kept, judged and billed in the usual place), before the
		// follower could reach it.
		bg := context.WithoutCancel(ctx)
		if ok, err := s.Store.ClaimMediaJob(bg, job.ID, mediaJobClaimHold); err == nil && ok {
			s.completeMediaJob(bg, job, a, model, mediajob.Status{State: mediajob.StateCompleted, Progress: 100, Seconds: ce.seconds})
		}
		if fresh, err := s.Store.MediaJobByID(bg, job.ID); err == nil {
			job = fresh
		}
	}
	body, _ := json.Marshal(s.videoObject(ctx, job))
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.Header.Del("Content-Length")
	resp.Header.Set("Content-Type", "application/json")
	return true
}

// engineOnlyFields are engine object fields never shown to the caller: they
// can name the engine's internal addresses or files.
var engineOnlyFields = []string{"url", "urls", "download_url", "file_path", "output_path", "path", "outputs", "video_url"}

// videoObject is the OpenAI video object for a Janus job.
func (s *Server) videoObject(ctx context.Context, job *store.MediaJob) map[string]any {
	out := map[string]any{}
	if job.Adapter == mediajob.CustomEngineName {
		out = customEngineVideoObject(job.Object)
	} else if job.Object != "" {
		_ = json.Unmarshal([]byte(job.Object), &out)
	}
	for _, k := range engineOnlyFields {
		delete(out, k)
	}
	out["id"] = job.ID
	out["object"] = "video"
	out["model"] = job.RequestedModel
	out["status"] = job.Status
	out["progress"] = job.Progress
	out["created_at"] = job.CreatedAt.Unix()
	if !job.CompletedAt.IsZero() {
		out["completed_at"] = job.CompletedAt.Unix()
	} else {
		out["completed_at"] = nil
	}
	if job.Status == store.MediaJobFailed || job.Status == store.MediaJobCancelled {
		e := map[string]any{"code": job.ErrorCode, "message": job.ErrorMessage}
		if job.ErrorCode == CodeSecurityBlocked {
			e["param"] = videoSafetyParam
		}
		out["error"] = e
	} else {
		delete(out, "error")
	}
	if job.Status == store.MediaJobCompleted && job.FileID != "" {
		setting := s.mediaSetting(ctx)
		link, exp := s.mediaSignedURL(job.FileID, linkTTL(setting))
		out["download_url"] = link
		if !exp.IsZero() {
			out["download_url_expires_at"] = exp.Unix()
		}
		out["expires_at"] = job.CompletedAt.Add(time.Duration(setting.RetentionDays) * 24 * time.Hour).Unix()
	}
	return out
}

// mediaJobCall recognises a call on Janus's own video jobs (and the job list
// when the caller's videos are all Janus jobs). It returns nil for any other
// call. Otherwise it returns the answer, to run once the policy rules and
// rate limits have passed, and the model the job was made with, so rules
// that match a model see it as they would for a provider's job.
func (s *Server) mediaJobCall(ctx context.Context, ep endpoints.Endpoint, ownerType, ownerID, modelName string) (func(http.ResponseWriter, *http.Request), string) {
	if ep.Family != endpoints.FamilyVideo || ep.Class != endpoints.Tracked {
		return nil, modelName
	}
	if ep.Op == endpoints.OpList && modelName == "" {
		if !s.listsMediaJobs(ctx, ownerType, ownerID) {
			return nil, modelName
		}
		return func(w http.ResponseWriter, r *http.Request) { s.serveMediaJobList(w, r, ownerType, ownerID) }, modelName
	}
	if !isJanusMediaJobID(ep.ObjectID) {
		return nil, modelName
	}
	job, err := s.Store.OwnedMediaJob(ctx, ownerType, ownerID, ep.ObjectID)
	if errors.Is(err, store.ErrNotFound) {
		return func(w http.ResponseWriter, r *http.Request) { WriteError(w, r, errObjectNotFound(ep.Family)) }, modelName
	}
	if err != nil {
		return func(w http.ResponseWriter, r *http.Request) {
			WriteError(w, r, s.lookupError(r.Context(), "media job", err))
		}, modelName
	}
	return func(w http.ResponseWriter, r *http.Request) { s.serveMediaJob(w, r, ep, job) }, job.RequestedModel
}

// serveMediaJob answers a call on one of the caller's Janus jobs.
func (s *Server) serveMediaJob(w http.ResponseWriter, r *http.Request, ep endpoints.Endpoint, job *store.MediaJob) {
	ctx := r.Context()
	if !store.MediaJobTerminal(job.Status) && ep.Op == endpoints.OpGet {
		job = s.pollMediaJobNow(ctx, job)
	}
	content := strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/content")
	switch {
	case ep.Op == endpoints.OpGet && content:
		s.serveMediaJobContent(w, r, job)
	case ep.Op == endpoints.OpGet:
		WriteJSON(w, http.StatusOK, s.videoObject(ctx, job))
	case ep.Op == endpoints.OpDelete:
		s.deleteMediaJob(w, r, job)
	default:
		WriteError(w, r, ErrInvalidRequest("This video was made by a self-hosted engine through Janus; remixing or extending it is not available yet."))
	}
}

// listsMediaJobs reports whether a list call with no model names the
// caller's Janus jobs: they have some, and no video held by a provider.
func (s *Server) listsMediaJobs(ctx context.Context, ownerType, ownerID string) bool {
	n, err := s.Store.CountMediaJobsForOwner(ctx, ownerType, ownerID, store.MediaKindVideo)
	if err != nil || n == 0 {
		return false
	}
	homes, err := s.Store.ObjectHomes(ctx, ownerType, ownerID, endpoints.FamilyVideo)
	return err == nil && len(homes) == 0
}

// serveMediaJobList lists the caller's Janus jobs, newest first.
func (s *Server) serveMediaJobList(w http.ResponseWriter, r *http.Request, ownerType, ownerID string) {
	ctx := r.Context()
	jobs, err := s.Store.MediaJobsForOwner(ctx, ownerType, ownerID, store.MediaKindVideo, nil, 100)
	if err != nil {
		WriteError(w, r, s.lookupError(ctx, "media jobs", err))
		return
	}
	data := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		data = append(data, s.videoObject(ctx, j))
	}
	var first, last any
	if len(jobs) > 0 {
		first, last = jobs[0].ID, jobs[len(jobs)-1].ID
	}
	WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data, "first_id": first, "last_id": last, "has_more": false})
}

func (s *Server) serveMediaJobContent(w http.ResponseWriter, r *http.Request, job *store.MediaJob) {
	ctx := r.Context()
	if v := r.URL.Query().Get("variant"); v != "" && v != "video" {
		WriteError(w, r, ErrInvalidRequest("Only the video itself is available for this job (variant=video).").WithParam("variant"))
		return
	}
	if job.Status != store.MediaJobCompleted {
		WriteError(w, r, newError(http.StatusConflict, CodeInvalidRequest, "invalid_request_error",
			"The video is not ready (status: "+job.Status+"). Poll GET /v1/videos/"+job.ID+" until its status is completed."))
		return
	}
	if job.FileID != "" {
		f, err := s.Store.OwnedMediaFile(ctx, job.OwnerType, job.OwnerID, job.FileID)
		if errors.Is(err, store.ErrNotFound) {
			WriteError(w, r, newError(http.StatusNotFound, CodeNotFound, "invalid_request_error",
				"This video's file was removed: generated files are kept for a limited time and within a per-person storage limit."))
			return
		}
		if err != nil {
			WriteError(w, r, s.lookupError(ctx, "media file", err))
			return
		}
		data, err := s.readMediaFile(ctx, f)
		if err != nil {
			WriteError(w, r, errMediaNotFound())
			return
		}
		writeMediaFile(w, r, f, data, "private, max-age=300")
		return
	}
	// Not kept (storage off, or larger than the file store allows): relay
	// it from the engine, which still holds it.
	a, model, err := s.mediaJobEngine(ctx, job)
	if err != nil {
		WriteError(w, r, ErrUpstreamUnavailable(""))
		return
	}
	res, err := a.Download(ctx, s.mediaCaller(model), job.UpstreamJobID)
	if errors.Is(err, mediajob.ErrGone) {
		WriteError(w, r, newError(http.StatusNotFound, CodeNotFound, "invalid_request_error", "The engine no longer has this video."))
		return
	}
	if err != nil {
		WriteError(w, r, ErrUpstreamUnavailable(model.UpstreamName))
		return
	}
	defer func() { _ = res.Body.Close() }()
	ct := res.ContentType
	if !strings.HasPrefix(ct, "video/") && !strings.HasPrefix(ct, "audio/") {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", `attachment; filename="`+job.ID+mediaExt(ct)+`"`)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, res.Body)
}

func (s *Server) deleteMediaJob(w http.ResponseWriter, r *http.Request, job *store.MediaJob) {
	ctx := context.WithoutCancel(r.Context())
	if !store.MediaJobTerminal(job.Status) {
		if a, model, err := s.mediaJobEngine(ctx, job); err == nil {
			if err := a.Cancel(ctx, s.mediaCaller(model), job.UpstreamJobID); err != nil {
				s.Logger.WarnContext(ctx, "cancel a media job at the engine", "error", err.Error(), "job_id", job.ID)
			}
		}
		_, _ = s.Store.FinishMediaJob(ctx, job.ID, store.MediaJobOutcome{Status: store.MediaJobCancelled,
			ErrorCode: "cancelled", ErrorMessage: "The video was deleted before it finished."})
	}
	if job.FileID != "" {
		if f, err := s.Store.MediaFileByID(ctx, job.FileID); err == nil {
			if err := s.deleteMediaFile(ctx, f); err != nil {
				WriteError(w, r, ErrInternal())
				return
			}
		}
	}
	if err := s.Store.MarkMediaJobDeleted(ctx, job.ID); err != nil {
		WriteError(w, r, s.lookupError(ctx, "media job delete", err))
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"id": job.ID, "object": "video.deleted", "deleted": true})
}

// --- following jobs up -------------------------------------------------------------

// mediaJobPollThrough is how stale a job's record may be before a caller's
// poll asks the engine itself instead of waiting for the follower.
const mediaJobPollThrough = 2 * time.Second

// pollMediaJobNow follows a job up during the caller's own poll when its
// record is stale and no one else is following it, so a client polling
// every second sees the engine's state without waiting for the background
// round. It returns the job as recorded afterwards.
//
// The caller waits only while it is still there: when it goes away (a Chat
// reply stopped mid-poll, a client that hung up) the engine's status call
// is cancelled and the caller gets the record it came with at once. The
// bookkeeping (releasing the claim, or keeping and billing a result the
// engine already reported) finishes on its own. Before, the caller sat out
// the whole detached follow-up: the engine call until the client's
// timeout, or a store write waiting out a busy database (5 s), which held
// a stopped Chat reply (and its job's cancel) for that long.
func (s *Server) pollMediaJobNow(ctx context.Context, job *store.MediaJob) *store.MediaJob {
	if time.Since(job.UpdatedAt) < mediaJobPollThrough {
		return job
	}
	out := make(chan *store.MediaJob, 1)
	s.pending.Add(1)
	go func() {
		defer s.pending.Done()
		out <- s.pollMediaJobThrough(ctx, job)
	}()
	select {
	case fresh := <-out:
		return fresh
	case <-ctx.Done():
		return job
	}
}

func (s *Server) pollMediaJobThrough(ctx context.Context, job *store.MediaJob) *store.MediaJob {
	bg := context.WithoutCancel(ctx)
	if ok, err := s.Store.ClaimMediaJob(bg, job.ID, mediaJobClaimHold); err != nil || !ok {
		return job
	}
	s.followMediaJobWith(bg, ctx, job)
	if fresh, err := s.Store.MediaJobByID(bg, job.ID); err == nil {
		return fresh
	}
	return job
}

// mediaCaller makes Janus's own calls to a model's upstream.
type mediaCaller struct {
	s     *Server
	model *store.Model
}

func (c mediaCaller) Do(ctx context.Context, method, path string) (*http.Response, error) {
	return c.s.upstreamDo(ctx, c.model, method, path)
}

// DoBody implements mediajob.BodyCaller (ComfyUI's cancel and cleanup are
// POSTs with JSON).
func (c mediaCaller) DoBody(ctx context.Context, method, path, contentType string, body []byte) (*http.Response, error) {
	return c.s.upstreamDoBody(ctx, c.model, method, path, contentType, body)
}

// BaseURL implements mediajob.BaseURLer (the custom engine adapter tells
// result URLs on the upstream's own host from others).
func (c mediaCaller) BaseURL(ctx context.Context) (string, error) {
	up, err := c.s.cachedUpstreamByID(ctx, c.model.UpstreamID)
	if err != nil {
		return "", err
	}
	return up.BaseURL, nil
}

func (s *Server) mediaCaller(model *store.Model) mediajob.Caller {
	return mediaCaller{s: s, model: model}
}

func (s *Server) mediaJobEngine(ctx context.Context, job *store.MediaJob) (mediajob.Adapter, *store.Model, error) {
	a, ok := mediajob.Get(job.Adapter)
	if !ok {
		return nil, nil, errors.New("no media job adapter named " + job.Adapter)
	}
	model, err := s.Store.ModelByID(ctx, job.ModelID)
	if err != nil {
		return nil, nil, err
	}
	return a, model, nil
}

// StartMediaJobs follows media jobs up and applies retention until the
// server stops.
func (s *Server) StartMediaJobs(ctx context.Context, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		poll := time.NewTicker(mediaJobPollInterval)
		defer poll.Stop()
		sweep := time.NewTicker(mediaSweepInterval)
		defer sweep.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-poll.C:
				s.FollowMediaJobs(ctx)
			case <-sweep.C:
				s.SweepMedia(ctx)
			}
		}
	}()
}

// FollowMediaJobs polls every unfinished job nobody else is following and
// finishes those that ended. It returns how many it finished.
func (s *Server) FollowMediaJobs(ctx context.Context) int {
	jobs, err := s.Store.ClaimMediaJobs(ctx, 20, mediaJobClaimHold)
	if err != nil {
		if ctx.Err() == nil {
			s.Logger.WarnContext(ctx, "claim media jobs", "error", err.Error())
		}
		return 0
	}
	finished := 0
	for _, job := range jobs {
		if ctx.Err() != nil {
			break
		}
		if s.followMediaJob(ctx, job) {
			finished++
		}
	}
	return finished
}

func (s *Server) failMediaJob(ctx context.Context, job *store.MediaJob, code, message string) bool {
	won, err := s.Store.FinishMediaJob(ctx, job.ID, store.MediaJobOutcome{Status: store.MediaJobFailed, ErrorCode: code, ErrorMessage: message})
	if err != nil {
		s.Logger.WarnContext(ctx, "fail a media job", "error", err.Error(), "job_id", job.ID)
	}
	if won {
		s.Logger.InfoContext(ctx, "media job failed (not billed)", "job_id", job.ID, "code", code)
	}
	return won
}

func (s *Server) followMediaJob(ctx context.Context, job *store.MediaJob) bool {
	return s.followMediaJobWith(ctx, ctx, job)
}

// followMediaJobWith is followMediaJob whose engine status call is bounded
// by pollCtx (a caller's poll: cancelled when the caller goes away); the
// bookkeeping around it runs on ctx.
func (s *Server) followMediaJobWith(ctx, pollCtx context.Context, job *store.MediaJob) bool {
	log := s.Logger.With("job_id", job.ID, "upstream_id", job.UpstreamID)
	a, model, err := s.mediaJobEngine(ctx, job)
	if err != nil {
		return s.failMediaJob(ctx, job, "engine_unavailable", "The model or engine that ran this job is no longer configured.")
	}
	caller := s.mediaCaller(model)
	timedOut := time.Since(job.CreatedAt) > mediaJobTimeout
	st, err := a.Poll(pollCtx, caller, job.UpstreamJobID)
	if job.Adapter == mediajob.CustomEngineName {
		// A custom engine's answers are its own shape: never recorded
		// as the job's OpenAI object.
		st.Object = nil
	}
	switch {
	case err != nil && pollCtx.Err() != nil && ctx.Err() == nil:
		// The caller went away mid-poll: nothing was learned. Hand the job
		// back to the background follower instead of holding the claim.
		if err := s.Store.ReleaseMediaJob(ctx, job.ID); err != nil {
			log.WarnContext(ctx, "release a media job", "error", err.Error())
		}
		return false
	case errors.Is(err, mediajob.ErrGone):
		return s.failMediaJob(ctx, job, "engine_lost_job", "The engine no longer has this job; it may have restarted. Start the video again.")
	case err != nil:
		log.WarnContext(ctx, "poll a media job", "error", err.Error())
		if timedOut {
			return s.failMediaJob(ctx, job, "timeout", "The engine did not finish the job within a day.")
		}
		return false
	}
	switch st.State {
	case mediajob.StateFailed, mediajob.StateCancelled:
		code := st.ErrorCode
		if code == "" {
			code = "engine_failed"
		}
		won, _ := s.Store.FinishMediaJob(ctx, job.ID, store.MediaJobOutcome{Status: store.MediaJobFailed,
			ErrorCode: truncate(code, 80), ErrorMessage: truncate(st.ErrorMessage, 500), Object: string(st.Object)})
		return won
	case mediajob.StateCompleted:
		return s.completeMediaJob(ctx, job, a, model, st)
	}
	if timedOut {
		return s.failMediaJob(ctx, job, "timeout", "The engine did not finish the job within a day.")
	}
	if err := s.Store.UpdateMediaJobProgress(ctx, job.ID, st.State, st.Progress, string(st.Object)); err != nil {
		log.WarnContext(ctx, "record media job progress", "error", err.Error())
	}
	// Let the next round poll it again; on errors the claim is kept, which
	// backs off for the claim hold.
	if err := s.Store.ReleaseMediaJob(ctx, job.ID); err != nil {
		log.WarnContext(ctx, "release a media job", "error", err.Error())
	}
	return false
}

// completeMediaJob keeps the result, closes the job and bills it, once. A
// job that a video check covers is judged first: a withheld video is never
// kept or linked; the job ends failed and is still billed.
func (s *Server) completeMediaJob(ctx context.Context, job *store.MediaJob, a mediajob.Adapter, model *store.Model, st mediajob.Status) bool {
	log := s.Logger.With("job_id", job.ID, "upstream_id", job.UpstreamID)
	caller := s.mediaCaller(model)
	setting := s.mediaSetting(ctx)
	var detail jobDetail
	_ = json.Unmarshal([]byte(job.Detail), &detail)
	video := detail.VideoSafety
	var observed []secgw.Violation
	var file *store.MediaFile
	// A sync custom engine video exists nowhere else: it is always kept.
	if preloaded(a) {
		setting.StoreFiles = true
	} else if job.Adapter == mediajob.CustomEngineName {
		if ref, err := customengine.DecodeJobRef(job.UpstreamJobID); err == nil && ref.Sync {
			setting.StoreFiles = true // reaches the ErrSyncResult case below
		}
	}
	if setting.StoreFiles || video != nil {
		res, err := a.Download(ctx, caller, job.UpstreamJobID)
		switch {
		case errors.Is(err, mediajob.ErrSyncResult):
			// The create answer held the video and finishing it then
			// failed: nothing is left to download.
			if time.Since(job.CreatedAt) > time.Minute {
				return s.failMediaJob(ctx, job, "result_not_kept", "The engine's video could not be kept. Start the video again.")
			}
			return false
		case errors.Is(err, mediajob.ErrGone):
			return s.failMediaJob(ctx, job, "engine_lost_job", "The engine finished the video but no longer has it. Start the video again.")
		case err != nil:
			return s.mediaDownloadFailed(ctx, job, err)
		}
		limit := s.blobs().MaxObjectBytes()
		readLimit := limit
		var safety store.ImageSafetySettings
		if video != nil {
			safety = s.imageSafetySettings(ctx)
			readLimit = max(readLimit, safety.VideoBytes())
		}
		data, rerr := io.ReadAll(io.LimitReader(res.Body, readLimit+1))
		_ = res.Body.Close()
		if rerr != nil {
			return s.mediaDownloadFailed(ctx, job, rerr)
		}
		ct := res.ContentType
		if sniffed := http.DetectContentType(data); strings.HasPrefix(sniffed, "video/") {
			ct = sniffed
		}
		if st.Seconds <= 0 && int64(len(data)) <= readLimit {
			// The engine did not say how long the video is (a ComfyUI
			// template without a length setting): bill the file's own length.
			if d, ok := store.MP4Duration(data); ok && d > 0 {
				st.Seconds = d.Seconds()
			}
		}
		if video != nil {
			var found []secgw.Violation
			mime, _ := sniffVideo(ct, data)
			verdict := s.judgeVideo(s.jobRunBill(ctx, &detail, job, model), video, safety, data, mime, int64(len(data)) > readLimit, detail.RequestID, &found)
			if verdict.blocked {
				return s.blockMediaJob(ctx, job, a, model, st, verdict, safety, found)
			}
			observed = found
		}
		switch {
		case !setting.StoreFiles:
		case int64(len(data)) > limit:
			log.InfoContext(ctx, "finished video is larger than the file store allows; it is relayed from the engine", "max_object_bytes", limit)
		default:
			f, err := s.storeMediaFile(ctx, setting, job.OwnerType, job.OwnerID, store.MediaKindVideo, ct, data, job.ID, job.RequestedModel)
			if err != nil {
				log.WarnContext(ctx, "keep a finished video; it is relayed from the engine", "error", err.Error())
			} else {
				file = f
			}
		}
	}
	measured := jobMeasured(job, st)
	outcome := store.MediaJobOutcome{Status: store.MediaJobCompleted, Object: string(st.Object), Bill: true}
	if file != nil {
		outcome.FileID = file.ID
	}
	if measured != nil {
		b, _ := json.Marshal(measured)
		outcome.Measured = string(b)
	}
	won, err := s.Store.FinishMediaJob(ctx, job.ID, outcome)
	if err != nil || !won {
		// Another replica finished it first (and billed it): drop our copy.
		if file != nil {
			_ = s.deleteMediaFile(context.WithoutCancel(ctx), file)
		}
		return false
	}
	s.billMediaJob(ctx, job, model, measured, observed, nil)
	if file != nil {
		if err := a.Cleanup(ctx, caller, job.UpstreamJobID); err != nil {
			log.WarnContext(ctx, "remove the engine's copy of a kept video", "error", err.Error())
		}
	}
	log.InfoContext(ctx, "media job completed", "kept", file != nil)
	return true
}

// mediaDownloadFailed handles a finished video that could not be fetched. The
// next round tries again, until the job's time is up; a video over the
// template's size limit fails at once, because it would every time.
func (s *Server) mediaDownloadFailed(ctx context.Context, job *store.MediaJob, err error) bool {
	s.Logger.WarnContext(ctx, "download a finished media job", "error", err.Error(), "job_id", job.ID, "upstream_id", job.UpstreamID)
	switch {
	case errors.Is(err, mediajob.ErrTooLarge):
		return s.failMediaJob(ctx, job, "result_too_large", "The finished video is larger than the engine template's response limit. Ask for a shorter or smaller video, or have an administrator raise the limit.")
	case ctx.Err() == nil && time.Since(job.CreatedAt) > mediaJobTimeout:
		return s.failMediaJob(ctx, job, "download_failed", "The engine finished the video, but it could not be downloaded within a day of the request. Start the video again.")
	}
	return false
}

// jobMeasured is what a finished job is billed for: what was asked, with
// the engine's own length of what it made when it reports one.
func jobMeasured(job *store.MediaJob, st mediajob.Status) *usage.UnitUse {
	if job.Measured == "" {
		if st.Seconds > 0 && job.Kind == store.MediaKindVideo {
			// Nothing was asked (a fixed-length model): the finished length.
			return &usage.UnitUse{Base: usage.LineVideoSecond, Quantity: st.Seconds, Source: usage.MeasureResponse}
		}
		return nil
	}
	var m usage.UnitUse
	if json.Unmarshal([]byte(job.Measured), &m) != nil {
		return nil
	}
	if st.Seconds > 0 && m.Base == usage.LineVideoSecond {
		m.Quantity, m.Source = st.Seconds, usage.MeasureResponse
	}
	return &m
}

// blockMediaJob ends a job whose video the video check withheld: failed,
// nothing kept, the engine's copy removed, billed (the generation
// happened), and the violation recorded on the billing event.
func (s *Server) blockMediaJob(ctx context.Context, job *store.MediaJob, a mediajob.Adapter, model *store.Model, st mediajob.Status, verdict videoOutcome, safety store.ImageSafetySettings, found []secgw.Violation) bool {
	apiErr := videoBlockError(verdict, safety)
	measured := jobMeasured(job, st)
	outcome := store.MediaJobOutcome{Status: store.MediaJobFailed, ErrorCode: CodeSecurityBlocked, ErrorMessage: truncate(apiErr.Message, 500), Bill: true}
	if measured != nil {
		b, _ := json.Marshal(measured)
		outcome.Measured = string(b)
	}
	won, err := s.Store.FinishMediaJob(ctx, job.ID, outcome)
	if err != nil || !won {
		return false
	}
	s.billMediaJob(ctx, job, model, measured, found, &verdict)
	if err := a.Cleanup(ctx, s.mediaCaller(model), job.UpstreamJobID); err != nil {
		s.Logger.WarnContext(ctx, "remove the engine's copy of a withheld video", "error", err.Error(), "job_id", job.ID)
	}
	s.Logger.InfoContext(ctx, "media job withheld by video safety (billed)", "job_id", job.ID, "child", verdict.child, "unchecked", verdict.failed)
	return true
}

// billMediaJob records the finished job's usage, priced by the model's
// price builder lines (per video second) like any other request.
func (s *Server) billMediaJob(ctx context.Context, job *store.MediaJob, model *store.Model, measured *usage.UnitUse, found []secgw.Violation, blocked *videoOutcome) {
	var detail jobDetail
	_ = json.Unmarshal([]byte(job.Detail), &detail)
	event := &store.UsageEvent{
		EndpointPath: "/v1/videos", HTTPMethod: http.MethodPost, HTTPStatus: http.StatusOK,
		Modality:  usage.ModalityForPath("/v1/videos"),
		RequestID: truncate("media_job:"+job.ID, maxRequestIDLen),
		UserID:    detail.UserID, TokenID: detail.TokenID, ServiceTokenID: detail.ServiceTokenID,
		TeamIDs: detail.TeamIDs, GroupIDs: append([]string{}, detail.GroupIDs...), ClientApp: detail.ClientApp,
		Measured: measured, RequestedModelName: job.RequestedModel,
	}
	s.stampServedModel(ctx, event, model)
	if job.AccessID != "" && job.AccessID != job.ModelID {
		event.ManagedModelID, event.RequestedModelName = job.AccessID, job.RequestedModel
	}
	rates := usage.Rates{
		InNano: model.RateInNano, OutNano: model.RateOutNano, CachedNano: model.RateCachedNano,
		CacheWrite5mNano: model.RateCacheWrite5mNano, CacheWrite1hNano: model.RateCacheWrite1hNano,
		Lines: model.PriceLines(),
	}
	card := s.cachedRateCard(ctx, model.ID)
	if card.OK {
		rates = card.rates()
	}
	stampReportingCost(event, rates, card.OK, s.Config.LocalOnly)
	s.applyUsageMetered(event, adapter.Usage{}, rates, -1)
	s.priceRequest(event, rates)
	settleReportingCost(event, s.Config.LocalOnly)
	subject := quota.UserSubject(detail.UserID, splitNonEmpty(detail.TeamIDs))
	if detail.ServiceTokenID != "" {
		subject = quota.ServiceTokenSubject(detail.ServiceTokenID)
	}
	// This event counts the video (one, its real length, its cost); the
	// job's media quota hold is released once it is written.
	event.QuotaHoldRef = job.ID
	switch {
	case blocked != nil:
		event.SecgwAction = store.SecgwActionBlocked
		event.ErrorCode = CodeSecurityBlocked
	case len(found) > 0:
		event.SecgwAction = store.SecgwActionObserved
	case detail.VideoSafety != nil:
		event.SecgwAction = store.SecgwActionChecked
	}
	if len(found) > 0 {
		event.SecgwViolations = secgw.Recorded(found)
		s.attachSecgwViolations(event, nil, found)
	}
	if blocked != nil && blocked.child && detail.VideoSafety != nil {
		s.attachFamilyNotice(event, &familyNotice{userID: detail.VideoSafety.UserID, action: store.SecgwActionBlocked, reply: true, failed: blocked.failed})
	}
	s.recordEvent(ctx, event, subject, model, nil)
}
