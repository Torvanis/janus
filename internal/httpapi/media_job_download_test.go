package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/mediajob"
	"github.com/torvanis/janus/internal/store"
)

// A finished video whose file cannot be fetched must end some day.
func TestFinishedVideoThatCannotBeDownloadedEnds(t *testing.T) {
	h, engine := videoHarness(t)
	ctx := context.Background()
	downloads := 0
	repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/content") {
			downloads++
			http.Error(w, "disk error", 500)
			return
		}
		engine.handler(w, r)
	})
	h.server.InvalidateConfigCache()
	rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "a cat", "seconds": 4})
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	engine.set("completed")
	jobs, err := h.store.MediaJobsForOwner(ctx, store.ObjectOwnerUser, h.user.ID, store.MediaKindVideo, nil, 10)
	if err != nil || len(jobs) != 1 {
		t.Fatal(err, len(jobs))
	}
	job := jobs[0]
	h.server.followMediaJob(ctx, job)
	if fresh, _ := h.store.MediaJobByID(ctx, job.ID); store.MediaJobTerminal(fresh.Status) {
		t.Fatalf("a new job gave up after one failed download: %q", fresh.Status)
	}
	job.CreatedAt = time.Now().Add(-30 * 24 * time.Hour) // a month old; the limit is one day
	h.server.followMediaJob(ctx, job)
	fresh, _ := h.store.MediaJobByID(ctx, job.ID)
	if fresh.Status != store.MediaJobFailed || fresh.ErrorCode != "download_failed" || fresh.ErrorMessage == "" {
		t.Errorf("a month-old job is %q (%s: %s) after %d download attempts", fresh.Status, fresh.ErrorCode, fresh.ErrorMessage, downloads)
	}
}

// A result over the template's limit is over it every time: end at once.
func TestVideoOverTheTemplateLimitEndsAtOnce(t *testing.T) {
	h, _ := videoHarness(t)
	ctx := context.Background()
	if rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "a cat", "seconds": 4}); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	jobs, err := h.store.MediaJobsForOwner(ctx, store.ObjectOwnerUser, h.user.ID, store.MediaKindVideo, nil, 10)
	if err != nil || len(jobs) != 1 {
		t.Fatal(err, len(jobs))
	}
	if h.server.mediaDownloadFailed(ctx, jobs[0], errors.New("connection reset")) {
		t.Fatal("a passing fault ended a new job")
	}
	h.server.mediaDownloadFailed(ctx, jobs[0], fmt.Errorf("the engine's result is %w of 10 bytes", mediajob.ErrTooLarge))
	fresh, _ := h.store.MediaJobByID(ctx, jobs[0].ID)
	if fresh.Status != store.MediaJobFailed || fresh.ErrorCode != "result_too_large" {
		t.Errorf("the job is %q (%s)", fresh.Status, fresh.ErrorCode)
	}
}
