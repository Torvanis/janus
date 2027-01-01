package mediajob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/safehttp"
)

// CustomEngineName is the adapter for custom engine (template-described)
// jobs. The job id Janus keeps is the customengine.JobRef JSON: the engine's
// job id plus the template's job part (poll, status, result, fetch, cancel,
// response cap, fetch hosts), so a job keeps working on the template
// version it started with even after the template is edited or deleted.
const CustomEngineName = "custom_engine"

func init() { Register(CustomEngine{}) }

// ErrSyncResult is Download's answer for a sync job: the engine gave the
// result in its create answer, which the gateway keeps itself; there is
// nothing left on the engine to download.
var ErrSyncResult = errors.New("this custom engine job's result came in the create answer; the gateway keeps it")

// BaseURLer is implemented by a Caller that knows its upstream's base URL.
// The custom engine adapter needs it to tell a result URL on the upstream's
// own host (fetched through the Caller, with the upstream's credential)
// from one elsewhere (fetched only when listed in fetch_hosts, without
// credentials).
type BaseURLer interface {
	BaseURL(ctx context.Context) (string, error)
}

// CustomEngine follows custom engine jobs up. Client fetches result URLs on
// fetch_hosts (nil: a plain client); it never carries credentials and
// never follows a redirect to another host.
type CustomEngine struct {
	Client *http.Client
}

// Name implements Adapter.
func (CustomEngine) Name() string { return CustomEngineName }

// Adopt implements Adapter but cannot work alone: the engine's create
// answer means nothing without the template's job part. Use
// CustomEngineAdopt, or CustomEngineFor(ref) where an Adapter is needed.
func (CustomEngine) Adopt([]byte) (string, Status, error) {
	return "", Status{}, errors.New("custom engine jobs need their template: adopt them with mediajob.CustomEngineAdopt or CustomEngineFor")
}

// CustomEngineAdopt reads the engine's create answer through ref (built by
// customengine.NewJobRef) and returns the job id Janus stores (the encoded
// reference, engine job id filled in) and the first status. A sync ref
// (the answer already holds the media) is completed at once.
func CustomEngineAdopt(ref customengine.JobRef, body []byte) (string, Status, error) {
	if ref.Sync {
		ref.EngineID = ""
		id, err := ref.Encode()
		if err != nil {
			return "", Status{}, err
		}
		return id, Status{State: StateCompleted, Progress: 100}, nil
	}
	if ref.Job == nil {
		return "", Status{}, errors.New("the custom engine template has no job part")
	}
	doc, err := customengine.DecodeJSON(body)
	if err != nil {
		return "", Status{}, err
	}
	engineID, err := customengine.JobID(doc, ref.Job)
	if err != nil {
		return "", Status{}, err
	}
	ref.EngineID = engineID
	id, err := ref.Encode()
	if err != nil {
		return "", Status{}, err
	}
	st := statusOf(customengine.ReadJobStatus(doc, ref.Job))
	st.Object = body
	return id, st, nil
}

// CustomEngineFor is the custom engine adapter bound to one job reference,
// for code that adopts through the Adapter interface: its Adopt is
// CustomEngineAdopt(ref, body); the rest is CustomEngine's.
func CustomEngineFor(ref customengine.JobRef) Adapter { return boundCustomEngine{ref: ref} }

type boundCustomEngine struct {
	CustomEngine
	ref customengine.JobRef
}

func (b boundCustomEngine) Adopt(body []byte) (string, Status, error) {
	return CustomEngineAdopt(b.ref, body)
}

// statusOf maps a read poll answer onto the adapter states.
func statusOf(js customengine.JobStatus) Status {
	st := Status{Progress: max(int(js.Progress), 0)}
	switch js.State {
	case customengine.JobDone:
		st.State, st.Progress = StateCompleted, 100
	case customengine.JobFailed:
		st.State, st.ErrorCode, st.ErrorMessage = StateFailed, "engine_failed", js.Error
		switch strings.ToLower(strings.TrimSpace(js.Raw)) {
		case "cancelled", "canceled":
			st.State, st.ErrorCode = StateCancelled, "cancelled"
		}
	default:
		switch strings.ToLower(strings.TrimSpace(js.Raw)) {
		case "queued", "pending", "submitted", "waiting", "starting", "in_queue", "in-queue":
			st.State = StateQueued
		default:
			st.State = StateInProgress
		}
	}
	return st
}

func decodeRef(id string) (*customengine.JobRef, error) {
	ref, err := customengine.DecodeJobRef(id)
	if err != nil {
		return nil, err
	}
	if !ref.Sync && ref.Job == nil {
		return nil, errors.New("the custom engine job reference has no job part")
	}
	return ref, nil
}

func responseCap(ref *customengine.JobRef) int64 {
	if ref.MaxResponseBytes > 0 {
		return ref.MaxResponseBytes
	}
	return customengine.Limits{}.ResponseCap()
}

// callJob makes one of the job's calls and returns the 2xx answer; 404 is
// ErrGone and other answers an error carrying the engine's message.
func callJob(ctx context.Context, c Caller, ref *customengine.JobRef, call customengine.Call) (*http.Response, error) {
	method, path, err := customengine.RenderCall(call, map[string]any{"job_id": ref.EngineID, "model": ref.Model})
	if err != nil {
		return nil, err
	}
	var resp *http.Response
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		bc, ok := c.(BodyCaller)
		if !ok {
			return nil, errors.New("this caller cannot send a request body")
		}
		resp, err = bc.DoBody(ctx, method, path, "application/json", []byte("{}"))
	default:
		resp, err = c.Do(ctx, method, path)
	}
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrGone
	}
	errPath := ""
	if ref.Job != nil {
		errPath = ref.Job.Error
	}
	return nil, fmt.Errorf("the engine answered HTTP %d: %s", resp.StatusCode, customengine.ErrorMessage(body, errPath))
}

// readCapped reads a whole answer, refusing one over limit bytes.
func readCapped(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("the engine's answer is %w of %d bytes", ErrTooLarge, limit)
	}
	return b, nil
}

// poll makes the poll call and returns the answer body and its decoded form.
func poll(ctx context.Context, c Caller, ref *customengine.JobRef) ([]byte, any, error) {
	resp, err := callJob(ctx, c, ref, ref.Job.Poll)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := readCapped(resp.Body, responseCap(ref))
	if err != nil {
		return nil, nil, err
	}
	doc, err := customengine.DecodeJSON(body)
	if err != nil {
		return nil, nil, err
	}
	return body, doc, nil
}

// Poll implements Adapter.
func (CustomEngine) Poll(ctx context.Context, c Caller, id string) (Status, error) {
	ref, err := decodeRef(id)
	if err != nil {
		return Status{}, err
	}
	if ref.Sync {
		return Status{State: StateCompleted, Progress: 100}, nil
	}
	body, doc, err := poll(ctx, c, ref)
	if err != nil {
		return Status{}, err
	}
	st := statusOf(customengine.ReadJobStatus(doc, ref.Job))
	st.Object = body
	if st.State == StateCompleted && ref.UsageSeconds != "" {
		// The template says where the engine reports the finished
		// length: that is what the job is billed for.
		if secs, ok := customengine.ExtractNumber(doc, ref.UsageSeconds); ok && secs > 0 {
			st.Seconds = min(secs, 24*3600)
		}
	}
	return st, nil
}

// Download implements Adapter: the first result, read from the fetch call's
// answer when the template has one, else from a fresh poll answer. A URL
// result is fetched under the host rule (see fetchURL).
func (a CustomEngine) Download(ctx context.Context, c Caller, id string) (*Result, error) {
	ref, err := decodeRef(id)
	if err != nil {
		return nil, err
	}
	if ref.Sync {
		return nil, ErrSyncResult
	}
	limit := responseCap(ref)
	var media []customengine.Media
	if ref.Job.Fetch != nil {
		resp, err := callJob(ctx, c, ref, *ref.Job.Fetch)
		if err != nil {
			return nil, err
		}
		if ref.Job.Result.Type == customengine.ResultRaw {
			// Stream the file instead of holding it in memory.
			return cappedResult(resp, limit)
		}
		body, err := readCapped(resp.Body, limit)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if media, err = customengine.ExtractResult(body, resp.Header.Get("Content-Type"), ref.Job.Result, ""); err != nil {
			return nil, err
		}
	} else {
		if ref.Job.Result.Type == customengine.ResultRaw {
			return nil, errors.New("a raw job result needs a fetch call; the poll answer is the job's status")
		}
		_, doc, err := poll(ctx, c, ref)
		if err != nil {
			return nil, err
		}
		if media, err = customengine.ExtractResultFrom(doc, ref.Job.Result, ""); err != nil {
			return nil, err
		}
	}
	m := media[0]
	if m.URL == "" {
		return &Result{Body: io.NopCloser(bytes.NewReader(m.Bytes)), ContentType: m.ContentType, Size: int64(len(m.Bytes))}, nil
	}
	return a.fetchURL(ctx, c, ref, m.URL, limit)
}

// fetchURL fetches a result URL. A relative URL, or an absolute one under
// the upstream's base URL, goes through the Caller (the upstream's
// credential and header policy). Any other host must be listed in the
// template's fetch_hosts and is fetched without credentials, never
// following a redirect to another host.
func (a CustomEngine) fetchURL(ctx context.Context, c Caller, ref *customengine.JobRef, raw string, limit int64) (*Result, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("the engine's result URL is not valid: %w", safehttp.WithoutURL(err))
	}
	if !u.IsAbs() && u.Host == "" {
		p := u.EscapedPath()
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		if u.RawQuery != "" {
			p += "?" + u.RawQuery
		}
		return callerFetch(ctx, c, p, limit)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("the engine's result URL uses %q; only http and https are fetched", u.Scheme)
	}
	if b, ok := c.(BaseURLer); ok {
		if baseRaw, err := b.BaseURL(ctx); err == nil {
			if base, err := url.Parse(baseRaw); err == nil && strings.EqualFold(base.Host, u.Host) && base.Scheme == u.Scheme {
				prefix := strings.TrimRight(base.EscapedPath(), "/")
				if p := u.EscapedPath(); strings.HasPrefix(p, prefix+"/") {
					p = strings.TrimPrefix(p, prefix)
					if u.RawQuery != "" {
						p += "?" + u.RawQuery
					}
					return callerFetch(ctx, c, p, limit)
				}
				// Same host outside the base path: no credentials.
				return a.plainFetch(ctx, u, limit)
			}
		}
	}
	host := strings.ToLower(u.Hostname())
	if !slices.ContainsFunc(ref.FetchHosts, func(h string) bool { return strings.EqualFold(strings.TrimSpace(h), host) }) {
		return nil, fmt.Errorf("the engine's result URL is on %s, which is neither the upstream's host nor in the template's fetch_hosts", host)
	}
	return a.plainFetch(ctx, u, limit)
}

// CustomEngineFetch fetches a result URL from a custom engine's synchronous
// answer under the same rules as a job's result (see fetchURL): the
// upstream's own host through c, a fetch_hosts entry with client and no
// credentials, nothing else.
func CustomEngineFetch(ctx context.Context, c Caller, client *http.Client, fetchHosts []string, raw string, limit int64) (*Result, error) {
	return CustomEngine{Client: client}.fetchURL(ctx, c, &customengine.JobRef{FetchHosts: fetchHosts}, raw, limit)
}

func callerFetch(ctx context.Context, c Caller, path string, limit int64) (*Result, error) {
	resp, err := c.Do(ctx, http.MethodGet, path)
	if err != nil {
		return nil, fmt.Errorf("fetch the engine's result: %w", safehttp.WithoutURL(err)) // the path can be signed
	}
	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, ErrGone
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("the engine answered HTTP %d for the result file", resp.StatusCode)
	}
	return cappedResult(resp, limit)
}

func (a CustomEngine) plainFetch(ctx context.Context, u *url.URL, limit int64) (*Result, error) {
	base := a.Client
	if base == nil {
		base = http.DefaultClient
	}
	host := u.Host
	client := *base
	client.Jar = nil
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !strings.EqualFold(req.URL.Host, host) {
			return fmt.Errorf("the result URL redirects to another host (%s); not followed", req.URL.Hostname())
		}
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch the engine's result from %s: %w", host, safehttp.WithoutURL(err)) // the address can be signed
	}
	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, ErrGone
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("the result URL answered HTTP %d", resp.StatusCode)
	}
	return cappedResult(resp, limit)
}

// cappedResult streams a response body, failing the read once it passes
// limit bytes.
func cappedResult(resp *http.Response, limit int64) (*Result, error) {
	if resp.ContentLength > limit {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("the engine's result is %d bytes, %w of %d bytes", resp.ContentLength, ErrTooLarge, limit)
	}
	ct := resp.Header.Get("Content-Type")
	return &Result{Body: &capReader{rc: resp.Body, left: limit, limit: limit}, ContentType: ct, Size: resp.ContentLength}, nil
}

type capReader struct {
	rc          io.ReadCloser
	left, limit int64
}

func (r *capReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		// One more byte means the file is over the cap.
		var one [1]byte
		if n, _ := r.rc.Read(one[:]); n > 0 {
			return 0, fmt.Errorf("the engine's result is %w of %d bytes", ErrTooLarge, r.limit)
		}
		return 0, io.EOF
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.rc.Read(p)
	r.left -= int64(n)
	return n, err
}

func (r *capReader) Close() error { return r.rc.Close() }

// Cancel implements Adapter: the template's cancel call, when it has one.
func (CustomEngine) Cancel(ctx context.Context, c Caller, id string) error {
	ref, err := decodeRef(id)
	if err != nil {
		return err
	}
	if ref.Sync || ref.Job.Cancel == nil {
		return nil
	}
	resp, err := callJob(ctx, c, ref, *ref.Job.Cancel)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.Body.Close()
}

// Cleanup implements Adapter: templates describe no delete call.
func (CustomEngine) Cleanup(context.Context, Caller, string) error { return nil }
