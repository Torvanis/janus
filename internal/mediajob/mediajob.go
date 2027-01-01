// Package mediajob is the engine side of Janus media jobs: work such as a
// video that an engine finishes long after the call that started it.
//
// Janus keeps its own durable job record (store.MediaJob) and follows the
// engine's job up in the background (internal/httpapi/media_jobs.go). An
// Adapter is the one engine-specific piece: it reads the engine's answer to
// the create call, asks how the job is going, downloads the result and
// removes the engine's copy. A new engine (ComfyUI next) is a new Adapter
// registered here, not a pipeline change.
//
// The package must stay free of internal/store and internal/httpapi so
// adapters can be tested on their own.
package mediajob

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
)

// States an adapter reports. They match the OpenAI video object's status.
const (
	StateQueued     = "queued"
	StateInProgress = "in_progress"
	StateCompleted  = "completed"
	StateFailed     = "failed"
	StateCancelled  = "cancelled"
)

// ErrGone reports that the engine no longer knows the job (it restarted,
// or its history was cleared). Janus fails the job with a clear message.
var ErrGone = errors.New("the engine no longer has this job; it may have restarted")

// ErrTooLarge reports a finished result over the size limit its template
// sets. Asking again gives the same answer.
var ErrTooLarge = errors.New("over the template's limit")

// Caller makes Janus's own authenticated calls to the upstream that holds a
// job (the upstream's credential and header policy are applied by the
// caller). path is relative to the upstream root, e.g. /v1/videos/{id}.
type Caller interface {
	Do(ctx context.Context, method, path string) (*http.Response, error)
}

// Status is how a job is going.
type Status struct {
	State    string
	Progress int
	// ErrorCode and ErrorMessage explain a failed job.
	ErrorCode    string
	ErrorMessage string
	// Seconds is the finished length when the engine says it (0 = unknown).
	Seconds float64
	// Object is the engine's job object, kept so Janus can answer polls in
	// the same shape (the id is replaced by Janus's own).
	Object []byte
}

// Result is a finished job's file, streamed from the engine.
type Result struct {
	Body        io.ReadCloser
	ContentType string
	// Size is the length the engine announced, or -1.
	Size int64
}

// Adapter speaks one engine's job API.
type Adapter interface {
	// Name is stored on each job so a restart picks the same adapter.
	Name() string
	// Adopt reads the engine's answer to the create call: its job id and
	// the first status.
	Adopt(body []byte) (upstreamJobID string, st Status, err error)
	// Poll asks how the job is going. ErrGone when the engine forgot it.
	Poll(ctx context.Context, c Caller, upstreamJobID string) (Status, error)
	// Download streams the finished result.
	Download(ctx context.Context, c Caller, upstreamJobID string) (*Result, error)
	// Cancel asks the engine to stop the job (best effort).
	Cancel(ctx context.Context, c Caller, upstreamJobID string) error
	// Cleanup removes the engine's copy once Janus has stored the result
	// (best effort; ComfyUI serves any output file to anyone who can
	// reach it, so its adapter must remove it).
	Cleanup(ctx context.Context, c Caller, upstreamJobID string) error
}

var (
	mu       sync.RWMutex
	adapters = map[string]Adapter{}
)

// Register adds an adapter. A second registration under the same name
// replaces the first (tests swap in fakes this way).
func Register(a Adapter) {
	mu.Lock()
	defer mu.Unlock()
	adapters[a.Name()] = a
}

// Get returns the adapter registered under name.
func Get(name string) (Adapter, bool) {
	mu.RLock()
	defer mu.RUnlock()
	a, ok := adapters[name]
	return a, ok
}
