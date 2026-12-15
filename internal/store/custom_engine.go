package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// customEngineModelMigration adds custom engine models: administrator-made
// templates (customengine.Template as JSON) that translate the standard
// OpenAI API into an engine's own HTTP API. Each row is one model of its
// custom_engine upstream; version is bumped on every template change so a
// running job can tell which version it started with.
var customEngineModelMigration = migration{name: "0106_custom_engine_model", stmt: []string{
	`CREATE TABLE IF NOT EXISTS custom_engine_model (
		id TEXT PRIMARY KEY,
		upstream_id TEXT NOT NULL,
		name TEXT NOT NULL,
		display_name TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		template TEXT NOT NULL,
		version INTEGER NOT NULL DEFAULT 1,
		warnings TEXT NOT NULL DEFAULT '',
		created_by TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_custom_engine_model_name ON custom_engine_model(upstream_id, name)`,
}, down: []string{
	`DROP INDEX IF EXISTS idx_custom_engine_model_name`,
	`DROP TABLE IF EXISTS custom_engine_model`,
}}

// CustomEngineModel is one custom engine template served as a model.
type CustomEngineModel struct {
	ID         string `json:"id"`
	UpstreamID string `json:"upstream_id"`
	// Name is the model name callers use.
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
	// Template is the customengine.Template JSON.
	Template string `json:"template"`
	// Version starts at 1 and grows on every template change.
	Version int `json:"version"`
	// Warnings are the checks' warnings at save time (JSON array).
	Warnings  string    `json:"warnings"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// maxCustomEngineTemplateBytes matches customengine.MaxTemplateBytes.
const maxCustomEngineTemplateBytes = 256 << 10

const customEngineModelColumns = `id, upstream_id, name, display_name, description, template, version, warnings, created_by, created_at, updated_at`

func scanCustomEngineModel(scan func(...any) error) (*CustomEngineModel, error) {
	var m CustomEngineModel
	var created, updated string
	if err := scan(&m.ID, &m.UpstreamID, &m.Name, &m.DisplayName, &m.Description, &m.Template, &m.Version, &m.Warnings,
		&m.CreatedBy, &created, &updated); err != nil {
		return nil, err
	}
	m.CreatedAt, m.UpdatedAt = ParseTime(created), ParseTime(updated)
	return &m, nil
}

func validateCustomEngineModel(m *CustomEngineModel) error {
	m.Name = strings.TrimSpace(m.Name)
	m.DisplayName = strings.TrimSpace(m.DisplayName)
	switch {
	case m.Name == "":
		return &ValidationError{Field: "name", Message: "A name is required; it is the model name callers use"}
	case len(m.Name) > 120:
		return &ValidationError{Field: "name", Message: "The name is longer than 120 characters"}
	case strings.ContainsAny(m.Name, " \t\r\n/?#"):
		return &ValidationError{Field: "name", Message: "The name is a model name: no spaces, slashes, ? or #"}
	case m.UpstreamID == "":
		return &ValidationError{Field: "upstream_id", Message: "The upstream is required"}
	case strings.TrimSpace(m.Template) == "":
		return &ValidationError{Field: "template", Message: "The template is required"}
	case len(m.Template) > maxCustomEngineTemplateBytes:
		return &ValidationError{Field: "template", Message: "The template is larger than 256 KB"}
	case len(m.DisplayName) > 200:
		return &ValidationError{Field: "display_name", Message: "The display name is longer than 200 characters"}
	case len(m.Description) > 2000:
		return &ValidationError{Field: "description", Message: "The description is longer than 2000 characters"}
	}
	return nil
}

func customEngineNameTaken(name string) error {
	return &ValidationError{Field: "name", Message: "Another model on this upstream is already named " + name}
}

// CreateCustomEngineModel saves a new custom engine model at version 1. A
// name already used on the same upstream is a ValidationError.
func (s *Store) CreateCustomEngineModel(ctx context.Context, m *CustomEngineModel) error {
	if err := validateCustomEngineModel(m); err != nil {
		return err
	}
	if _, err := s.GetCustomEngineModelByName(ctx, m.UpstreamID, m.Name); err == nil {
		return customEngineNameTaken(m.Name)
	}
	if m.ID == "" {
		m.ID = NewID()
	}
	now := nowUTC()
	m.CreatedAt, m.UpdatedAt, m.Version = now, now, 1
	err := s.exec(ctx, `INSERT INTO custom_engine_model (`+customEngineModelColumns+`) VALUES (`+placeholders(11)+`)`,
		m.ID, m.UpstreamID, m.Name, m.DisplayName, m.Description, m.Template, m.Version, m.Warnings, m.CreatedBy,
		FormatTime(m.CreatedAt), FormatTime(m.UpdatedAt))
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return customEngineNameTaken(m.Name)
		}
		return fmt.Errorf("insert custom engine model: %w", err)
	}
	return nil
}

// UpdateCustomEngineModel replaces a model's fields (not its upstream). The
// version grows by one when the template text changes; m.Version and
// m.UpdatedAt are set to the stored values.
func (s *Store) UpdateCustomEngineModel(ctx context.Context, m *CustomEngineModel) error {
	if err := validateCustomEngineModel(m); err != nil {
		return err
	}
	cur, err := s.GetCustomEngineModel(ctx, m.ID)
	if err != nil {
		return err
	}
	if cur.UpstreamID != m.UpstreamID {
		return ErrNotFound
	}
	if other, err := s.GetCustomEngineModelByName(ctx, m.UpstreamID, m.Name); err == nil && other.ID != m.ID {
		return customEngineNameTaken(m.Name)
	}
	m.UpdatedAt = nowUTC()
	n, err := s.execCount(ctx, `UPDATE custom_engine_model SET name = ?, display_name = ?, description = ?, template = ?,
		version = version + CASE WHEN template = ? THEN 0 ELSE 1 END, warnings = ?, updated_at = ? WHERE id = ? AND upstream_id = ?`,
		m.Name, m.DisplayName, m.Description, m.Template, m.Template, m.Warnings, FormatTime(m.UpdatedAt), m.ID, m.UpstreamID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return customEngineNameTaken(m.Name)
		}
		return fmt.Errorf("update custom engine model: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	stored, err := s.GetCustomEngineModel(ctx, m.ID)
	if err != nil {
		return err
	}
	m.Version, m.CreatedAt, m.CreatedBy = stored.Version, stored.CreatedAt, stored.CreatedBy
	return nil
}

// DeleteCustomEngineModel removes a model.
func (s *Store) DeleteCustomEngineModel(ctx context.Context, upstreamID, id string) error {
	n, err := s.execCount(ctx, `DELETE FROM custom_engine_model WHERE id = ? AND upstream_id = ?`, id, upstreamID)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetCustomEngineModel reads one model.
func (s *Store) GetCustomEngineModel(ctx context.Context, id string) (*CustomEngineModel, error) {
	m, err := scanCustomEngineModel(s.queryRow(ctx, `SELECT `+customEngineModelColumns+` FROM custom_engine_model WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return m, err
}

// GetCustomEngineModelByName reads the model an upstream serves under a
// model name.
func (s *Store) GetCustomEngineModelByName(ctx context.Context, upstreamID, name string) (*CustomEngineModel, error) {
	m, err := scanCustomEngineModel(s.queryRow(ctx, `SELECT `+customEngineModelColumns+` FROM custom_engine_model WHERE upstream_id = ? AND name = ?`,
		upstreamID, name).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return m, err
}

// ListCustomEngineModels lists an upstream's models by name.
func (s *Store) ListCustomEngineModels(ctx context.Context, upstreamID string) ([]*CustomEngineModel, error) {
	rows, err := s.query(ctx, `SELECT `+customEngineModelColumns+` FROM custom_engine_model WHERE upstream_id = ? ORDER BY name`, upstreamID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*CustomEngineModel
	for rows.Next() {
		m, err := scanCustomEngineModel(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
