package httpapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/inspectproxy"
	"github.com/torvanis/janus/internal/store"
)

// Inspecting proxy pages: the certificate people install (public), the
// administrator's status and activity report, and a person's own
// "Connect a subscription tool" view. The proxy is configured by the
// environment only, so none of these change anything.

// inspectCAPath is where anyone can download the certificate to install.
const inspectCAPath = "/inspect-proxy/ca.pem"

// inspectActivityWindow is the default reach of the activity report.
const inspectActivityWindow = 30 * 24 * time.Hour

// inspectCAExpiryWarnDays is when the status starts warning about expiry.
const inspectCAExpiryWarnDays = 30

func (s *Server) inspectProxyOn() bool {
	return s.Config != nil && s.Config.InspectProxyAddr != ""
}

// inspectPublicCA reads the certificate files on every call: they are
// small, these pages are rare, and a rotated Secret shows at once.
func (s *Server) inspectPublicCA() (*inspectproxy.PublicCA, error) {
	return inspectproxy.LoadPublicCA(s.Config.InspectProxyCACert, s.Config.InspectProxyCARoot)
}

// handleInspectProxyCA serves the certificate tools must trust. It is a
// public certificate, so no sign-in is needed (people fetch it with curl
// on a fresh laptop). 404 when the proxy is off.
func (s *Server) handleInspectProxyCA(w http.ResponseWriter, r *http.Request) {
	if !s.inspectProxyOn() {
		WriteError(w, r, ErrNotFoundf("The inspecting proxy certificate"))
		return
	}
	ca, err := s.inspectPublicCA()
	if err != nil {
		s.Logger.WarnContext(r.Context(), "read inspecting proxy certificate", "error", err.Error())
		WriteError(w, r, ErrInternal())
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/x-pem-file")
	h.Set("Content-Disposition", `attachment; filename="janus-proxy-ca.pem"`)
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Janus-CA-Kind", ca.Kind)
	h.Set("X-Janus-CA-SHA256", ca.Cert.SHA256)
	if ca.Kind != inspectproxy.CAKindRoot {
		h.Set("Warning", `199 janus "This is the intermediate certificate; Node tools need the root. Ask your administrator to set JANUS_INSPECT_PROXY_CA_ROOT."`)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(ca.PEM)
}

type inspectCAView struct {
	Kind                  string                    `json:"kind"`
	Subject               string                    `json:"subject"`
	Issuer                string                    `json:"issuer"`
	NotAfter              time.Time                 `json:"not_after"`
	SHA256                string                    `json:"sha256"`
	DaysLeft              int                       `json:"days_left"`
	DownloadURL           string                    `json:"download_url"`
	RootConfigured        bool                      `json:"root_configured,omitempty"`
	RootSignsIntermediate bool                      `json:"root_signs_intermediate,omitempty"`
	Intermediate          *inspectproxy.CertSummary `json:"intermediate,omitempty"`
	Warnings              []string                  `json:"warnings,omitempty"`
}

func (s *Server) inspectCAView(ca *inspectproxy.PublicCA, admin bool) *inspectCAView {
	v := &inspectCAView{
		Kind: ca.Kind, Subject: ca.Cert.Subject, Issuer: ca.Cert.Issuer, NotAfter: ca.Cert.NotAfter,
		SHA256: ca.Cert.SHA256, DownloadURL: strings.TrimRight(s.Config.PublicURL, "/") + inspectCAPath,
		DaysLeft: int(time.Until(ca.Cert.NotAfter).Hours() / 24),
	}
	if admin {
		inter := ca.Intermediate
		v.Intermediate = &inter
		v.RootConfigured = ca.RootConfigured
		v.RootSignsIntermediate = ca.RootSignsIntermediate
		v.Warnings = ca.Warnings
		if v.Warnings == nil {
			v.Warnings = []string{}
		}
	}
	return v
}

// handleInspectProxyStatus reports how the proxy is configured: read-only,
// because every setting comes from the environment.
func (s *Server) handleInspectProxyStatus(w http.ResponseWriter, r *http.Request) {
	if !s.inspectProxyOn() {
		WriteJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	body := map[string]any{
		"enabled":             true,
		"listen_addr":         s.Config.InspectProxyAddr,
		"public_addr":         s.Config.InspectProxyPublicAddr,
		"public_url":          s.Config.PublicURL,
		"decrypted_hosts":     s.Config.InspectProxyHosts,
		"unknown_hosts":       s.Config.InspectProxyUnknownHosts,
		"fail_mode":           s.Config.InspectProxyFailMode,
		"expiry_warning_days": inspectCAExpiryWarnDays,
		"ca_download_path":    inspectCAPath,
	}
	if ca, err := s.inspectPublicCA(); err != nil {
		body["ca_error"] = err.Error()
	} else {
		body["ca"] = s.inspectCAView(ca, true)
	}
	WriteJSON(w, http.StatusOK, body)
}

// inspectSince reads ?since= with a 30-day default.
func inspectSince(r *http.Request) (time.Time, error) {
	v := r.URL.Query().Get("since")
	if v == "" {
		return time.Now().UTC().Add(-inspectActivityWindow), nil
	}
	return parseSince(v, time.Now())
}

// handleInspectProxySummary reports the proxy's activity: totals, per
// person, provider and client app, and blocks by reason. Calls are paid
// by the person's vendor seat, so there is no cost, only tokens.
func (s *Server) handleInspectProxySummary(w http.ResponseWriter, r *http.Request) {
	since, err := inspectSince(r)
	if err != nil {
		WriteError(w, r, ErrInvalidRequest(err.Error()).WithParam("since"))
		return
	}
	sum, err := s.Store.SummarizeInspectProxy(r.Context(), since)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"enabled": s.inspectProxyOn(), "summary": sum})
}

// handleInspectProxyEvents lists observed calls, newest first, filtered
// by person (a user id, or service:<id>), provider, client app and
// decision (allow, block, error, or none for calls no check ran on).
func (s *Server) handleInspectProxyEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, err := inspectSince(r)
	if err != nil {
		WriteError(w, r, ErrInvalidRequest(err.Error()).WithParam("since"))
		return
	}
	f := store.InspectProxyFilter{Since: since, Provider: q.Get("provider"), ClientApp: q.Get("client_app")}
	if person := q.Get("person"); person != "" {
		if id, ok := strings.CutPrefix(person, "service:"); ok {
			f.ServiceTokenID = id
		} else {
			f.UserID = person
		}
	}
	switch d := q.Get("decision"); d {
	case "", store.InspectDecisionAllow, store.InspectDecisionBlock, store.InspectDecisionError, "none":
		f.Decision = d
	default:
		WriteError(w, r, ErrInvalidRequest("decision must be allow, block, error or none").WithParam("decision"))
		return
	}
	for name, dest := range map[string]*int{"limit": &f.Limit, "offset": &f.Offset} {
		if v := q.Get(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				WriteError(w, r, ErrInvalidRequest(name+" must be a whole number").WithParam(name))
				return
			}
			*dest = n
		}
	}
	events, total, err := s.Store.FilterInspectProxyEvents(r.Context(), f)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"events": events, "total": total, "limit": f.Limit, "offset": f.Offset})
}

// inspectAccessFor says whether the person may use subscription tools
// through the proxy: "allowed", or the refusal reason the proxy records
// (child_safety wins over a blocking group, as in Access).
func (s *Server) inspectAccessFor(ctx context.Context, userID string) (string, error) {
	child, err := s.childCoveredForAccess(ctx, userID)
	if err != nil {
		return "", err
	}
	if child {
		return inspectReasonChildSafety, nil
	}
	blocked, err := s.Store.SubscriptionToolsBlockedFor(ctx, userID)
	if err != nil {
		return "", err
	}
	if blocked {
		return inspectReasonSubscriptionTools, nil
	}
	return "allowed", nil
}

// inspectRecentLimit is how many of their own calls the connect page shows.
const inspectRecentLimit = 10

// handleMyInspectProxy is what the "Connect a subscription tool" page
// needs: where the proxy is, the certificate to install, whether this
// person may use it, and their own last calls through it (so they can
// see their tool is going through). It never returns a key.
func (s *Server) handleMyInspectProxy(w http.ResponseWriter, r *http.Request) {
	if !s.inspectProxyOn() {
		WriteJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	user := UserFrom(r.Context())
	access, err := s.inspectAccessFor(r.Context(), user.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	recent, _, err := s.Store.FilterInspectProxyEvents(r.Context(), store.InspectProxyFilter{UserID: user.ID, Limit: inspectRecentLimit})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	body := map[string]any{
		"enabled":     true,
		"public_addr": s.Config.InspectProxyPublicAddr,
		"public_url":  s.Config.PublicURL,
		"proxy_user":  proxyUserName(user.Email),
		"access":      access,
		"recent":      recent,
	}
	if ca, err := s.inspectPublicCA(); err != nil {
		s.Logger.WarnContext(r.Context(), "read inspecting proxy certificate", "error", err.Error())
	} else {
		body["ca"] = s.inspectCAView(ca, false)
	}
	WriteJSON(w, http.StatusOK, body)
}

// proxyUserName is the user name shown in a person's HTTPS_PROXY line.
// The proxy ignores it (the key is the password); it only helps people
// tell their lines apart. Characters that would need URL escaping are
// dropped.
func proxyUserName(email string) string {
	local, _, _ := strings.Cut(strings.ToLower(email), "@")
	var b strings.Builder
	for _, c := range local {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			b.WriteRune(c)
		}
	}
	if b.Len() == 0 {
		return "janus"
	}
	return b.String()
}

func (s *Server) mountInspectProxyAdminRoutes(ar chi.Router) {
	ar.Get("/admin/inspect-proxy/status", s.handleInspectProxyStatus)
	ar.Get("/admin/inspect-proxy/summary", s.handleInspectProxySummary)
	ar.Get("/admin/inspect-proxy/events", s.handleInspectProxyEvents)
}
