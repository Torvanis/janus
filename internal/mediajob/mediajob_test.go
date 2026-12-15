package mediajob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
)

type fakeCaller struct {
	status int
	body   string
	calls  []string
}

func (f *fakeCaller) Do(_ context.Context, method, path string) (*http.Response, error) {
	f.calls = append(f.calls, method+" "+path)
	return &http.Response{StatusCode: f.status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewReader([]byte(f.body))), ContentLength: int64(len(f.body))}, nil
}

func TestOpenAIVideosActualLength(t *testing.T) {
	// The vLLM-Omni completed object seen on the Wan 2.2 host: "seconds"
	// stayed "4" although the clip is 17 frames at 16 fps (1.0625 s).
	a := OpenAIVideos{}
	for body, want := range map[string]float64{
		`{"id":"v","status":"completed","seconds":"4","duration_s":1.0625,"num_frames":17,"fps":16.0}`: 1.0625,
		`{"id":"v","status":"completed","seconds":"4","num_frames":17,"fps":16}`:                       1.0625,
		`{"id":"v","status":"completed","seconds":"4","num_frames":17,"fps":0}`:                        4,
		`{"id":"v","status":"completed","seconds":"4","duration_s":null}`:                              4,
		`{"id":"v","status":"queued","seconds":"8"}`:                                                   8,
	} {
		c := &fakeCaller{status: 200, body: body}
		st, err := a.Poll(context.Background(), c, "v")
		if err != nil || st.Seconds != want {
			t.Errorf("%s: seconds = %v (%v), want %v", body, st.Seconds, err, want)
		}
	}
}

func TestOpenAIVideosAdoptAndPoll(t *testing.T) {
	a := OpenAIVideos{}
	id, st, err := a.Adopt([]byte(`{"id":"video_1","status":"queued","seconds":"8"}`))
	if err != nil || id != "video_1" || st.State != StateQueued || st.Seconds != 8 {
		t.Fatalf("adopt = %q %+v %v", id, st, err)
	}
	if _, _, err := a.Adopt([]byte(`{"status":"queued"}`)); err == nil {
		t.Fatal("an answer without an id was adopted")
	}
	for in, want := range map[string]string{"running": StateInProgress, "succeeded": StateCompleted, "canceled": StateCancelled, "exploded": StateFailed, "": StateQueued} {
		if got := normalizeState(in); got != want {
			t.Errorf("normalizeState(%q) = %q, want %q", in, got, want)
		}
	}
	c := &fakeCaller{status: 200, body: `{"id":"video_1","status":"failed","error":{"code":"oom","message":"out of memory"}}`}
	st, err = a.Poll(context.Background(), c, "video_1")
	if err != nil || st.State != StateFailed || st.ErrorCode != "oom" || c.calls[0] != "GET /v1/videos/video_1" {
		t.Fatalf("poll = %+v %v %v", st, err, c.calls)
	}
	c = &fakeCaller{status: 404, body: `{}`}
	if _, err := a.Poll(context.Background(), c, "video_1"); !errors.Is(err, ErrGone) {
		t.Fatalf("404 poll err = %v, want ErrGone", err)
	}
	c = &fakeCaller{status: 200, body: "data"}
	res, err := a.Download(context.Background(), c, "a/b")
	if err != nil || c.calls[0] != "GET /v1/videos/a%2Fb/content" {
		t.Fatalf("download = %v %v (an id must not add path segments)", err, c.calls)
	}
	_ = res.Body.Close()
	c = &fakeCaller{status: 204}
	if err := a.Cleanup(context.Background(), c, "video_1"); err != nil || c.calls[0] != "DELETE /v1/videos/video_1" {
		t.Fatalf("cleanup = %v %v", err, c.calls)
	}
	if _, ok := Get(OpenAIVideosName); !ok {
		t.Fatal("the OpenAI videos adapter is not registered")
	}
}
