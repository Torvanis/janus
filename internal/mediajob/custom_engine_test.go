package mediajob

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/torvanis/janus/internal/customengine"
)

// engineCaller is the gateway's caller: upstream base + credential.
type engineCaller struct{ base string }

func (c engineCaller) DoBody(ctx context.Context, method, path, ct string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer up-key")
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	return http.DefaultClient.Do(req)
}

func (c engineCaller) Do(ctx context.Context, method, path string) (*http.Response, error) {
	return c.DoBody(ctx, method, path, "", nil)
}

func (c engineCaller) BaseURL(context.Context) (string, error) { return c.base, nil }

var videoBytes = []byte("\x00\x00\x00\x18ftypmp42 fake video")

// testEngine is a job engine: GET /jobs/{id} answers running (progress
// 0.4) on the first poll, then pollDone.
type testEngine struct {
	polls     atomic.Int32
	pollDone  string
	cancelled atomic.Bool
	srv       *httptest.Server
}

func newTestEngine(t *testing.T, pollDone string) *testEngine {
	e := &testEngine{pollDone: pollDone}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/jobs/j1" && r.Method == http.MethodGet:
			if e.polls.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"status":"running","progress":0.4}`)
				return
			}
			_, _ = io.WriteString(w, strings.ReplaceAll(e.pollDone, "BASE", e.srv.URL))
		case r.URL.Path == "/jobs/j1/content":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(videoBytes)
		case r.URL.Path == "/jobs/j1/cancel" && r.Method == http.MethodPost:
			e.cancelled.Store(true)
			_, _ = io.WriteString(w, `{}`)
		case r.URL.Path == "/files/v.mp4":
			if r.Header.Get("Authorization") != "Bearer up-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(videoBytes)
		case r.URL.Path == "/redirect-out":
			http.Redirect(w, r, e.srv.URL+"/files/v.mp4", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"detail":"no such job"}`)
		}
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func testJob(result customengine.Result) *customengine.Job {
	return &customengine.Job{
		ID: "$.job_id", Poll: customengine.Call{Method: "GET", Path: "/jobs/{{job_id}}"},
		Status: "$.status", Done: []string{"done"}, Failed: []string{"failed", "cancelled"},
		Progress: "$.progress", Error: "$.error", Result: result,
		Cancel: &customengine.Call{Method: "POST", Path: "/jobs/{{job_id}}/cancel"},
	}
}

func adopt(t *testing.T, ref customengine.JobRef) string {
	t.Helper()
	id, st, err := CustomEngineAdopt(ref, []byte(`{"job_id":"j1","status":"queued"}`))
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if st.State != StateQueued || string(st.Object) == "" {
		t.Fatalf("adopt status = %+v", st)
	}
	if r, err := customengine.DecodeJobRef(id); err != nil || r.EngineID != "j1" {
		t.Fatalf("job id %q: %+v %v", id, r, err)
	}
	return id
}

func readAll(t *testing.T, r *Result) []byte {
	t.Helper()
	defer func() { _ = r.Body.Close() }()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read result: %v", err)
	}
	return b
}

// runJob polls until done, checking the running poll on the way.
func runJob(t *testing.T, c Caller, id string) {
	t.Helper()
	a := CustomEngine{}
	st, err := a.Poll(context.Background(), c, id)
	if err != nil || st.State != StateInProgress || st.Progress != 40 {
		t.Fatalf("first poll = %+v %v, want in_progress 40", st, err)
	}
	st, err = a.Poll(context.Background(), c, id)
	if err != nil || st.State != StateCompleted || st.Progress != 100 {
		t.Fatalf("second poll = %+v %v, want completed", st, err)
	}
}

func TestCustomEngineURLResults(t *testing.T) {
	urlResult := customengine.Result{Type: customengine.ResultURL, Path: "$.output.url"}
	for _, tc := range []struct{ name, url string }{
		{"relative", "/files/v.mp4"},
		{"absolute same host", "BASE/files/v.mp4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEngine(t, `{"status":"done","output":{"url":"`+tc.url+`"}}`)
			c := engineCaller{base: e.srv.URL}
			id := adopt(t, customengine.JobRef{Model: "m", Job: testJob(urlResult), MaxResponseBytes: 1 << 20})
			runJob(t, c, id)
			res, err := CustomEngine{}.Download(context.Background(), c, id)
			if err != nil {
				t.Fatalf("download: %v", err)
			}
			if got := readAll(t, res); !bytes.Equal(got, videoBytes) || res.ContentType != "video/mp4" {
				t.Fatalf("result = %q %s", got, res.ContentType)
			}
		})
	}
}

func TestCustomEngineForeignHost(t *testing.T) {
	var sawAuth atomic.Value
	sawAuth.Store("")
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth.Store(r.Header.Get("Authorization"))
		_, _ = w.Write(videoBytes)
	}))
	defer foreign.Close()
	foreignURL := strings.Replace(foreign.URL, "127.0.0.1", "localhost", 1) + "/out.mp4"
	result := customengine.Result{Type: customengine.ResultURL, Path: "$.url"}

	e := newTestEngine(t, `{"status":"done","url":"`+foreignURL+`"}`)
	c := engineCaller{base: e.srv.URL}
	id := adopt(t, customengine.JobRef{Job: testJob(result)})
	runJob(t, c, id)
	if _, err := (CustomEngine{}).Download(context.Background(), c, id); err == nil || !strings.Contains(err.Error(), "fetch_hosts") {
		t.Fatalf("foreign host without fetch_hosts: err = %v", err)
	}

	id = adopt(t, customengine.JobRef{Job: testJob(result), FetchHosts: []string{"localhost"}})
	res, err := CustomEngine{}.Download(context.Background(), c, id)
	if err != nil {
		t.Fatalf("download from fetch host: %v", err)
	}
	if got := readAll(t, res); !bytes.Equal(got, videoBytes) {
		t.Fatalf("result = %q", got)
	}
	if a := sawAuth.Load().(string); a != "" {
		t.Fatalf("the upstream credential went to a foreign host: %q", a)
	}

	// A fetch host redirecting to another host (here the upstream itself,
	// 127.0.0.1) is not followed.
	e2 := newTestEngine(t, `{"status":"done","url":"LOCALBASE/redirect-out"}`)
	e2.pollDone = strings.ReplaceAll(e2.pollDone, "LOCALBASE", strings.Replace(e2.srv.URL, "127.0.0.1", "localhost", 1))
	e2.polls.Store(1)
	c2 := engineCaller{base: e2.srv.URL}
	id = adopt(t, customengine.JobRef{Job: testJob(result), FetchHosts: []string{"localhost"}})
	if _, err := (CustomEngine{}).Download(context.Background(), c2, id); err == nil || !strings.Contains(err.Error(), "another host") {
		t.Fatalf("cross-host redirect: err = %v", err)
	}
}

func TestCustomEngineBase64InPollAnswer(t *testing.T) {
	e := newTestEngine(t, `{"status":"DONE","video":"`+base64.StdEncoding.EncodeToString(videoBytes)+`"}`)
	c := engineCaller{base: e.srv.URL}
	id := adopt(t, customengine.JobRef{Job: testJob(customengine.Result{Type: customengine.ResultBase64, Path: "$.video"})})
	runJob(t, c, id)
	res, err := CustomEngine{}.Download(context.Background(), c, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, res); !bytes.Equal(got, videoBytes) || res.Size != int64(len(videoBytes)) {
		t.Fatalf("result = %q size %d", got, res.Size)
	}
}

func TestCustomEngineFetchCallRaw(t *testing.T) {
	e := newTestEngine(t, `{"status":"done"}`)
	c := engineCaller{base: e.srv.URL}
	job := testJob(customengine.Result{Type: customengine.ResultRaw})
	job.Fetch = &customengine.Call{Method: "GET", Path: "/jobs/{{job_id}}/content"}
	id := adopt(t, customengine.JobRef{Job: job, MaxResponseBytes: 1 << 20})
	runJob(t, c, id)
	res, err := CustomEngine{}.Download(context.Background(), c, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, res); !bytes.Equal(got, videoBytes) || res.ContentType != "video/mp4" {
		t.Fatalf("result = %q %s", got, res.ContentType)
	}

	// Over the template's response cap: refused.
	id = adopt(t, customengine.JobRef{Job: job, MaxResponseBytes: 4})
	res, err = CustomEngine{}.Download(context.Background(), c, id)
	if err == nil {
		_, err = io.ReadAll(res.Body)
		_ = res.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("over the cap: err = %v", err)
	}
}

func TestCustomEngineFailedGoneCancel(t *testing.T) {
	e := newTestEngine(t, `{"status":"failed","error":"out of memory"}`)
	c := engineCaller{base: e.srv.URL}
	id := adopt(t, customengine.JobRef{Job: testJob(customengine.Result{Type: customengine.ResultURL, Path: "$.url"})})
	e.polls.Store(1)
	st, err := CustomEngine{}.Poll(context.Background(), c, id)
	if err != nil || st.State != StateFailed || st.ErrorMessage != "out of memory" {
		t.Fatalf("failed poll = %+v %v", st, err)
	}
	if err := (CustomEngine{}).Cancel(context.Background(), c, id); err != nil || !e.cancelled.Load() {
		t.Fatalf("cancel: %v (called %v)", err, e.cancelled.Load())
	}

	gone, _ := customengine.JobRef{EngineID: "nope", Job: testJob(customengine.Result{Type: customengine.ResultURL, Path: "$.url"})}.Encode()
	if _, err := (CustomEngine{}).Poll(context.Background(), c, gone); !errors.Is(err, ErrGone) {
		t.Fatalf("unknown job: err = %v, want ErrGone", err)
	}
}

func TestCustomEngineSyncAndAdopt(t *testing.T) {
	id, st, err := CustomEngineAdopt(customengine.JobRef{Sync: true, Model: "m"}, []byte(`{"video":"x"}`))
	if err != nil || st.State != StateCompleted {
		t.Fatalf("sync adopt = %q %+v %v", id, st, err)
	}
	a, _ := Get(CustomEngineName)
	if st, err := a.Poll(context.Background(), nil, id); err != nil || st.State != StateCompleted {
		t.Fatalf("sync poll = %+v %v", st, err)
	}
	if _, err := a.Download(context.Background(), nil, id); !errors.Is(err, ErrSyncResult) {
		t.Fatalf("sync download: %v", err)
	}
	if _, _, err := a.Adopt([]byte(`{}`)); err == nil {
		t.Fatal("bare Adopt must refuse: it has no template")
	}
	bound := CustomEngineFor(customengine.JobRef{Job: testJob(customengine.Result{Type: customengine.ResultURL, Path: "$.url"})})
	if bound.Name() != CustomEngineName {
		t.Fatalf("bound name = %s", bound.Name())
	}
	if id, _, err := bound.Adopt([]byte(`{"job_id":"j9"}`)); err != nil || !strings.Contains(id, `"j9"`) {
		t.Fatalf("bound adopt = %q %v", id, err)
	}
	if _, _, err := bound.Adopt([]byte(`{"other":1}`)); err == nil {
		t.Fatal("an answer without a job id must fail adoption")
	}
}

// A result without a Content-Length is cut off at the cap while streaming.
func TestCustomEngineCapReader(t *testing.T) {
	r := &capReader{rc: io.NopCloser(bytes.NewReader(videoBytes)), left: 4, limit: 4}
	if _, err := io.ReadAll(r); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("over the cap: err = %v", err)
	}
	r = &capReader{rc: io.NopCloser(bytes.NewReader(videoBytes)), left: int64(len(videoBytes)), limit: int64(len(videoBytes))}
	if b, err := io.ReadAll(r); err != nil || !bytes.Equal(b, videoBytes) {
		t.Fatalf("at the cap: %q %v", b, err)
	}
}

// TestCustomEngineUsageSecondsFromFinalPoll: the template's usage.seconds
// path, carried in the job reference, is read from the finished job's poll
// answer (not while it runs).
func TestCustomEngineUsageSecondsFromFinalPoll(t *testing.T) {
	e := newTestEngine(t, `{"status":"done","meta":{"duration":4.5}}`)
	c := engineCaller{base: e.srv.URL}
	sec := &customengine.Section{Usage: map[string]string{"seconds": "$.meta.duration"},
		Response: customengine.Response{Mode: "job", Job: testJob(customengine.Result{Type: customengine.ResultURL, Path: "$.url"})}}
	ref := customengine.NewJobRef(&customengine.Template{}, sec, "", "m", 1)
	if ref.UsageSeconds != "$.meta.duration" {
		t.Fatalf("ref = %+v", ref)
	}
	ref.Sync = false
	id := adopt(t, ref)
	a := CustomEngine{}
	st, err := a.Poll(context.Background(), c, id)
	if err != nil || st.State != StateInProgress || st.Seconds != 0 {
		t.Fatalf("running poll = %+v %v", st, err)
	}
	st, err = a.Poll(context.Background(), c, id)
	if err != nil || st.State != StateCompleted || st.Seconds != 4.5 {
		t.Fatalf("finished poll = %+v %v, want 4.5 s", st, err)
	}
}
