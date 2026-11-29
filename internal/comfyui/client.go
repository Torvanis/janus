package comfyui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
)

// Doer sends one request to a ComfyUI server. path is relative to the
// server root and may carry a query. Janus's implementation adds the
// upstream's credential and header policy.
type Doer interface {
	Do(ctx context.Context, method, path, contentType string, body []byte) (*http.Response, error)
}

// HTTPDoer is a Doer for a base URL. header is added to every request
// (an Authorization header for an authenticating proxy in front of ComfyUI).
type HTTPDoer struct {
	BaseURL string
	Client  *http.Client
	Header  http.Header
}

// Do implements Doer.
func (d HTTPDoer) Do(ctx context.Context, method, path, contentType string, body []byte) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(d.BaseURL, "/")+path, rd)
	if err != nil {
		return nil, err
	}
	for k, vs := range d.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	c := d.Client
	if c == nil {
		c = http.DefaultClient
	}
	return c.Do(req)
}

// Client speaks ComfyUI's HTTP routes.
type Client struct{ D Doer }

// ErrNotFound is a 404 from the engine.
var ErrNotFound = errors.New("comfyui: not found")

// SubmitError is ComfyUI refusing a prompt (validation failed).
type SubmitError struct {
	Status  int
	Message string
}

func (e *SubmitError) Error() string { return e.Message }

const maxJSONBody = 32 << 20 // /object_info is several MB on a full install

func (c Client) json(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	ct := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ct = b, "application/json"
	}
	resp, err := c.D.Do(ctx, method, path, ct, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBody))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("ComfyUI answered HTTP %d to %s %s", resp.StatusCode, method, strings.SplitN(path, "?", 2)[0])
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("ComfyUI's answer to %s is not JSON: %v", strings.SplitN(path, "?", 2)[0], err)
	}
	return nil
}

// Submit queues a filled-in graph under Janus's own prompt id.
func (c Client) Submit(ctx context.Context, g Graph, promptID, clientID string) error {
	b, err := json.Marshal(map[string]any{"prompt": g, "prompt_id": promptID, "client_id": clientID})
	if err != nil {
		return err
	}
	resp, err := c.D.Do(ctx, http.MethodPost, "/prompt", "application/json", b)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusOK {
		var ok struct {
			PromptID string `json:"prompt_id"`
		}
		if json.Unmarshal(raw, &ok) == nil && ok.PromptID != "" && ok.PromptID != promptID {
			return fmt.Errorf("ComfyUI queued the prompt under another id (%s); it may not honor prompt_id", ok.PromptID)
		}
		return nil
	}
	return &SubmitError{Status: resp.StatusCode, Message: submitRefusal(resp.StatusCode, raw)}
}

// submitRefusal turns ComfyUI's {"error": {...}, "node_errors": {...}} into
// one readable line.
func submitRefusal(status int, raw []byte) string {
	var doc struct {
		Error      json.RawMessage `json:"error"`
		NodeErrors map[string]struct {
			ClassType string `json:"class_type"`
			Errors    []struct {
				Message string `json:"message"`
				Details string `json:"details"`
			} `json:"errors"`
		} `json:"node_errors"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return fmt.Sprintf("ComfyUI refused the workflow (HTTP %d)", status)
	}
	msg := ""
	var e struct {
		Message string `json:"message"`
		Details string `json:"details"`
	}
	if json.Unmarshal(doc.Error, &e) == nil && e.Message != "" {
		msg = e.Message
		if e.Details != "" && e.Details != e.Message {
			msg += ": " + e.Details
		}
	} else {
		var s string
		if json.Unmarshal(doc.Error, &s) == nil {
			msg = s
		}
	}
	var parts []string
	for id, ne := range doc.NodeErrors {
		for _, x := range ne.Errors {
			d := x.Message
			if x.Details != "" {
				d += " (" + x.Details + ")"
			}
			parts = append(parts, "node "+id+" "+ne.ClassType+": "+d)
		}
	}
	if len(parts) > 0 {
		if len(parts) > 3 {
			parts = parts[:3]
		}
		msg += " — " + strings.Join(parts, "; ")
	}
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", status)
	}
	return "ComfyUI refused the workflow: " + msg
}

// History reads a finished prompt. found is false while it is queued or
// running (ComfyUI answers {} until then).
func (c Client) History(ctx context.Context, promptID string) (*HistoryEntry, bool, error) {
	var doc map[string]*HistoryEntry
	if err := c.json(ctx, http.MethodGet, "/history/"+url.PathEscape(promptID), nil, &doc); err != nil {
		return nil, false, err
	}
	h, ok := doc[promptID]
	if !ok || h == nil {
		return nil, false, nil
	}
	return h, true, nil
}

// QueueState is where a prompt sits in ComfyUI's queue.
type QueueState struct {
	Running []string
	Pending []string
}

// Has reports whether the prompt is running or waiting.
func (q QueueState) Has(id string) (running, pending bool) {
	return contains(q.Running, id), contains(q.Pending, id)
}

// Len is how many prompts are running or waiting.
func (q QueueState) Len() int { return len(q.Running) + len(q.Pending) }

// Queue reads GET /queue. Items are [number, prompt_id, prompt, extra, outputs].
func (c Client) Queue(ctx context.Context) (QueueState, error) {
	var doc struct {
		Running [][]json.RawMessage `json:"queue_running"`
		Pending [][]json.RawMessage `json:"queue_pending"`
	}
	if err := c.json(ctx, http.MethodGet, "/queue", nil, &doc); err != nil {
		return QueueState{}, err
	}
	ids := func(items [][]json.RawMessage) []string {
		var out []string
		for _, it := range items {
			if len(it) < 2 {
				continue
			}
			var id string
			if json.Unmarshal(it[1], &id) == nil {
				out = append(out, id)
			}
		}
		return out
	}
	return QueueState{Running: ids(doc.Running), Pending: ids(doc.Pending)}, nil
}

// Cancel stops a prompt: it is removed from the waiting queue, and when it
// is the one running, interrupted. ComfyUI's /interrupt with a prompt_id
// only stops that prompt, never someone else's.
func (c Client) Cancel(ctx context.Context, promptID string) error {
	err1 := c.json(ctx, http.MethodPost, "/queue", map[string]any{"delete": []string{promptID}}, nil)
	err2 := c.json(ctx, http.MethodPost, "/interrupt", map[string]any{"prompt_id": promptID}, nil)
	return errors.Join(err1, err2)
}

// Forget removes a finished prompt from ComfyUI's history. The output files
// themselves stay on the engine's disk: ComfyUI has no route that deletes
// them (see the admin docs for a cleanup job).
func (c Client) Forget(ctx context.Context, promptID string) error {
	return c.json(ctx, http.MethodPost, "/history", map[string]any{"delete": []string{promptID}}, nil)
}

// View streams one output file.
func (c Client) View(ctx context.Context, f FileRef) (*http.Response, error) {
	q := url.Values{}
	q.Set("filename", f.Filename)
	q.Set("subfolder", f.Subfolder)
	t := f.Type
	if t == "" {
		t = "output"
	}
	q.Set("type", t)
	resp, err := c.D.Do(ctx, http.MethodGet, "/view?"+q.Encode(), "", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("ComfyUI answered HTTP %d for an output file", resp.StatusCode)
	}
	return resp, nil
}

// UploadImage stores an input image in ComfyUI's input folder (subfolder
// "janus") and returns the value a LoadImage node takes for it.
func (c Client) UploadImage(ctx context.Context, name string, data []byte) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image"; filename=%q`, name))
	ct := http.DetectContentType(data)
	if !strings.HasPrefix(ct, "image/") {
		ct = "application/octet-stream"
	}
	h.Set("Content-Type", ct)
	part, err := mw.CreatePart(h)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(data); err != nil {
		return "", err
	}
	for k, v := range map[string]string{"type": "input", "subfolder": "janus", "overwrite": "true"} {
		if err := mw.WriteField(k, v); err != nil {
			return "", err
		}
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	resp, err := c.D.Do(ctx, http.MethodPost, "/upload/image", mw.FormDataContentType(), buf.Bytes())
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ComfyUI refused the input image upload (HTTP %d)", resp.StatusCode)
	}
	var out struct {
		Name      string `json:"name"`
		Subfolder string `json:"subfolder"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Name == "" {
		return "", fmt.Errorf("ComfyUI's answer to the image upload names no file")
	}
	if out.Subfolder != "" {
		return out.Subfolder + "/" + out.Name, nil
	}
	return out.Name, nil
}

// SystemStats reads GET /system_stats (the health check).
func (c Client) SystemStats(ctx context.Context) (Stats, error) {
	var s Stats
	err := c.json(ctx, http.MethodGet, "/system_stats", nil, &s)
	return s, err
}

// Stats is the part of /system_stats Janus shows.
type Stats struct {
	System struct {
		Version  string `json:"comfyui_version"`
		RAMTotal int64  `json:"ram_total"`
		RAMFree  int64  `json:"ram_free"`
		Python   string `json:"python_version"`
		PyTorch  string `json:"pytorch_version"`
	} `json:"system"`
	Devices []struct {
		Name      string `json:"name"`
		Type      string `json:"type"`
		VRAMTotal int64  `json:"vram_total"`
		VRAMFree  int64  `json:"vram_free"`
	} `json:"devices"`
}

// ObjectInfo reads GET /object_info: every node class the engine has.
func (c Client) ObjectInfo(ctx context.Context) (map[string]NodeInfo, error) {
	var out map[string]NodeInfo
	if err := c.json(ctx, http.MethodGet, "/object_info", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}
