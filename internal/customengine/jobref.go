package customengine

import (
	"encoding/json"
	"fmt"
	"strings"
)

// JobRef is what Janus stores as a custom engine media job's id: the
// engine's job id plus everything needed to poll, fetch and cancel it, so a
// job keeps working on the template version it started with even if the
// template is edited or deleted.
type JobRef struct {
	// EngineID is the engine's job id; "sync" results carry none.
	EngineID string `json:"e,omitempty"`
	// Sync marks a job whose result came in the create answer.
	Sync bool `json:"s,omitempty"`
	// Model is the {{model}} value the job was created with.
	Model            string   `json:"m,omitempty"`
	Job              *Job     `json:"j,omitempty"`
	MaxResponseBytes int64    `json:"r,omitempty"`
	FetchHosts       []string `json:"h,omitempty"`
	Version          int      `json:"v,omitempty"`
	// UsageSeconds is the section's usage.seconds JSONPath, read from the
	// job's final poll answer (the finished video's length to bill).
	UsageSeconds string `json:"u,omitempty"`
}

// Encode writes the reference as compact JSON, refusing ones over
// MaxJobRefBytes.
func (r JobRef) Encode() (string, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	if len(b) > MaxJobRefBytes {
		return "", fmt.Errorf("the job reference is %d bytes; at most %d fit", len(b), MaxJobRefBytes)
	}
	return string(b), nil
}

// DecodeJobRef reads a reference written by Encode.
func DecodeJobRef(s string) (*JobRef, error) {
	if !strings.HasPrefix(s, "{") {
		return nil, fmt.Errorf("not a custom engine job reference")
	}
	var r JobRef
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		return nil, fmt.Errorf("not a custom engine job reference: %v", err)
	}
	if !r.Sync && (r.EngineID == "" || r.Job == nil) {
		return nil, fmt.Errorf("the custom engine job reference has no engine job")
	}
	return &r, nil
}

// NewJobRef builds the reference for a job created from a section.
func NewJobRef(t *Template, s *Section, engineID, model string, version int) JobRef {
	return JobRef{
		EngineID: engineID, Sync: engineID == "", Model: model, Job: s.Response.Job,
		MaxResponseBytes: s.Limits.ResponseCap(), FetchHosts: t.FetchHosts, Version: version,
		UsageSeconds: s.Usage["seconds"],
	}
}
