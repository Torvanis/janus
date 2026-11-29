package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// comfyWorkflowMigration adds ComfyUI workflow templates: administrator-made
// workflows, each served as one model of its ComfyUI upstream. The workflow
// is ComfyUI's API-format JSON; config holds the parameter mapping, output
// nodes, defaults and limits (comfyui.Config as JSON). Callers never send
// workflows of their own.
var comfyWorkflowMigration = migration{name: "0093_comfyui_workflow", stmt: []string{
	`CREATE TABLE IF NOT EXISTS comfyui_workflow (
		id TEXT PRIMARY KEY,
		upstream_id TEXT NOT NULL,
		name TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		modality TEXT NOT NULL,
		workflow TEXT NOT NULL,
		config TEXT NOT NULL DEFAULT '{}',
		allow_unsafe_nodes INTEGER NOT NULL DEFAULT 0,
		warnings TEXT NOT NULL DEFAULT '',
		example INTEGER NOT NULL DEFAULT 0,
		created_by TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_comfyui_workflow_name ON comfyui_workflow(upstream_id, name)`,
}, down: []string{
	`DROP INDEX IF EXISTS idx_comfyui_workflow_name`,
	`DROP TABLE IF EXISTS comfyui_workflow`,
}}

// ComfyWorkflow is one ComfyUI workflow template.
type ComfyWorkflow struct {
	ID         string `json:"id"`
	UpstreamID string `json:"upstream_id"`
	// Name is the model name callers use.
	Name        string `json:"name"`
	Description string `json:"description"`
	// Modality is image, video or audio.
	Modality string `json:"modality"`
	// Workflow is the API-format graph (JSON text).
	Workflow string `json:"workflow"`
	// Config is the mapping, outputs, defaults and limits (JSON text).
	Config string `json:"config"`
	// AllowUnsafeNodes saved the template although it uses deny-listed
	// node classes (file access, code execution).
	AllowUnsafeNodes bool `json:"allow_unsafe_nodes"`
	// Warnings are the checks' warnings at save time (JSON array).
	Warnings string `json:"warnings"`
	// Example marks a template added from a built-in starter.
	Example   bool      `json:"example"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ComfyWorkflow name rules: the name is a model name.
const maxComfyWorkflowBytes = 2 << 20

const comfyWorkflowColumns = `id, upstream_id, name, description, modality, workflow, config, allow_unsafe_nodes, warnings, example, created_by, created_at, updated_at`

func scanComfyWorkflow(scan func(...any) error) (*ComfyWorkflow, error) {
	var w ComfyWorkflow
	var unsafe, example int
	var created, updated string
	if err := scan(&w.ID, &w.UpstreamID, &w.Name, &w.Description, &w.Modality, &w.Workflow, &w.Config, &unsafe, &w.Warnings, &example,
		&w.CreatedBy, &created, &updated); err != nil {
		return nil, err
	}
	w.AllowUnsafeNodes, w.Example = unsafe == 1, example == 1
	w.CreatedAt, w.UpdatedAt = ParseTime(created), ParseTime(updated)
	return &w, nil
}

func validateComfyWorkflow(w *ComfyWorkflow) error {
	w.Name = strings.TrimSpace(w.Name)
	switch {
	case w.Name == "":
		return &ValidationError{Field: "name", Message: "A name is required; it is the model name callers use"}
	case len(w.Name) > 120:
		return &ValidationError{Field: "name", Message: "The name is longer than 120 characters"}
	case strings.ContainsAny(w.Name, " \t\r\n/?#"):
		return &ValidationError{Field: "name", Message: "The name is a model name: no spaces, slashes, ? or #"}
	case w.UpstreamID == "":
		return &ValidationError{Field: "upstream_id", Message: "The upstream is required"}
	case len(w.Workflow) > maxComfyWorkflowBytes:
		return &ValidationError{Field: "workflow", Message: "The workflow is larger than 2 MB"}
	case len(w.Description) > 2000:
		return &ValidationError{Field: "description", Message: "The description is longer than 2000 characters"}
	}
	return nil
}

// CreateComfyWorkflow saves a new template. A name already used on the same
// upstream is a ValidationError.
func (s *Store) CreateComfyWorkflow(ctx context.Context, w *ComfyWorkflow) error {
	if err := validateComfyWorkflow(w); err != nil {
		return err
	}
	if _, err := s.ComfyWorkflowByName(ctx, w.UpstreamID, w.Name); err == nil {
		return &ValidationError{Field: "name", Message: "Another workflow on this upstream is already named " + w.Name}
	}
	if w.ID == "" {
		w.ID = NewID()
	}
	now := nowUTC()
	w.CreatedAt, w.UpdatedAt = now, now
	err := s.exec(ctx, `INSERT INTO comfyui_workflow (`+comfyWorkflowColumns+`) VALUES (`+placeholders(13)+`)`,
		w.ID, w.UpstreamID, w.Name, w.Description, w.Modality, w.Workflow, w.Config, boolInt(w.AllowUnsafeNodes), w.Warnings,
		boolInt(w.Example), w.CreatedBy, FormatTime(w.CreatedAt), FormatTime(w.UpdatedAt))
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return &ValidationError{Field: "name", Message: "Another workflow on this upstream is already named " + w.Name}
		}
		return fmt.Errorf("insert comfyui workflow: %w", err)
	}
	return nil
}

// UpdateComfyWorkflow replaces a template's fields (not its upstream).
func (s *Store) UpdateComfyWorkflow(ctx context.Context, w *ComfyWorkflow) error {
	if err := validateComfyWorkflow(w); err != nil {
		return err
	}
	if other, err := s.ComfyWorkflowByName(ctx, w.UpstreamID, w.Name); err == nil && other.ID != w.ID {
		return &ValidationError{Field: "name", Message: "Another workflow on this upstream is already named " + w.Name}
	}
	w.UpdatedAt = nowUTC()
	n, err := s.execCount(ctx, `UPDATE comfyui_workflow SET name = ?, description = ?, modality = ?, workflow = ?, config = ?,
		allow_unsafe_nodes = ?, warnings = ?, example = ?, updated_at = ? WHERE id = ? AND upstream_id = ?`,
		w.Name, w.Description, w.Modality, w.Workflow, w.Config, boolInt(w.AllowUnsafeNodes), w.Warnings, boolInt(w.Example),
		FormatTime(w.UpdatedAt), w.ID, w.UpstreamID)
	if err != nil {
		return fmt.Errorf("update comfyui workflow: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteComfyWorkflow removes a template.
func (s *Store) DeleteComfyWorkflow(ctx context.Context, upstreamID, id string) error {
	n, err := s.execCount(ctx, `DELETE FROM comfyui_workflow WHERE id = ? AND upstream_id = ?`, id, upstreamID)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ComfyWorkflowByID reads one template.
func (s *Store) ComfyWorkflowByID(ctx context.Context, id string) (*ComfyWorkflow, error) {
	w, err := scanComfyWorkflow(s.queryRow(ctx, `SELECT `+comfyWorkflowColumns+` FROM comfyui_workflow WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return w, err
}

// ComfyWorkflowByName reads the template an upstream serves under a model
// name.
func (s *Store) ComfyWorkflowByName(ctx context.Context, upstreamID, name string) (*ComfyWorkflow, error) {
	w, err := scanComfyWorkflow(s.queryRow(ctx, `SELECT `+comfyWorkflowColumns+` FROM comfyui_workflow WHERE upstream_id = ? AND name = ?`, upstreamID, name).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return w, err
}

// ComfyWorkflowsForUpstream lists an upstream's templates by name.
func (s *Store) ComfyWorkflowsForUpstream(ctx context.Context, upstreamID string) ([]*ComfyWorkflow, error) {
	rows, err := s.query(ctx, `SELECT `+comfyWorkflowColumns+` FROM comfyui_workflow WHERE upstream_id = ? ORDER BY name`, upstreamID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*ComfyWorkflow
	for rows.Next() {
		w, err := scanComfyWorkflow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
