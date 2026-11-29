package mediajob_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/torvanis/janus/internal/comfyui"
	"github.com/torvanis/janus/internal/comfyui/comfyuitest"
	"github.com/torvanis/janus/internal/mediajob"
)

// httpCaller is a mediajob.Caller and BodyCaller on a base URL.
type httpCaller struct{ base string }

func (c httpCaller) Do(ctx context.Context, method, path string) (*http.Response, error) {
	return c.DoBody(ctx, method, path, "", nil)
}

func (c httpCaller) DoBody(ctx context.Context, method, path, ct string, body []byte) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, err
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	return http.DefaultClient.Do(req)
}

var wanGraph = comfyui.Graph{
	"8":  {ClassType: "VAEDecode", Inputs: map[string]any{}},
	"57": {ClassType: "CreateVideo", Inputs: map[string]any{"fps": 24.0, "images": []any{"8", 0.0}}},
	"58": {ClassType: "SaveVideo", Inputs: map[string]any{"filename_prefix": "janus/abc", "format": "auto", "codec": "auto", "video": []any{"57", 0.0}}},
}

func TestComfyUIJobLifecycle(t *testing.T) {
	f := comfyuitest.New()
	defer f.Close()
	ctx := context.Background()
	c := httpCaller{base: f.URL}
	a, ok := mediajob.Get(mediajob.ComfyUIName)
	if !ok {
		t.Fatal("comfyui adapter not registered")
	}
	cl := comfyui.Client{D: comfyui.HTTPDoer{BaseURL: f.URL}}
	f.Set(func(s *comfyuitest.Server) { s.Hold = true })
	if err := cl.Submit(ctx, wanGraph, "p1", "janus"); err != nil {
		t.Fatal(err)
	}
	if err := cl.Submit(ctx, wanGraph, "p2", "janus"); err != nil {
		t.Fatal(err)
	}
	id1 := mediajob.ComfyUIJobID("p1", "video", []string{"58"})
	id2 := mediajob.ComfyUIJobID("p2", "video", []string{"58"})
	got, st, err := a.Adopt([]byte(`{"id":"` + id1 + `","object":"video","status":"queued","seconds":"5"}`))
	if err != nil || got != id1 || st.State != mediajob.StateQueued {
		t.Fatalf("adopt = %q %+v %v", got, st, err)
	}
	if _, _, err := a.Adopt([]byte(`{"id":"vid_x"}`)); err == nil {
		t.Fatal("adopted an id that is not a ComfyUI job")
	}
	if st, err := a.Poll(ctx, c, id1); err != nil || st.State != mediajob.StateInProgress {
		t.Fatalf("p1 = %+v %v", st, err)
	}
	if st, err := a.Poll(ctx, c, id2); err != nil || st.State != mediajob.StateQueued {
		t.Fatalf("p2 = %+v %v", st, err)
	}
	// Cancelling the waiting job removes it from the queue (and does not
	// stop the running one).
	if err := a.Cancel(ctx, c, id2); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Poll(ctx, c, id2); !errors.Is(err, mediajob.ErrGone) {
		t.Fatalf("cancelled waiting job: %v, want ErrGone", err)
	}
	f.Release()
	st, err = a.Poll(ctx, c, id1)
	if err != nil || st.State != mediajob.StateCompleted || st.Progress != 100 {
		t.Fatalf("finished = %+v %v", st, err)
	}
	res, err := a.Download(ctx, c, id1)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.ContentType != "video/mp4" || !bytes.Equal(data, comfyuitest.MP4) {
		t.Fatalf("download: %q %d bytes", res.ContentType, len(data))
	}
	if err := a.Cleanup(ctx, c, id1); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Poll(ctx, c, id1); !errors.Is(err, mediajob.ErrGone) {
		t.Fatalf("after cleanup: %v, want ErrGone", err)
	}

	// A failing workflow and a stopped one.
	f.Set(func(s *comfyuitest.Server) { s.FailWith = "CUDA out of memory" })
	_ = cl.Submit(ctx, wanGraph, "p3", "janus")
	st, _ = a.Poll(ctx, c, mediajob.ComfyUIJobID("p3", "video", []string{"58"}))
	if st.State != mediajob.StateFailed || st.ErrorMessage != "ComfyUI failed in node KSampler: CUDA out of memory" {
		t.Fatalf("failed = %+v", st)
	}
	f.Set(func(s *comfyuitest.Server) { s.FailWith = ""; s.Hold = true })
	_ = cl.Submit(ctx, wanGraph, "p4", "janus")
	id4 := mediajob.ComfyUIJobID("p4", "video", []string{"58"})
	if err := a.Cancel(ctx, c, id4); err != nil {
		t.Fatal(err)
	}
	st, _ = a.Poll(ctx, c, id4)
	if st.State != mediajob.StateCancelled {
		t.Fatalf("stopped = %+v", st)
	}
	// Output node that made nothing of the kind.
	f.Release()
	_ = cl.Submit(ctx, wanGraph, "p5", "janus")
	st, _ = a.Poll(ctx, c, mediajob.ComfyUIJobID("p5", "video", []string{"8"}))
	if st.State != mediajob.StateFailed || st.ErrorCode != "no_output" {
		t.Fatalf("no output = %+v", st)
	}
	f.Snapshot(func(s *comfyuitest.Server) {
		if len(s.Stopped) != 1 || s.Stopped[0] != "p4" {
			t.Errorf("interrupted = %v, want only p4", s.Stopped)
		}
	})
}
