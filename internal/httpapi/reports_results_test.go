package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/jobs"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// reportResultsFixture completes a run owned by a non-admin user whose
// result is large enough (with shrunken limits) to be stored paged.
func reportResultsFixture(t *testing.T, h *harness, mainRows int) (*store.User, *store.ReportRun, reporting.Result) {
	t.Helper()
	ctx := context.Background()
	oi, op, opr := store.ReportInlineRowLimit, store.ReportSectionPageRows, store.ReportPreviewRows
	store.ReportInlineRowLimit, store.ReportSectionPageRows, store.ReportPreviewRows = 20, 7, 3
	t.Cleanup(func() { store.ReportInlineRowLimit, store.ReportSectionPageRows, store.ReportPreviewRows = oi, op, opr })
	owner, _, err := h.store.UpsertUserFromIdentity(ctx, "sub-owner-"+store.NewID(), store.NewID()+"@example.com", "Owner", false, false)
	if err != nil {
		t.Fatal(err)
	}
	d := reportDefinitionHTTP()
	at := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	res := reporting.Result{Version: 1, Definition: d, GeneratedAt: at, DataCutoff: at, DataAsOf: &at, Totals: map[string]*float64{},
		Columns: []reporting.Column{{Key: "model", Label: "Model"}, {Key: "requests", Label: "Requests", Unit: "count"}}}
	for i := 0; i < mainRows; i++ {
		n := float64((i * 37) % 101)
		res.Rows = append(res.Rows, reporting.Row{Dimensions: map[string]string{"model": fmt.Sprintf("model-%02d", i)}, Values: map[string]*float64{"requests": &n}})
	}
	var users []reporting.Row
	for i := 0; i < 12; i++ {
		n := float64(i)
		users = append(users, reporting.Row{Dimensions: map[string]string{"user": fmt.Sprintf("user-%02d", i)}, Values: map[string]*float64{"requests": &n}})
	}
	res.Sections = []reporting.Section{{ID: "executive_users", Title: "Users", Columns: []reporting.Column{{Key: "user", Label: "User"}, {Key: "requests", Label: "Requests", Unit: "count"}}, Rows: users}}
	v, err := h.store.EnqueueReport(ctx, owner.ID, "", d)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := h.store.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.FinishReportRun(ctx, v.ID, claim.LeaseToken, &res, ""); err != nil {
		t.Fatal(err)
	}
	run, err := h.store.ReportRunByID(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	return owner, run, res
}

type reportSectionPage struct {
	Section struct {
		Key      string `json:"key"`
		RowCount int    `json:"row_count"`
		Paged    bool   `json:"paged"`
	} `json:"section"`
	Rows       []reporting.Row `json:"rows"`
	Total      int             `json:"total"`
	NextCursor *string         `json:"next_cursor"`
	HasMore    bool            `json:"has_more"`
}

func TestReportingHTTPSectionPaging(t *testing.T) {
	h := newHarness(t)
	owner, run, res := reportResultsFixture(t, h, 23)
	base := "/reports/runs/" + run.ID
	// The run itself is a summary with previews.
	rr := reportingRequest(t, h, owner, "GET", base, nil)
	var got struct {
		Run store.ReportRun `json:"run"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if rr.Code != 200 || got.Run.Result == nil || !got.Run.Result.Paged || len(got.Run.Result.Rows) != 3 || got.Run.Result.RowCount != 23 || !got.Run.Result.Sections[0].Paged {
		t.Fatalf("run summary: %d %s", rr.Code, rr.Body)
	}
	// Cursor paging returns every row in stored order.
	var all []reporting.Row
	path := base + "/sections/main?limit=5"
	for i := 0; ; i++ {
		rr = reportingRequest(t, h, owner, "GET", path, nil)
		var p reportSectionPage
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &p) != nil || p.Total != 23 || p.Section.RowCount != 23 || !p.Section.Paged {
			t.Fatalf("page %d: %d %s", i, rr.Code, rr.Body)
		}
		all = append(all, p.Rows...)
		if !p.HasMore {
			break
		}
		path = base + "/sections/main?limit=5&cursor=" + *p.NextCursor
	}
	if len(all) != 23 {
		t.Fatalf("rows %d", len(all))
	}
	for i := range all {
		if all[i].Dimensions["model"] != res.Rows[i].Dimensions["model"] {
			t.Fatalf("row %d out of order", i)
		}
	}
	// page= is the same window as offset.
	rr = reportingRequest(t, h, owner, "GET", base+"/sections/main?limit=4&page=3", nil)
	var p reportSectionPage
	_ = json.Unmarshal(rr.Body.Bytes(), &p)
	if len(p.Rows) != 4 || p.Rows[0].Dimensions["model"] != "model-08" {
		t.Fatalf("page 3: %s", rr.Body)
	}
	// Server-side sort over every page, then search.
	rr = reportingRequest(t, h, owner, "GET", base+"/sections/main?sort=requests&dir=desc&limit=3", nil)
	p = reportSectionPage{}
	_ = json.Unmarshal(rr.Body.Bytes(), &p)
	maxReq := 0.0
	for _, r := range res.Rows {
		maxReq = max(maxReq, *r.Values["requests"])
	}
	if len(p.Rows) != 3 || *p.Rows[0].Values["requests"] != maxReq || *p.Rows[1].Values["requests"] > *p.Rows[0].Values["requests"] || p.Total != 23 {
		t.Fatalf("sort: %s", rr.Body)
	}
	rr = reportingRequest(t, h, owner, "GET", base+"/sections/main?q=MODEL-1&sort=model&dir=asc", nil)
	p = reportSectionPage{}
	_ = json.Unmarshal(rr.Body.Bytes(), &p)
	if p.Total != 10 || len(p.Rows) != 10 || p.Rows[0].Dimensions["model"] != "model-10" || p.Rows[9].Dimensions["model"] != "model-19" {
		t.Fatalf("search: %s", rr.Body)
	}
	rr = reportingRequest(t, h, owner, "GET", base+"/sections/executive_users?offset=10", nil)
	p = reportSectionPage{}
	_ = json.Unmarshal(rr.Body.Bytes(), &p)
	if rr.Code != 200 || len(p.Rows) != 2 || p.Rows[0].Dimensions["user"] != "user-10" {
		t.Fatalf("section offset: %s", rr.Body)
	}
	for q, want := range map[string]int{"/sections/nope": 404, "/sections/main?sort=bogus": 400, "/sections/main?limit=0": 400, "/sections/main?cursor=xx": 400, "/sections/main?dir=up": 400} {
		if rr = reportingRequest(t, h, owner, "GET", base+q, nil); rr.Code != want {
			t.Fatalf("%s: %d %s", q, rr.Code, rr.Body)
		}
	}
	// Same access as the run: admin yes, another user no.
	if rr = reportingRequest(t, h, h.user, "GET", base+"/sections/main", nil); rr.Code != 200 {
		t.Fatalf("admin: %d", rr.Code)
	}
	other, _, _ := h.store.UpsertUserFromIdentity(context.Background(), "sub-other", "other@example.com", "Other", false, false)
	if rr = reportingRequest(t, h, other, "GET", base+"/sections/main", nil); rr.Code != 403 {
		t.Fatalf("other user: %d", rr.Code)
	}
	if rr = reportingRequest(t, h, nil, "GET", base+"/sections/main", nil); rr.Code != 401 {
		t.Fatalf("anonymous: %d", rr.Code)
	}
}

// A small (inline) result pages from the stored result itself.
func TestReportingHTTPSectionInline(t *testing.T) {
	h := newHarness(t)
	_, run, _ := reportResultsFixture(t, h, 6) // 18 rows: under the limit
	if run.Result.Paged {
		t.Fatal("small result paged")
	}
	rr := reportingRequest(t, h, h.user, "GET", "/reports/runs/"+run.ID+"/sections/main?limit=4&sort=model&dir=desc", nil)
	var p reportSectionPage
	_ = json.Unmarshal(rr.Body.Bytes(), &p)
	if rr.Code != 200 || p.Total != 6 || len(p.Rows) != 4 || p.Rows[0].Dimensions["model"] != "model-05" || p.Section.Paged {
		t.Fatalf("inline: %d %s", rr.Code, rr.Body)
	}
}

func reportExportWorkerRun(t *testing.T, h *harness) {
	t.Helper()
	w := jobs.NewReportExportWorker(h.store, h.server.blobs(), false, nil)
	w.TempDir = t.TempDir()
	for i := 0; i < 10; i++ {
		worked, err := w.RunOnce(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			return
		}
	}
}

func TestReportingHTTPSavedExports(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	owner, run, res := reportResultsFixture(t, h, 23)
	other, _, _ := h.store.UpsertUserFromIdentity(ctx, "sub-other", "other@example.com", "Other", false, false)
	base := "/reports/runs/" + run.ID + "/exports"
	if rr := reportingRequest(t, h, other, "POST", base, map[string]any{"format": "csv"}); rr.Code != 403 {
		t.Fatalf("other user create: %d", rr.Code)
	}
	if rr := reportingRequest(t, h, owner, "POST", base, map[string]any{"format": "docx"}); rr.Code != 400 {
		t.Fatalf("bad format: %d", rr.Code)
	}
	ids := map[string]string{}
	for _, f := range reporting.Formats() {
		rr := reportingRequest(t, h, owner, "POST", base, map[string]any{"format": f})
		var b struct {
			Export store.ReportExport `json:"export"`
		}
		if rr.Code != 202 || json.Unmarshal(rr.Body.Bytes(), &b) != nil || b.Export.Status != "queued" {
			t.Fatalf("create %s: %d %s", f, rr.Code, rr.Body)
		}
		ids[f] = b.Export.ID
		if strings.Contains(rr.Body.String(), "storage_key") {
			t.Fatal("storage key exposed")
		}
	}
	// Generated once: asking again returns the same export.
	rr := reportingRequest(t, h, owner, "POST", base, map[string]any{"format": "csv"})
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), ids["csv"]) {
		t.Fatalf("second create: %d %s", rr.Code, rr.Body)
	}
	// Not ready yet.
	if rr = reportingRequest(t, h, owner, "GET", base+"/"+ids["csv"]+"/download", nil); rr.Code != 409 {
		t.Fatalf("pending download: %d", rr.Code)
	}
	reportExportWorkerRun(t, h)
	rr = reportingRequest(t, h, owner, "GET", base, nil)
	var list struct {
		Exports []store.ReportExport `json:"exports"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &list)
	if rr.Code != 200 || len(list.Exports) != len(ids) {
		t.Fatalf("list: %d %s", rr.Code, rr.Body)
	}
	byID := map[string]store.ReportExport{}
	for _, e := range list.Exports {
		if e.Status != "complete" || e.Size <= 0 || len(e.SHA256) != 64 || e.FileName == "" {
			t.Fatalf("export not complete: %+v", e)
		}
		byID[e.ID] = e
	}
	download := func(u *store.User, f string) []byte {
		t.Helper()
		rr := reportingRequest(t, h, u, "GET", base+"/"+ids[f]+"/download", nil)
		if rr.Code != 200 {
			t.Fatalf("download %s: %d %s", f, rr.Code, rr.Body)
		}
		e := byID[ids[f]]
		sum := sha256.Sum256(rr.Body.Bytes())
		if hex.EncodeToString(sum[:]) != e.SHA256 || int64(rr.Body.Len()) != e.Size {
			t.Fatalf("%s: body does not match recorded sha/size", f)
		}
		if rr.Header().Get("Cache-Control") != "private, max-age=3600" || !strings.Contains(rr.Header().Get("Content-Disposition"), `attachment; filename="`+e.FileName) ||
			rr.Header().Get("ETag") != `"`+e.SHA256+`"` || rr.Header().Get("Content-Type") != reporting.ContentType(f) {
			t.Fatalf("%s headers: %v", f, rr.Header())
		}
		return rr.Body.Bytes()
	}
	// CSV: every row of the paged table, parsed back.
	body := download(owner, "csv")
	if !strings.HasPrefix(string(body), "# Data through 2026-03-01T09:00:00Z\n") {
		t.Fatalf("csv data through: %q", body[:60])
	}
	cr := csv.NewReader(bytes.NewReader(body))
	cr.Comment = '#'
	recs, err := cr.ReadAll()
	if err != nil || len(recs) != 24 {
		t.Fatalf("csv records %d %v", len(recs), err)
	}
	for i, r := range res.Rows {
		if recs[i+1][0] != r.Dimensions["model"] || recs[i+1][1] != fmt.Sprint(*r.Values["requests"]) {
			t.Fatalf("csv row %d: %v", i, recs[i+1])
		}
	}
	// XLSX opens and holds every row of both tables.
	body = download(h.user, "xlsx")
	z, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	sheets := ""
	for _, f := range z.File {
		if strings.HasPrefix(f.Name, "xl/worksheets/") {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			rc.Close()
			sheets += string(b)
		}
	}
	for _, want := range []string{"model-00", "model-22", "user-11", "Data through"} {
		if !strings.Contains(sheets, want) {
			t.Fatalf("xlsx lacks %s", want)
		}
	}
	// JSON: the full result with data_through.
	body = download(owner, "json")
	var doc struct {
		DataThrough string              `json:"data_through"`
		Rows        []reporting.Row     `json:"rows"`
		Sections    []reporting.Section `json:"sections"`
	}
	if json.Unmarshal(body, &doc) != nil || doc.DataThrough != "2026-03-01T09:00:00Z" || len(doc.Rows) != 23 || len(doc.Sections[0].Rows) != 12 {
		t.Fatalf("json export: %s", body[:min(200, len(body))])
	}
	if reporting.PDFAvailable && !bytes.HasPrefix(download(owner, "pdf"), []byte("%PDF")) {
		t.Fatal("pdf export")
	}
	// Download access: another user is denied; a foreign export id 404s.
	if rr = reportingRequest(t, h, other, "GET", base+"/"+ids["csv"]+"/download", nil); rr.Code != 403 {
		t.Fatalf("other user download: %d", rr.Code)
	}
	if rr = reportingRequest(t, h, other, "GET", base, nil); rr.Code != 403 {
		t.Fatalf("other user list: %d", rr.Code)
	}
	if rr = reportingRequest(t, h, owner, "GET", base+"/nope/download", nil); rr.Code != 404 {
		t.Fatalf("unknown export: %d", rr.Code)
	}
	// Audit trail.
	gen, _, _ := h.store.ListAudit(ctx, store.AuditFilter{Action: "report.export.generate", Limit: 50})
	dl, _, _ := h.store.ListAudit(ctx, store.AuditFilter{Action: "report.export.download", Limit: 50})
	wantDL := 3
	if reporting.PDFAvailable {
		wantDL = 4
	}
	if len(gen) != len(ids) || len(dl) != wantDL {
		t.Fatalf("audit: generate %d download %d", len(gen), len(dl))
	}
	for _, e := range append(gen, dl...) {
		if e.ResourceType != "report_export" || !strings.Contains(e.NewValue, run.ID) {
			t.Fatalf("audit entry %+v", e)
		}
	}
	// Retention: an expired export is purged from storage and gone.
	e := byID[ids["csv"]]
	if _, err := h.store.DB().Exec(`UPDATE report_export SET expires_at=? WHERE id=?`, store.FormatTime(time.Now().Add(-time.Minute)), e.ID); err != nil {
		t.Fatal(err)
	}
	w := jobs.NewReportExportWorker(h.store, h.server.blobs(), false, nil)
	if err := w.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	after, _ := h.store.ReportExportByID(ctx, e.ID)
	if after.Status != store.ReportExportExpired || after.StorageKey != "" {
		t.Fatalf("purged export: %+v", after)
	}
	if _, err := h.store.GetBlob(ctx, "reports/exports/"+run.ID+"/"+e.ID+".csv"); err == nil {
		t.Fatal("object not deleted")
	}
	if rr = reportingRequest(t, h, owner, "GET", base+"/"+e.ID+"/download", nil); rr.Code != 410 {
		t.Fatalf("expired download: %d", rr.Code)
	}
}

// Local-only installs redact monetary data in section pages and exports.
func TestReportingHTTPResultsLocalOnly(t *testing.T) {
	h := newHarness(t)
	owner, run, _ := reportResultsFixture(t, h, 23)
	h.server.Config.LocalOnly = true
	rr := reportingRequest(t, h, owner, "GET", "/reports/runs/"+run.ID+"/sections/executive_users?sort=requests&dir=desc&limit=2", nil)
	var p reportSectionPage
	_ = json.Unmarshal(rr.Body.Bytes(), &p)
	if rr.Code != 200 || p.Total != 12 || len(p.Rows) != 2 || p.Rows[0].Dimensions["user"] != "user-11" {
		t.Fatalf("local-only section: %d %s", rr.Code, rr.Body)
	}
	rr = reportingRequest(t, h, owner, "POST", "/reports/runs/"+run.ID+"/exports", map[string]any{"format": "json"})
	var b struct {
		Export store.ReportExport `json:"export"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &b)
	w := jobs.NewReportExportWorker(h.store, h.server.blobs(), true, nil)
	w.TempDir = t.TempDir()
	if _, err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	rr = reportingRequest(t, h, owner, "GET", "/reports/runs/"+run.ID+"/exports/"+b.Export.ID+"/download", nil)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "Cost reporting disabled") || !strings.Contains(rr.Body.String(), "model-22") {
		t.Fatalf("local-only export: %d %s", rr.Code, rr.Body.String()[:min(300, rr.Body.Len())])
	}
}
