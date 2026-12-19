package httpapi

import (
	"net/http"
	"strings"

	"github.com/torvanis/janus/internal/license"
)

// License gating (RULING 2026-09-17: expiry never disrupts work).
//
// Only CREATE operations are gated when the license is expired, invalid or
// missing altogether (owner ruling 2026-12-18: no key = unlicensed; the
// Community key is free), and Business features need a key that includes
// them. Everything already configured keeps working:
// proxying, SSO/SCIM sync, guardrails, quotas, HA, reports. Edits and deletes
// are never gated. The error is a 402 so clients and the SPA can tell it apart
// from an authorization failure and route the admin to Administration → Settings → License & updates.

// CodeLicenseRequired is returned when creation is blocked by license state.
const CodeLicenseRequired = "license.required"

// CodeFeatureNotLicensed is returned when enabling a gated feature the current
// edition does not include.
const CodeFeatureNotLicensed = "license.feature_not_licensed"

// CodeNodeLimit is returned (503) by a replica outside the licensed node
// count once its surge allowance has run out.
const CodeNodeLimit = "license.node_limit"

// ErrLicenseRequired reports that creation is blocked until a valid key is
// installed. what names the thing being created ("upstream", "token"…).
func ErrLicenseRequired(what string) *APIError {
	return newError(http.StatusPaymentRequired, CodeLicenseRequired, "license_error",
		"Creating a new "+what+" requires a valid license. Everything already configured keeps running. Install or renew the key under Administration → Settings → License & updates (https://janusedge.com/portal).")
}

// ErrNoLicenseKey reports that creation is blocked because no license key is
// installed at all.
func ErrNoLicenseKey(what string) *APIError {
	return newError(http.StatusPaymentRequired, CodeLicenseRequired, "license_error",
		"Creating a new "+what+" requires a license key, and this Janus gateway has none installed. The Community key is free: get one at "+license.CommunityKeyURL+" and install it under Administration → Settings → License & updates. Everything already configured keeps running.")
}

// ErrNodeLimit is the 503 a replica outside the licensed node count answers
// with once its surge allowance has run out.
func ErrNodeLimit(message string) *APIError {
	return newError(http.StatusServiceUnavailable, CodeNodeLimit, "license_error", message)
}

// licenseRequired is the creation refusal for the current state: the
// no-key wording when nothing is installed, the renew wording otherwise.
func (s *Server) licenseRequired(st license.State, what string) *APIError {
	if st.Status == license.StatusUnlicensed {
		return ErrNoLicenseKey(what)
	}
	return ErrLicenseRequired(what)
}

// ErrFeatureNotLicensed reports a Business/Enterprise feature the current
// edition does not include.
func ErrFeatureNotLicensed(feature string) *APIError {
	return newError(http.StatusPaymentRequired, CodeFeatureNotLicensed, "license_error",
		"The "+featureLabel(feature)+" feature is not included in the "+"current edition. Upgrade at https://janusedge.com/pricing, then install the new key under Administration → Settings → License & updates.")
}

func featureLabel(f string) string {
	switch f {
	case "chat_access":
		return "restricting who may use Janus Chat"
	case "scim":
		return "SCIM provisioning"
	case "ldap":
		return "LDAP"
	case "multi_oidc":
		return "multiple identity providers"
	case "ha":
		return "high availability"
	case "guardrails_enforce":
		return "guardrail enforcement"
	case "reports_scheduled":
		return "scheduled reports"
	case "captures":
		return "troubleshooting captures"
	case "audit_export":
		return "audit export"
	case "model_fallbacks":
		return "model fallbacks"
	case "email_alerts":
		return "email alerting"
	case "load_balancing":
		return "load-balanced model pools"
	case "fips_edition":
		return "Janus FIPS edition"
	case "stig_profile":
		return "STIG configuration profile"
	}
	return strings.ReplaceAll(f, "_", " ")
}

// licenseState returns the current snapshot; a nil manager has no key, so it
// is unlicensed (the test harness installs a Community key).
func (s *Server) licenseState() license.State {
	if s.License == nil {
		return license.State{Edition: license.EditionCommunity, Status: license.StatusUnlicensed,
			Seats: license.CommunitySeats, Nodes: license.CommunityNodes, Features: []string{}}
	}
	return s.License.State()
}

// gateCreate wraps a create handler: when the license is restricted the
// request is refused with 402 before any store work.
func (s *Server) gateCreate(what string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if st := s.licenseState(); st.Restricted() {
			WriteError(w, r, s.licenseRequired(st, what))
			return
		}
		next(w, r)
	}
}

// gateFeature wraps a handler that enables a gated feature: refused with 402
// when the feature is not licensed OR the license is restricted. Handlers that
// both create and enable call requireFeature inline instead so an edit that
// leaves the feature untouched still passes.
func (s *Server) gateFeature(feature string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.requireFeature(feature); err != nil {
			WriteError(w, r, err)
			return
		}
		next(w, r)
	}
}

// requireFeature is the inline form for handlers that need to check only when
// a request actually turns a feature on.
// featureRuns reports whether something already configured under a
// Business feature keeps running: the key includes the feature, even past
// its grace period (the ruling above). Creating and enabling stay behind
// requireFeature. A key that fails verification includes nothing.
func (s *Server) featureRuns(feature string) bool {
	return s.licenseState().Has(feature)
}

func (s *Server) requireFeature(feature string) error {
	st := s.licenseState()
	if st.Status == license.StatusUnlicensed {
		return ErrNoLicenseKey(featureLabel(feature))
	}
	if !st.Has(feature) {
		return ErrFeatureNotLicensed(feature)
	}
	if st.Restricted() {
		return ErrLicenseRequired(featureLabel(feature))
	}
	return nil
}

// nodeLimitGuard refuses traffic on a replica outside the licensed node
// count once its surge allowance is over (license.NodeGate). Probes, sign-in,
// the session document and the license page and API stay open so an
// administrator can see why and install a key with more nodes; the SPA shell
// (static assets) is served too. Metrics live on their own listener.
func (s *Server) nodeLimitGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Nodes.Refusing() && nodeLimitApplies(r.URL.Path) {
			WriteError(w, r, ErrNodeLimit(s.Nodes.Message()))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// nodeLimitApplies reports whether a refusing replica must refuse path:
// every proxy surface, SCIM and the application API, except what an
// administrator needs to see and fix the node limit.
func nodeLimitApplies(path string) bool {
	switch {
	case path == "/api/v1/me", path == "/api/v1/config", path == clientProbePath,
		path == "/api/v1/admin/system/license", strings.HasPrefix(path, "/api/v1/admin/system/license/"):
		return false
	case strings.HasPrefix(path, "/api/"), strings.HasPrefix(path, "/v1/"), path == "/v1",
		strings.HasPrefix(path, "/v1beta/"), strings.HasPrefix(path, "/v1alpha/"), strings.HasPrefix(path, "/scim/"):
		return true
	}
	return false
}
