package store

import (
	"context"
	"errors"
	"testing"
)

func TestReportOrgTemplatePublishUpdateUnpublish(t *testing.T) {
	s, admin, d := reportRunsFixture(t)
	ctx := context.Background()
	editor, _, err := s.UpsertUserFromIdentity(ctx, "tpl-editor-"+NewID(), NewID()+"@example.com", "Template Editor", false, false)
	if err != nil {
		t.Fatal(err)
	}
	d.SourcePeriod = "2026-01-01T00:00:00Z/2026-01-31T00:00:00Z"
	in := ReportTemplateInput{Name: "  Monthly spend review ", Question: "Where did spending change?", Category: ReportTemplateCategorySpending, Definition: d, SourceReportID: "rep-1"}
	tpl, err := s.PublishReportTemplate(ctx, in, admin)
	if err != nil {
		t.Fatal(err)
	}
	if tpl.Name != "Monthly spend review" || tpl.Definition.Name != "Monthly spend review" || tpl.Version != 1 || tpl.Status != "published" || tpl.Definition.SourcePeriod != "" || tpl.CreatedBy != admin {
		t.Fatalf("published: %+v", tpl)
	}
	// Names are unique among published templates, ignoring case.
	dup := in
	dup.Name = "MONTHLY SPEND REVIEW"
	if _, err := s.PublishReportTemplate(ctx, dup, admin); !errors.Is(err, ErrReportTemplateNameTaken) {
		t.Fatalf("duplicate name: %v", err)
	}
	// Validation names the field.
	for field, bad := range map[string]ReportTemplateInput{
		"name":     {Name: " ", Category: ReportTemplateCategoryUsage, Definition: d},
		"category": {Name: "X", Category: "finance", Definition: d},
		"question": {Name: "X", Category: ReportTemplateCategoryUsage, Question: string(make([]byte, 301)), Definition: d},
	} {
		var ve *ValidationError
		if _, err := s.PublishReportTemplate(ctx, bad, admin); !errors.As(err, &ve) || ve.Field != field {
			t.Fatalf("%s: %v", field, err)
		}
	}
	bad := d
	bad.Metrics = nil
	var ve *ValidationError
	if _, err := s.PublishReportTemplate(ctx, ReportTemplateInput{Name: "Broken", Category: ReportTemplateCategoryUsage, Definition: bad}, admin); !errors.As(err, &ve) || ve.Field != "definition" {
		t.Fatalf("invalid definition: %v", err)
	}

	// Update writes version 2; a stale version is a conflict.
	up := in
	up.Question = "Which teams spent the most?"
	up.Category = ReportTemplateCategoryOrganization
	up.Definition.Period = "last_7_days"
	v2, err := s.UpdateReportTemplate(ctx, tpl.ID, 1, up, editor.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v2.Version != 2 || v2.Question != up.Question || v2.Category != ReportTemplateCategoryOrganization || v2.Definition.Period != "last_7_days" || v2.UpdatedBy != editor.ID || v2.UpdatedByName != "Template Editor" {
		t.Fatalf("version 2: %+v", v2)
	}
	if _, err := s.UpdateReportTemplate(ctx, tpl.ID, 1, up, editor.ID); !errors.Is(err, ErrReportConflict) {
		t.Fatalf("stale update: %v", err)
	}
	versions, err := s.ListReportTemplateVersions(ctx, tpl.ID)
	if err != nil || len(versions) != 2 {
		t.Fatalf("versions: %+v %v", versions, err)
	}
	if versions[0].Version != 2 || versions[0].AuthorName != "Template Editor" || versions[0].Definition.Period != "last_7_days" ||
		versions[1].Version != 1 || versions[1].AuthorUserID != admin || versions[1].Definition.Period != d.Period || versions[1].Category != ReportTemplateCategorySpending {
		t.Fatalf("version history: %+v", versions)
	}
	list, err := s.ListReportTemplates(ctx)
	if err != nil || len(list) != 1 || list[0].ID != tpl.ID {
		t.Fatalf("list: %+v %v", list, err)
	}

	// Unpublish hides it, frees the name and keeps the versions.
	gone, err := s.UnpublishReportTemplate(ctx, tpl.ID, admin)
	if err != nil || gone.Status != "unpublished" || gone.UnpublishedAt == nil {
		t.Fatalf("unpublish: %+v %v", gone, err)
	}
	if _, err := s.UnpublishReportTemplate(ctx, tpl.ID, admin); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second unpublish: %v", err)
	}
	if _, err := s.UpdateReportTemplate(ctx, tpl.ID, 2, up, admin); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update unpublished: %v", err)
	}
	if list, err = s.ListReportTemplates(ctx); err != nil || len(list) != 0 {
		t.Fatalf("list after unpublish: %+v %v", list, err)
	}
	if versions, err = s.ListReportTemplateVersions(ctx, tpl.ID); err != nil || len(versions) != 2 {
		t.Fatalf("versions after unpublish: %d %v", len(versions), err)
	}
	again, err := s.PublishReportTemplate(ctx, in, admin)
	if err != nil || again.ID == tpl.ID {
		t.Fatalf("republish under the freed name: %+v %v", again, err)
	}
}
