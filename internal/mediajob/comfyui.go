package mediajob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/torvanis/janus/internal/comfyui"
)

// ComfyUIName is the adapter for ComfyUI workflow-template jobs. The job id
// Janus keeps is "<prompt id>|<modality>|<output node ids, comma-separated>":
// ComfyUI's history does not say which nodes are the template's result, and
// the job must still be readable after the template changes.
const ComfyUIName = "comfyui"

func init() { Register(ComfyUI{}) }

// BodyCaller is a Caller that can also send a request body (ComfyUI's
// cancel and cleanup routes are POSTs with JSON).
type BodyCaller interface {
	DoBody(ctx context.Context, method, path, contentType string, body []byte) (*http.Response, error)
}

// ComfyUI follows ComfyUI prompts up.
type ComfyUI struct{}

// Name implements Adapter.
func (ComfyUI) Name() string { return ComfyUIName }

// ComfyUIJobID builds the id Janus stores for a ComfyUI prompt.
func ComfyUIJobID(promptID, modality string, outputs []string) string {
	return promptID + "|" + modality + "|" + strings.Join(outputs, ",")
}

type comfyJob struct {
	promptID string
	modality string
	outputs  []string
}

func parseComfyJobID(id string) (comfyJob, error) {
	parts := strings.SplitN(id, "|", 3)
	if len(parts) != 3 || parts[0] == "" {
		return comfyJob{}, fmt.Errorf("not a ComfyUI job id")
	}
	j := comfyJob{promptID: parts[0], modality: parts[1]}
	for _, o := range strings.Split(parts[2], ",") {
		if o = strings.TrimSpace(o); o != "" {
			j.outputs = append(j.outputs, o)
		}
	}
	return j, nil
}

type callerDoer struct{ c Caller }

func (d callerDoer) Do(ctx context.Context, method, p, ct string, body []byte) (*http.Response, error) {
	if body == nil {
		return d.c.Do(ctx, method, p)
	}
	bc, ok := d.c.(BodyCaller)
	if !ok {
		return nil, errors.New("this caller cannot send a request body")
	}
	return bc.DoBody(ctx, method, p, ct, body)
}

func comfyClient(c Caller) comfyui.Client { return comfyui.Client{D: callerDoer{c}} }

// Adopt reads the answer Janus itself made for the create call:
// {"id": "<job id>", "status": "queued", …}.
func (ComfyUI) Adopt(body []byte) (string, Status, error) {
	var v struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return "", Status{}, err
	}
	if _, err := parseComfyJobID(v.ID); err != nil {
		return "", Status{}, err
	}
	// The answer (length, size, seed) is kept as the job's object; polls
	// only change its status.
	return v.ID, Status{State: StateQueued, Object: body}, nil
}

// Poll implements Adapter: history first (finished prompts), then the
// queue (waiting or running). A prompt in neither was lost (ComfyUI
// restarted, or its history was cleared).
func (ComfyUI) Poll(ctx context.Context, c Caller, id string) (Status, error) {
	j, err := parseComfyJobID(id)
	if err != nil {
		return Status{}, err
	}
	cl := comfyClient(c)
	for attempt := 0; attempt < 2; attempt++ {
		h, found, err := cl.History(ctx, j.promptID)
		if err != nil {
			return Status{}, err
		}
		if found {
			return statusFromHistory(h, j), nil
		}
		q, err := cl.Queue(ctx)
		if err != nil {
			return Status{}, err
		}
		running, pending := q.Has(j.promptID)
		switch {
		case running:
			return objectStatus(StateInProgress, 0), nil
		case pending:
			return objectStatus(StateQueued, 0), nil
		}
		// It may have finished between the two reads: look once more.
	}
	return Status{}, ErrGone
}

func objectStatus(state string, progress int) Status {
	return Status{State: state, Progress: progress}
}

func statusFromHistory(h *comfyui.HistoryEntry, j comfyJob) Status {
	if !h.Succeeded() {
		st := objectStatus(StateFailed, 0)
		st.ErrorCode, st.ErrorMessage = "engine_failed", h.Failure()
		if h.Interrupted() {
			st.State, st.ErrorCode = StateCancelled, "cancelled"
		}
		return st
	}
	if len(h.Files(j.outputs, j.modality)) == 0 {
		st := objectStatus(StateFailed, 0)
		st.ErrorCode = "no_output"
		st.ErrorMessage = "The workflow finished but its output node made no " + j.modality + " file. Check the template's output node."
		return st
	}
	return objectStatus(StateCompleted, 100)
}

// Download implements Adapter: the first result file of the template's
// output nodes.
func (ComfyUI) Download(ctx context.Context, c Caller, id string) (*Result, error) {
	j, err := parseComfyJobID(id)
	if err != nil {
		return nil, err
	}
	cl := comfyClient(c)
	h, found, err := cl.History(ctx, j.promptID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrGone
	}
	files := h.Files(j.outputs, j.modality)
	if len(files) == 0 {
		return nil, ErrGone
	}
	resp, err := cl.View(ctx, files[0])
	if errors.Is(err, comfyui.ErrNotFound) {
		return nil, ErrGone
	}
	if err != nil {
		return nil, err
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" || ct == "application/octet-stream" {
		ct = map[string]string{".mp4": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime", ".gif": "image/gif",
			".webp": "image/webp", ".flac": "audio/flac", ".mp3": "audio/mpeg", ".wav": "audio/wav", ".ogg": "audio/ogg"}[strings.ToLower(path.Ext(files[0].Filename))]
	}
	return &Result{Body: resp.Body, ContentType: ct, Size: resp.ContentLength}, nil
}

// Cancel implements Adapter: out of the waiting queue, and stopped when it
// is the running prompt.
func (ComfyUI) Cancel(ctx context.Context, c Caller, id string) error {
	j, err := parseComfyJobID(id)
	if err != nil {
		return err
	}
	return comfyClient(c).Cancel(ctx, j.promptID)
}

// Cleanup implements Adapter. ComfyUI can forget the prompt's history,
// which stops /history from naming the files, but it has no route that
// deletes output files: they stay in the engine's output folder (under
// janus/) until a cleanup job removes them (see the admin docs).
func (ComfyUI) Cleanup(ctx context.Context, c Caller, id string) error {
	j, err := parseComfyJobID(id)
	if err != nil {
		return err
	}
	return comfyClient(c).Forget(ctx, j.promptID)
}
