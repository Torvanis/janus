package reporting

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func opsTemplate(t *testing.T, id string) Definition {
	t.Helper()
	for _, d := range GetCatalog().Templates {
		if d.Template == id {
			return d
		}
	}
	t.Fatalf("template %s missing", id)
	return Definition{}
}

func TestOpsTemplates(t *testing.T) {
	want := map[string]string{FamilySecurity: "Security and safety", FamilyProviderSLA: "Provider reliability (SLA)", FamilyMigration: "Model migration impact", FamilyCredentials: "Unused credentials"}
	for id, name := range want {
		d := opsTemplate(t, id)
		if d.Name != name || len(d.Sections) != 1 || d.Sections[0] != id {
			t.Fatalf("%s: %+v", id, d)
		}
		if AdminOnlyFamily(id) != (d.Scope == "organization") || AdminOnly(d) != AdminOnlyFamily(id) {
			t.Fatalf("%s: admin-only %v with scope %s", id, AdminOnlyFamily(id), d.Scope)
		}
		if got := RedactCosts(Result{Definition: d}).Definition.Name; got != name {
			t.Fatalf("%s: redacted name %q", id, got)
		}
	}
	if a, l := SLATargets(opsTemplate(t, FamilyProviderSLA)); a != 99.5 || l != DefaultSLALatencyP95Ms {
		t.Fatalf("SLA defaults %v %v", a, l)
	}
	if a, l := SLATargets(Definition{SLA: &SLATarget{AvailabilityPercent: 99.9}}); a != 99.9 || l != DefaultSLALatencyP95Ms {
		t.Fatalf("SLA override %v %v", a, l)
	}
	if CredentialStaleDays(Definition{}) != 30 || CredentialStaleDays(Definition{Credentials: &CredentialSpec{StaleDays: 90}}) != 90 {
		t.Fatal("stale days")
	}
	// Admin-only families may be added to any report, but only for the
	// whole organization.
	d := GetCatalog().Templates[0]
	d.Sections = []string{"executive", FamilyCredentials}
	if err := Validate(d); err == nil || !strings.Contains(err.Error(), "organization") {
		t.Fatalf("credentials section for self scope: %v", err)
	}
	d.Scope = "organization"
	if err := Validate(d); err != nil {
		t.Fatal(err)
	}
}

func TestOpsValidation(t *testing.T) {
	cases := map[string]func(*Definition){
		"availability": func(d *Definition) { d.SLA = &SLATarget{AvailabilityPercent: 101} },
		"latency":      func(d *Definition) { d.SLA = &SLATarget{LatencyP95Ms: -1} },
		"partial":      func(d *Definition) { d.Migration = &MigrationSpec{FromModel: "a"} },
		"same": func(d *Definition) {
			d.Migration = &MigrationSpec{FromModel: "a", ToModel: "a", ChangeAt: "2026-03-01T00:00:00Z"}
		},
		"date": func(d *Definition) { d.Migration = &MigrationSpec{FromModel: "a", ToModel: "b", ChangeAt: "March"} },
		"nul": func(d *Definition) {
			d.Migration = &MigrationSpec{FromModel: "a\x00", ToModel: "b", ChangeAt: "2026-03-01T00:00:00Z"}
		},
		"stale":          func(d *Definition) { d.Credentials = &CredentialSpec{StaleDays: CredentialStaleDaysMax + 1} },
		"security_scope": func(d *Definition) { d.Sections = []string{FamilySecurity} },
	}
	for name, change := range cases {
		d := opsTemplate(t, FamilyMigration)
		change(&d)
		if Validate(d) == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	d := opsTemplate(t, FamilyMigration)
	d.Migration = &MigrationSpec{FromModel: "a", ToModel: "b", ChangeAt: "2026-03-01T00:00:00Z"}
	if err := Validate(d); err != nil {
		t.Fatal(err)
	}
	from, to, at, ok := MigrationChange(d)
	if !ok || from != "a" || to != "b" || at.Day() != 1 {
		t.Fatal("migration not parsed")
	}
	if _, _, _, ok := MigrationChange(opsTemplate(t, FamilyMigration)); ok {
		t.Fatal("empty migration parsed")
	}
}

// Cost redaction keeps the operations sections' counts, rates and
// latencies and withholds every money value.
func TestOpsRedaction(t *testing.T) {
	r := Result{Definition: opsTemplate(t, FamilyMigration), Totals: map[string]*float64{}}
	v := func(x float64) *float64 { return &x }
	r.Sections = []Section{
		{ID: "migration", Columns: []Column{{"phase", "Period", ""}, {"model", "Model", ""}, {"requests", "Requests", "count"}, {"cost_usd", "Cost", "USD"}, {"cost_per_request_usd", "Cost per request", "USD"}, {"latency_p95_ms", "p95", "ms"}, {"error_rate", "Error rate", "ratio"}},
			Rows: []Row{{Dimensions: map[string]string{"phase": "Before", "model": "m"}, Values: map[string]*float64{"requests": v(5), "cost_usd": v(987.65), "cost_per_request_usd": v(197.53), "latency_p95_ms": v(900), "error_rate": v(.1)}}}},
		{ID: "migration_change", Columns: []Column{{"cost_per_request_change", "Cost change", "ratio"}, {"latency_p95_change_ms", "p95 change", "ms"}},
			Rows: []Row{{Values: map[string]*float64{"cost_per_request_change": v(.4321), "latency_p95_change_ms": v(-50)}}}},
		{ID: "provider_sla", Columns: []Column{{"upstream", "Provider", ""}, {"sla_status", "Status", ""}, {"availability", "Availability", "ratio"}, {"availability_breach", "Breach", "count"}},
			Rows: []Row{{Dimensions: map[string]string{"upstream": "u", "sla_status": "Meets targets"}, Values: map[string]*float64{"availability": v(.999), "availability_breach": v(0)}}}},
		{ID: "security_categories", Columns: []Column{{"check", "Check", ""}, {"category", "Category", ""}, {"findings", "Findings", "count"}},
			Rows: []Row{{Dimensions: map[string]string{"check": "Image safety", "category": "Violence"}, Values: map[string]*float64{"findings": v(3)}}}},
		{ID: "credentials", Columns: []Column{{"credential_type", "Type", ""}, {"credential_name", "Name", ""}, {"user", "Owner", ""}, {"last_used", "Last used", ""}, {"days_unused", "Days", "count"}},
			Rows: []Row{{Dimensions: map[string]string{"credential_type": "API key", "credential_name": "Laptop", "user": "u1", "last_used": "Never"}, Values: map[string]*float64{"days_unused": v(40)}}}},
	}
	got := RedactCosts(r)
	if len(got.Sections) != len(r.Sections) {
		t.Fatalf("sections dropped: %d", len(got.Sections))
	}
	raw, _ := json.Marshal(got)
	for _, secret := range []string{"987.65", "197.53", "0.4321", "cost_"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("leaked %s: %s", secret, raw)
		}
	}
	for _, keep := range []string{`"latency_p95_ms":900`, `"error_rate":0.1`, `"latency_p95_change_ms":-50`, `"sla_status":"Meets targets"`, `"category":"Violence"`, `"credential_name":"Laptop"`, `"days_unused":40`, `"phase":"Before"`} {
		if !strings.Contains(string(raw), keep) {
			t.Fatalf("lost %s: %s", keep, raw)
		}
	}
}

// Every export format carries the operations sections.
func TestOpsExports(t *testing.T) {
	r := fixture()
	v := func(x float64) *float64 { return &x }
	r.Sections = append(r.Sections,
		Section{ID: "provider_sla", Title: "Provider SLA", Columns: []Column{{"upstream", "Provider", ""}, {"sla_status", "Status", ""}, {"availability", "Availability", "ratio"}, {"latency_p95_ms", "95th-percentile latency", "ms"}},
			Rows: []Row{{Dimensions: map[string]string{"upstream": "up-1", "sla_status": "Availability below target"}, Values: map[string]*float64{"availability": v(.981), "latency_p95_ms": v(2100)}}}},
		Section{ID: "security_categories", Title: "Findings by category", Columns: []Column{{"check", "Check", ""}, {"category", "Category", ""}, {"findings", "Findings", "count"}},
			Rows: []Row{{Dimensions: map[string]string{"check": "Image safety", "category": "Violence"}, Values: map[string]*float64{"findings": v(3)}}}},
		Section{ID: "credentials", Title: "Unused credentials", Columns: []Column{{"credential_name", "Name", ""}, {"last_used", "Last used", ""}, {"days_unused", "Days since last use", "count"}},
			Rows: []Row{{Dimensions: map[string]string{"credential_name": "Nightly export", "last_used": "Never"}, Values: map[string]*float64{"days_unused": v(41)}}}},
	)
	// CSV is one table: the main table, or the first section of a
	// report without one.
	var b bytes.Buffer
	only := r
	only.Columns, only.Rows, only.Sections = nil, nil, r.Sections[len(r.Sections)-3:]
	if err := Export(&b, only, "csv"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Availability below target", "98.1", "2100"} {
		if !strings.Contains(b.String(), want) {
			t.Fatalf("csv lacks %q: %s", want, b.String())
		}
	}
	b.Reset()
	if err := Export(&b, r, "xlsx"); err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(b.Bytes()), int64(b.Len()))
	if err != nil {
		t.Fatal(err)
	}
	all := ""
	for _, f := range z.File {
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		all += string(data)
	}
	for _, want := range []string{"Provider SLA", "Findings by category", "Unused credentials", "Nightly export"} {
		if !strings.Contains(all, want) {
			t.Fatalf("xlsx lacks %q", want)
		}
	}
	if PDFAvailable {
		b.Reset()
		if err := Export(&b, r, "pdf"); err != nil || b.Len() == 0 {
			t.Fatalf("pdf: %v", err)
		}
	}
}
