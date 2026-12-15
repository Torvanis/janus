package mediajob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// OpenAIVideosName is the adapter for engines that speak the OpenAI videos
// API (POST /v1/videos, GET /v1/videos/{id}, GET /v1/videos/{id}/content,
// DELETE /v1/videos/{id}): vLLM-Omni, SGLang Diffusion, LocalAI and other
// self-hosted OpenAI-compatible servers.
const OpenAIVideosName = "openai_videos"

func init() { Register(OpenAIVideos{}) }

// OpenAIVideos speaks the OpenAI videos API.
type OpenAIVideos struct{}

// Name implements Adapter.
func (OpenAIVideos) Name() string { return OpenAIVideosName }

// videoObject is the part of an OpenAI video object Janus reads.
type videoObject struct {
	ID       string          `json:"id"`
	Status   string          `json:"status"`
	Progress json.RawMessage `json:"progress"`
	Seconds  json.RawMessage `json:"seconds"`
	// vLLM-Omni reports what it really made: duration_s, or num_frames
	// and fps. Its "seconds" can stay at the requested or default length
	// (4 for a 1.06 s clip), so the real figures win when present.
	DurationS json.RawMessage `json:"duration_s"`
	NumFrames json.RawMessage `json:"num_frames"`
	FPS       json.RawMessage `json:"fps"`
	Error     *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func parseVideoObject(body []byte) (videoObject, Status, error) {
	var v videoObject
	if err := json.Unmarshal(body, &v); err != nil {
		return v, Status{}, fmt.Errorf("the engine's video object is not JSON: %w", err)
	}
	st := Status{State: normalizeState(v.Status), Object: body}
	st.Progress = int(clampNumber(v.Progress, 0, 100))
	st.Seconds = videoSeconds(v)
	if v.Error != nil {
		st.ErrorCode, st.ErrorMessage = v.Error.Code, v.Error.Message
	}
	if st.State == StateFailed && st.ErrorMessage == "" {
		st.ErrorMessage = "The engine reported the job as failed without a reason."
	}
	if st.State == StateCompleted {
		st.Progress = 100
	}
	return v, st, nil
}

// videoSeconds is the video's length: duration_s, else num_frames / fps,
// else the OpenAI "seconds" field.
func videoSeconds(v videoObject) float64 {
	if d := clampNumber(v.DurationS, 0, 24*3600); d > 0 {
		return d
	}
	if n, f := clampNumber(v.NumFrames, 0, 1e7), clampNumber(v.FPS, 0, 1000); n > 0 && f > 0 {
		return math.Min(n/f, 24*3600)
	}
	return clampNumber(v.Seconds, 0, 24*3600)
}

// normalizeState maps engine spellings onto the OpenAI states.
func normalizeState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "queued", "pending", "submitted", "":
		return StateQueued
	case "in_progress", "running", "processing", "started":
		return StateInProgress
	case "completed", "succeeded", "success", "done":
		return StateCompleted
	case "cancelled", "canceled":
		return StateCancelled
	default:
		return StateFailed
	}
}

// clampNumber reads a number sent as a JSON number or numeric string.
func clampNumber(raw json.RawMessage, lo, hi float64) float64 {
	if len(raw) == 0 {
		return 0
	}
	var f float64
	if json.Unmarshal(raw, &f) != nil {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return 0
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return 0
		}
		f = v
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return math.Max(lo, math.Min(hi, f))
}

// Adopt implements Adapter.
func (OpenAIVideos) Adopt(body []byte) (string, Status, error) {
	v, st, err := parseVideoObject(body)
	if err != nil {
		return "", Status{}, err
	}
	if v.ID == "" || len(v.ID) > 512 {
		return "", Status{}, errors.New("the engine's answer names no video id")
	}
	return v.ID, st, nil
}

func videoPath(id string, tail string) string {
	return "/v1/videos/" + url.PathEscape(id) + tail
}

// Poll implements Adapter.
func (OpenAIVideos) Poll(ctx context.Context, c Caller, id string) (Status, error) {
	resp, err := c.Do(ctx, http.MethodGet, videoPath(id, ""))
	if err != nil {
		return Status{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound {
		return Status{}, ErrGone
	}
	if resp.StatusCode != http.StatusOK {
		return Status{}, fmt.Errorf("the engine answered HTTP %d", resp.StatusCode)
	}
	_, st, err := parseVideoObject(body)
	return st, err
}

// Download implements Adapter.
func (OpenAIVideos) Download(ctx context.Context, c Caller, id string) (*Result, error) {
	resp, err := c.Do(ctx, http.MethodGet, videoPath(id, "/content"))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, ErrGone
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("the engine answered HTTP %d for the video content", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "video/mp4"
	}
	return &Result{Body: resp.Body, ContentType: ct, Size: resp.ContentLength}, nil
}

// Cancel implements Adapter. The OpenAI API has no cancel; deleting the
// video is the closest the engines offer.
func (a OpenAIVideos) Cancel(ctx context.Context, c Caller, id string) error {
	return a.Cleanup(ctx, c, id)
}

// Cleanup implements Adapter.
func (OpenAIVideos) Cleanup(ctx context.Context, c Caller, id string) error {
	resp, err := c.Do(ctx, http.MethodDelete, videoPath(id, ""))
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("the engine answered HTTP %d to the delete", resp.StatusCode)
	}
	return nil
}
