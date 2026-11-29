package reporting

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Operations report families (security and safety, provider SLA, model
// migration impact and unused credentials). Each is a section family and a
// catalog template; see internal/store/reporting_ops_types.go for the
// sections they produce.
const (
	FamilySecurity    = "security"
	FamilyProviderSLA = "provider_sla"
	FamilyMigration   = "migration"
	FamilyCredentials = "credentials"
)

const opsFamilyIDs = FamilySecurity + " " + FamilyProviderSLA + " " + FamilyMigration + " " + FamilyCredentials

// adminFamilyIDs are the families only an administrator may run, and only
// for the whole organization: they read Security Gateway findings and the
// credential inventory, which no narrower scope can filter.
const adminFamilyIDs = FamilySecurity + " " + FamilyCredentials

// Provider SLA defaults: the targets a definition without its own use.
const (
	DefaultSLAAvailabilityPercent = 99.5
	DefaultSLALatencyP95Ms        = 10000
	DefaultCredentialStaleDays    = 30
	// CredentialStaleDaysMax bounds CredentialSpec.StaleDays.
	CredentialStaleDaysMax = 3650
)

// SLATarget sets the provider SLA family's targets; zero fields use the
// defaults.
type SLATarget struct {
	// AvailabilityPercent: the share of finished requests without a
	// server error a provider should reach (0 < x <= 100).
	AvailabilityPercent float64 `json:"availability_percent,omitempty"`
	// LatencyP95Ms: the 95th-percentile latency a provider should stay at
	// or under, in milliseconds.
	LatencyP95Ms float64 `json:"latency_p95_ms,omitempty"`
}

// MigrationSpec names the model change the migration family measures: the
// report period is split at ChangeAt (RFC 3339) into a before and an after
// period.
type MigrationSpec struct {
	FromModel string `json:"from_model"`
	ToModel   string `json:"to_model"`
	ChangeAt  string `json:"change_at"`
}

// CredentialSpec sets the unused-credentials family's threshold.
type CredentialSpec struct {
	// StaleDays: a credential not used for at least this many days is
	// listed (credentials never used are always listed).
	StaleDays int `json:"stale_days,omitempty"`
}

// SLATargets returns the definition's targets with defaults applied.
func SLATargets(d Definition) (availability, latencyMs float64) {
	availability, latencyMs = DefaultSLAAvailabilityPercent, DefaultSLALatencyP95Ms
	if d.SLA != nil {
		if d.SLA.AvailabilityPercent > 0 {
			availability = d.SLA.AvailabilityPercent
		}
		if d.SLA.LatencyP95Ms > 0 {
			latencyMs = d.SLA.LatencyP95Ms
		}
	}
	return availability, latencyMs
}

// CredentialStaleDays returns the definition's threshold with the default
// applied.
func CredentialStaleDays(d Definition) int {
	if d.Credentials != nil && d.Credentials.StaleDays > 0 {
		return d.Credentials.StaleDays
	}
	return DefaultCredentialStaleDays
}

// MigrationChange parses the migration change instant (ok false when the
// definition names no complete migration).
func MigrationChange(d Definition) (from, to string, at time.Time, ok bool) {
	m := d.Migration
	if m == nil || m.FromModel == "" || m.ToModel == "" || m.ChangeAt == "" {
		return "", "", time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, m.ChangeAt)
	if err != nil {
		return "", "", time.Time{}, false
	}
	return m.FromModel, m.ToModel, at, true
}

// Families returns the section families a definition asks for: its
// sections, or its template when it lists none.
func Families(d Definition) []string {
	if len(d.Sections) == 0 && d.Template != "" {
		return []string{d.Template}
	}
	return d.Sections
}

// AdminOnly reports whether the definition asks for a family only
// administrators may run for the whole organization.
func AdminOnly(d Definition) bool {
	for _, f := range Families(d) {
		if AdminOnlyFamily(f) {
			return true
		}
	}
	return false
}

// AdminOnlyFamily reports whether a family or template id is admin-only.
func AdminOnlyFamily(id string) bool { return contains(adminFamilyIDs, id) }

// validateOps checks the operations families' settings. Settings are
// optional: a template without a migration still validates, and its
// section asks for the models and date.
func validateOps(d Definition) error {
	if AdminOnly(d) && d.Scope != "organization" {
		return fmt.Errorf("security and credential reports cover the whole organization: choose organization scope")
	}
	if s := d.SLA; s != nil {
		if bad(s.AvailabilityPercent) || s.AvailabilityPercent < 0 || s.AvailabilityPercent > 100 {
			return fmt.Errorf("availability target must be between 0 and 100 percent")
		}
		if bad(s.LatencyP95Ms) || s.LatencyP95Ms < 0 || s.LatencyP95Ms > 3600000 {
			return fmt.Errorf("latency target must be between 0 and 3,600,000 ms")
		}
	}
	if m := d.Migration; m != nil {
		for _, v := range []string{m.FromModel, m.ToModel} {
			if len(v) > 200 || strings.ContainsRune(v, 0) {
				return fmt.Errorf("invalid migration model")
			}
		}
		if (m.FromModel == "") != (m.ToModel == "") || (m.FromModel == "") != (m.ChangeAt == "") {
			return fmt.Errorf("a model migration needs the model moved from, the model moved to and the change date")
		}
		if m.FromModel != "" && m.FromModel == m.ToModel {
			return fmt.Errorf("choose two different models for the migration")
		}
		if m.ChangeAt != "" {
			if _, err := time.Parse(time.RFC3339, m.ChangeAt); err != nil {
				return fmt.Errorf("migration change date: %w", err)
			}
		}
	}
	if c := d.Credentials; c != nil && (c.StaleDays < 0 || c.StaleDays > CredentialStaleDaysMax) {
		return fmt.Errorf("unused days must be between 1 and %d", CredentialStaleDaysMax)
	}
	return nil
}

func bad(v float64) bool { return math.IsNaN(v) || math.IsInf(v, 0) }

// opsTemplates are the operations catalog templates.
func opsTemplates() []Definition {
	base := func(id, scope string, dims, metrics []string) Definition {
		return Definition{Version: 1, Name: label(id), Template: id, Scope: scope, Period: "last_30_days", Timezone: "UTC", GroupMode: "historical",
			Dimensions: dims, Metrics: metrics, Sections: []string{id}, Filters: map[string][]string{}}
	}
	security := base(FamilySecurity, "organization", []string{"day"}, []string{"requests", "security_blocks"})
	sla := base(FamilyProviderSLA, "self", []string{"upstream"}, []string{"requests", "errors", "success_rate", "latency_p95_ms"})
	sla.SLA = &SLATarget{AvailabilityPercent: DefaultSLAAvailabilityPercent, LatencyP95Ms: DefaultSLALatencyP95Ms}
	migration := base(FamilyMigration, "self", []string{"model"}, []string{"requests", "cost_usd", "latency_p95_ms", "errors"})
	credentials := base(FamilyCredentials, "organization", []string{"service_token"}, []string{"requests", "errors"})
	credentials.Credentials = &CredentialSpec{StaleDays: DefaultCredentialStaleDays}
	return []Definition{security, sla, migration, credentials}
}

var opsLabels = map[string]string{
	FamilySecurity: "Security and safety", FamilyProviderSLA: "Provider reliability (SLA)", FamilyMigration: "Model migration impact", FamilyCredentials: "Unused credentials",
}

// opsSectionKeys lists, per operations section, the non-money value and
// dimension keys cost redaction keeps. Money (recorded cost, cost per
// request and its change) is never listed, so it is withheld.
var opsSectionKeys = map[string][2]string{
	"security_summary":     {"findings requests_with_findings blocked redacted observed supported other_outcomes users_affected blocked_requests", ""},
	"security_outcomes":    {"findings blocked redacted observed supported other_outcomes", "check"},
	"security_trend":       {"findings blocked redacted observed supported other_outcomes", "day check"},
	"security_users":       {"findings blocked redacted observed supported other_outcomes", "user"},
	"security_models":      {"findings blocked redacted observed supported other_outcomes", "model_name"},
	"security_categories":  {"findings blocked redacted observed supported other_outcomes", "check category"},
	"security_child":       {"findings blocked redacted observed supported other_outcomes", "category"},
	"security_media":       {"findings blocked redacted observed supported other_outcomes", "check category"},
	"provider_sla_summary": {"availability_target latency_p95_target_ms upstreams upstreams_breaching breach_days availability", ""},
	"provider_sla":         {"requests completed_requests server_errors errors availability error_rate latency_p95_ms availability_breach latency_breach", "upstream sla_status"},
	"provider_sla_days":    {"requests completed_requests server_errors availability latency_p95_ms availability_breach latency_breach", "upstream day sla_status"},
	"migration":            {"requests requests_per_day tokens_per_request latency_p50_ms latency_p95_ms error_rate", "phase model"},
	"migration_change":     {"latency_p50_change_ms latency_p95_change_ms error_rate_change traffic_moved", ""},
	"credentials_summary":  {"active_credentials unused_credentials never_used_credentials stale_days", ""},
	"credentials":          {"days_unused age_days", "credential_type credential_name user created last_used status"},
}

// opsSection reports whether id is an operations section.
func opsSection(id string) bool {
	_, ok := opsSectionKeys[id]
	return ok
}
