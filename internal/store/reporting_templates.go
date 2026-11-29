package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/reporting"
)

// Organization report templates (item 16): an administrator publishes a
// copy of a saved report's definition with a name, a short question and a
// gallery category. Everyone in the organization sees published templates
// next to the built-in ones; using one never widens access (the HTTP layer
// re-checks scope, team and filters for the person using it).
//
// A template is its own copy: editing or deleting the saved report it came
// from does not change it. Every publish and update writes a numbered
// version (report_org_template_version). Unpublishing hides the template
// and frees its name; its versions stay for the record.

var reportOrgTemplateMigration = migration{name: "0105_report_org_templates", stmt: []string{
	`CREATE TABLE IF NOT EXISTS report_org_template (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		name_key TEXT NOT NULL,
		question TEXT NOT NULL DEFAULT '',
		category TEXT NOT NULL,
		definition_json TEXT NOT NULL,
		version INTEGER NOT NULL,
		source_report_id TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL,
		created_by TEXT NOT NULL DEFAULT '',
		updated_by TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		unpublished_at TEXT NOT NULL DEFAULT ''
	)`,
	// A name is unique among published templates only, so an unpublished
	// template does not hold its name.
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_report_org_template_live_name ON report_org_template(name_key) WHERE status='published'`,
	`CREATE TABLE IF NOT EXISTS report_org_template_version (
		template_id TEXT NOT NULL,
		version INTEGER NOT NULL,
		name TEXT NOT NULL,
		question TEXT NOT NULL DEFAULT '',
		category TEXT NOT NULL,
		definition_json TEXT NOT NULL,
		source_report_id TEXT NOT NULL DEFAULT '',
		author_user_id TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		PRIMARY KEY (template_id, version)
	)`,
}, down: []string{
	`DROP TABLE IF EXISTS report_org_template_version`,
	`DROP INDEX IF EXISTS idx_report_org_template_live_name`,
	`DROP TABLE IF EXISTS report_org_template`,
}}

// Organization template categories, in gallery order.
const (
	ReportTemplateCategorySpending     = "spending"
	ReportTemplateCategoryUsage        = "usage"
	ReportTemplateCategoryReliability  = "reliability"
	ReportTemplateCategorySecurity     = "security"
	ReportTemplateCategoryDataQuality  = "data_quality"
	ReportTemplateCategoryOrganization = "organization"
)

// ReportTemplateCategories lists every accepted category id.
var ReportTemplateCategories = []string{
	ReportTemplateCategorySpending, ReportTemplateCategoryUsage, ReportTemplateCategoryReliability,
	ReportTemplateCategorySecurity, ReportTemplateCategoryDataQuality, ReportTemplateCategoryOrganization,
}

// Organization template text limits (characters).
const (
	ReportTemplateNameMax     = 120
	ReportTemplateQuestionMax = 300
)

// ErrReportTemplateNameTaken: another published template has this name.
var ErrReportTemplateNameTaken = errors.New("a published template already has this name")

// ReportOrgTemplate is one organization template.
type ReportOrgTemplate struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Question string `json:"question"`
	Category string `json:"category"`
	// Definition is the published copy (its Name is the template name).
	Definition     reporting.Definition `json:"definition"`
	Version        int                  `json:"version"`
	SourceReportID string               `json:"source_report_id"`
	// Status is "published" or "unpublished".
	Status        string     `json:"status"`
	CreatedBy     string     `json:"created_by"`
	UpdatedBy     string     `json:"updated_by"`
	UpdatedByName string     `json:"updated_by_name"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	UnpublishedAt *time.Time `json:"unpublished_at"`
}

// ReportOrgTemplateVersion is one published version of a template.
type ReportOrgTemplateVersion struct {
	TemplateID     string               `json:"template_id"`
	Version        int                  `json:"version"`
	Name           string               `json:"name"`
	Question       string               `json:"question"`
	Category       string               `json:"category"`
	Definition     reporting.Definition `json:"definition"`
	SourceReportID string               `json:"source_report_id"`
	AuthorUserID   string               `json:"author_user_id"`
	AuthorName     string               `json:"author_name"`
	CreatedAt      time.Time            `json:"created_at"`
}

// ReportTemplateInput is what an administrator publishes or updates.
type ReportTemplateInput struct {
	Name           string
	Question       string
	Category       string
	Definition     reporting.Definition
	SourceReportID string
}

// normalizeReportTemplate trims and checks the input; it returns a
// ValidationError naming the first problem.
func normalizeReportTemplate(in *ReportTemplateInput) error {
	in.Name = strings.TrimSpace(in.Name)
	in.Question = strings.TrimSpace(in.Question)
	in.Category = strings.TrimSpace(in.Category)
	switch {
	case in.Name == "":
		return &ValidationError{Field: "name", Message: "Enter a template name"}
	case utf8.RuneCountInString(in.Name) > ReportTemplateNameMax:
		return &ValidationError{Field: "name", Message: "Keep the template name to 120 characters or fewer"}
	case utf8.RuneCountInString(in.Question) > ReportTemplateQuestionMax:
		return &ValidationError{Field: "question", Message: "Keep the question to 300 characters or fewer"}
	}
	known := false
	for _, c := range ReportTemplateCategories {
		known = known || c == in.Category
	}
	if !known {
		return &ValidationError{Field: "category", Message: "Choose a category: " + strings.Join(ReportTemplateCategories, ", ")}
	}
	in.Definition.Name = in.Name
	// Run-time state that belongs to one run never travels with a template.
	in.Definition.SourcePeriod = ""
	if err := reporting.Validate(in.Definition); err != nil {
		return &ValidationError{Field: "definition", Message: "The report cannot be published: " + strings.TrimSuffix(err.Error(), ".")}
	}
	return nil
}

func reportTemplateNameKey(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// PublishReportTemplate creates a published template (version 1).
func (s *Store) PublishReportTemplate(ctx context.Context, in ReportTemplateInput, authorID string) (*ReportOrgTemplate, error) {
	if err := normalizeReportTemplate(&in); err != nil {
		return nil, err
	}
	b, err := json.Marshal(in.Definition)
	if err != nil {
		return nil, errReportInvalid
	}
	id := NewID()
	now := time.Now().UTC()
	err = s.modelTx(ctx, func(tx *Store) error {
		if err := tx.exec(ctx, `INSERT INTO report_org_template(id,name,name_key,question,category,definition_json,version,source_report_id,status,created_by,updated_by,created_at,updated_at) VALUES (?,?,?,?,?,?,1,?,'published',?,?,?,?)`,
			id, in.Name, reportTemplateNameKey(in.Name), in.Question, in.Category, string(b), in.SourceReportID, authorID, authorID, FormatTime(now), FormatTime(now)); err != nil {
			return err
		}
		return tx.insertReportTemplateVersion(ctx, id, 1, in, string(b), authorID, now)
	})
	if isUniqueViolation(err) {
		return nil, ErrReportTemplateNameTaken
	}
	if err != nil {
		return nil, reportError(err)
	}
	return s.ReportTemplateByID(ctx, id)
}

// UpdateReportTemplate writes a new version of a published template. version
// is the version the caller edited; a stale one is ErrReportConflict.
func (s *Store) UpdateReportTemplate(ctx context.Context, id string, version int, in ReportTemplateInput, authorID string) (*ReportOrgTemplate, error) {
	if err := normalizeReportTemplate(&in); err != nil {
		return nil, err
	}
	b, err := json.Marshal(in.Definition)
	if err != nil {
		return nil, errReportInvalid
	}
	now := time.Now().UTC()
	err = s.modelTx(ctx, func(tx *Store) error {
		var next int
		if err := tx.queryRow(ctx, `UPDATE report_org_template SET name=?,name_key=?,question=?,category=?,definition_json=?,source_report_id=?,version=version+1,updated_by=?,updated_at=? WHERE id=? AND version=? AND status='published' RETURNING version`,
			in.Name, reportTemplateNameKey(in.Name), in.Question, in.Category, string(b), in.SourceReportID, authorID, FormatTime(now), id, version).Scan(&next); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				var status string
				if e := tx.queryRow(ctx, `SELECT status FROM report_org_template WHERE id=?`, id).Scan(&status); e != nil || status != "published" {
					return ErrNotFound
				}
				return ErrReportConflict
			}
			return err
		}
		return tx.insertReportTemplateVersion(ctx, id, next, in, string(b), authorID, now)
	})
	if isUniqueViolation(err) {
		return nil, ErrReportTemplateNameTaken
	}
	if err != nil {
		return nil, reportError(err)
	}
	return s.ReportTemplateByID(ctx, id)
}

// UnpublishReportTemplate hides a published template from the gallery and
// frees its name. Its versions are kept.
func (s *Store) UnpublishReportTemplate(ctx context.Context, id, actorID string) (*ReportOrgTemplate, error) {
	now := FormatTime(time.Now().UTC())
	var got string
	err := s.queryRow(ctx, `UPDATE report_org_template SET status='unpublished',unpublished_at=?,updated_by=?,updated_at=? WHERE id=? AND status='published' RETURNING id`, now, actorID, now, id).Scan(&got)
	if err != nil {
		return nil, reportError(err)
	}
	return s.ReportTemplateByID(ctx, id)
}

func (s *Store) insertReportTemplateVersion(ctx context.Context, id string, version int, in ReportTemplateInput, definitionJSON, authorID string, at time.Time) error {
	return s.exec(ctx, `INSERT INTO report_org_template_version(template_id,version,name,question,category,definition_json,source_report_id,author_user_id,created_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		id, version, in.Name, in.Question, in.Category, definitionJSON, in.SourceReportID, authorID, FormatTime(at))
}

const reportTemplateSelect = `SELECT t.id,t.name,t.question,t.category,t.definition_json,t.version,t.source_report_id,t.status,t.created_by,t.updated_by,COALESCE(u.name,''),COALESCE(u.email,''),t.created_at,t.updated_at,t.unpublished_at
	FROM report_org_template t LEFT JOIN app_user u ON u.id=t.updated_by`

func scanReportTemplate(scan func(...any) error) (*ReportOrgTemplate, error) {
	v := new(ReportOrgTemplate)
	var b, name, email, created, updated, unpublished string
	if err := scan(&v.ID, &v.Name, &v.Question, &v.Category, &b, &v.Version, &v.SourceReportID, &v.Status, &v.CreatedBy, &v.UpdatedBy, &name, &email, &created, &updated, &unpublished); err != nil {
		return nil, reportError(err)
	}
	if json.Unmarshal([]byte(b), &v.Definition) != nil {
		return nil, errReportStorage
	}
	v.UpdatedByName = name
	if v.UpdatedByName == "" {
		v.UpdatedByName = email
	}
	v.CreatedAt = ParseTime(created)
	v.UpdatedAt = ParseTime(updated)
	if unpublished != "" {
		at := ParseTime(unpublished)
		v.UnpublishedAt = &at
	}
	return v, nil
}

// ReportTemplateByID returns a template, published or not.
func (s *Store) ReportTemplateByID(ctx context.Context, id string) (*ReportOrgTemplate, error) {
	return scanReportTemplate(s.queryRow(ctx, reportTemplateSelect+` WHERE t.id=?`, id).Scan)
}

// ListReportTemplates returns the published templates, by name.
func (s *Store) ListReportTemplates(ctx context.Context) ([]ReportOrgTemplate, error) {
	rows, err := s.query(ctx, reportTemplateSelect+` WHERE t.status='published' ORDER BY t.name_key,t.id`)
	if err != nil {
		return nil, reportError(err)
	}
	defer rows.Close()
	out := []ReportOrgTemplate{}
	for rows.Next() {
		v, e := scanReportTemplate(rows.Scan)
		if e != nil {
			return nil, e
		}
		out = append(out, *v)
	}
	return out, reportError(rows.Err())
}

// ListReportTemplateVersions returns a template's versions, newest first.
func (s *Store) ListReportTemplateVersions(ctx context.Context, id string) ([]ReportOrgTemplateVersion, error) {
	rows, err := s.query(ctx, `SELECT v.template_id,v.version,v.name,v.question,v.category,v.definition_json,v.source_report_id,v.author_user_id,COALESCE(u.name,''),COALESCE(u.email,''),v.created_at
		FROM report_org_template_version v LEFT JOIN app_user u ON u.id=v.author_user_id WHERE v.template_id=? ORDER BY v.version DESC`, id)
	if err != nil {
		return nil, reportError(err)
	}
	defer rows.Close()
	out := []ReportOrgTemplateVersion{}
	for rows.Next() {
		var v ReportOrgTemplateVersion
		var b, name, email, created string
		if err := rows.Scan(&v.TemplateID, &v.Version, &v.Name, &v.Question, &v.Category, &b, &v.SourceReportID, &v.AuthorUserID, &name, &email, &created); err != nil {
			return nil, reportError(err)
		}
		if json.Unmarshal([]byte(b), &v.Definition) != nil {
			return nil, errReportStorage
		}
		v.AuthorName = name
		if v.AuthorName == "" {
			v.AuthorName = email
		}
		v.CreatedAt = ParseTime(created)
		out = append(out, v)
	}
	return out, reportError(rows.Err())
}
