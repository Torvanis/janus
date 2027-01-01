package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/fipsmode"
	"github.com/torvanis/janus/internal/stigprofile"
	"github.com/torvanis/janus/internal/store"
)

// LDAP directory sign-in (Business: ldap). The login form is the same one
// local accounts use: the password is tried against the local credential
// first, then against the directory. Directory users are provisioned
// just-in-time with auth_provider_id "ldap:id:<permanent id>", or "ldap:<dn>"
// when the directory gives no id (store.DirectorySubject), and go through
// completeSignInWith so the directory's admin groups apply.

func (s *Server) directoryConfig(r *http.Request) (*store.Directory, auth.LDAPConfig, bool) {
	if !s.featureRuns("ldap") {
		return nil, auth.LDAPConfig{}, false
	}
	d, err := s.Store.Directory(r.Context())
	if err != nil || !d.Enabled {
		return nil, auth.LDAPConfig{}, false
	}
	pw, err := d.BindPassword(s.Cipher)
	if err != nil {
		s.Logger.WarnContext(r.Context(), "directory bind password unreadable", "error", err.Error())
		return nil, auth.LDAPConfig{}, false
	}
	return d, toLDAPConfig(d, pw), true
}

func toLDAPConfig(d *store.Directory, bindPassword string) auth.LDAPConfig {
	return auth.LDAPConfig{
		URL: d.URL, StartTLS: d.StartTLS, SkipVerify: d.SkipVerify, BindDN: d.BindDN, BindPassword: bindPassword,
		BaseDN: d.BaseDN, UserFilter: d.UserFilter, EmailAttr: d.EmailAttr, NameAttr: d.NameAttr,
		GroupsAttr: d.GroupsAttr, GroupFilter: d.GroupFilter, GroupNameAttr: d.GroupNameAttr, Timeout: 8 * time.Second,
	}
}

// tryDirectoryLogin is called by handleLocalLogin after the local check
// failed with bad credentials. Returns handled=true when it wrote a response.
func (s *Server) tryDirectoryLogin(w http.ResponseWriter, r *http.Request, login, password, redirectTo string) bool {
	d, cfg, ok := s.directoryConfig(r)
	if !ok {
		return false
	}
	lu, err := cfg.Authenticate(r.Context(), login, password)
	switch {
	case errors.Is(err, auth.ErrLDAPBadCredentials):
		return false // fall through to the generic 401
	case errors.Is(err, auth.ErrLDAPUnavailable):
		s.Logger.ErrorContext(r.Context(), "directory unavailable", "error", err.Error())
		WriteError(w, r, newError(http.StatusServiceUnavailable, "directory_unavailable", "auth_error", "The directory could not be reached. Try again, or sign in with a Janus account."))
		return true
	case err != nil:
		s.Logger.ErrorContext(r.Context(), "directory sign-in failed", "error", err.Error())
		WriteError(w, r, ErrInternal())
		return true
	}
	if lu.Email == "" {
		WriteError(w, r, newError(http.StatusForbidden, "sign_in_refused", "auth_error", "Your directory account has no email address; ask an administrator to set one."))
		return true
	}
	dn := strings.ToLower(lu.DN)
	subject, err := s.Store.DirectorySubject(r.Context(), lu.ID, dn, lu.Email)
	if err != nil {
		WriteError(w, r, err)
		return true
	}
	identity := &auth.Identity{Subject: subject, Provider: store.SCIMProviderLDAP, DN: dn, Email: lu.Email, EmailVerified: true, Name: lu.Name, Groups: lu.Groups}
	rec := &redirectRecorder{header: http.Header{}}
	s.completeSignInWith(rec, r, identity, safeRedirect(redirectTo), d.AdminGroups)
	for _, c := range rec.cookies {
		http.SetCookie(w, c)
	}
	if loc := rec.header.Get("Location"); strings.HasPrefix(loc, "/auth/login?error=") {
		WriteError(w, r, newError(http.StatusForbidden, "sign_in_refused", "auth_error", unescapeQuery(loc[len("/auth/login?error="):])))
		return true
	}
	// Failures were counted under the name as typed, which can be a short one.
	_ = s.Store.ClearSignInFailures(r.Context(), login)
	WriteJSON(w, http.StatusOK, map[string]any{"signed_in": true, "redirect_to": safeRedirect(redirectTo)})
	return true
}

// ---- admin ----

type directoryBody struct {
	URL           string   `json:"url"`
	StartTLS      bool     `json:"start_tls"`
	SkipVerify    bool     `json:"skip_verify"`
	BindDN        string   `json:"bind_dn"`
	BindPassword  string   `json:"bind_password"`
	BaseDN        string   `json:"base_dn"`
	UserFilter    string   `json:"user_filter"`
	EmailAttr     string   `json:"email_attr"`
	NameAttr      string   `json:"name_attr"`
	GroupsAttr    string   `json:"groups_attr"`
	GroupFilter   string   `json:"group_filter"`
	GroupNameAttr string   `json:"group_name_attr"`
	AdminGroups   []string `json:"admin_groups"`
	DefaultDomain string   `json:"default_domain"`
	WindowsDomain *string  `json:"windows_domain"`
	Enabled       *bool    `json:"enabled"`
}

// storedDirectoryBody is what a save or a test starts from: an optional field
// the caller leaves out keeps its stored value instead of falling back to the
// default. An explicit "", [] or false still applies. url and base_dn stay
// required, and a blank bind_password keeps the stored one.
func storedDirectoryBody(d *store.Directory) directoryBody {
	if d == nil {
		return directoryBody{}
	}
	enabled := d.Enabled
	return directoryBody{
		StartTLS: d.StartTLS, SkipVerify: d.SkipVerify, BindDN: d.BindDN, UserFilter: d.UserFilter, EmailAttr: d.EmailAttr,
		NameAttr: d.NameAttr, GroupsAttr: d.GroupsAttr, GroupFilter: d.GroupFilter, GroupNameAttr: d.GroupNameAttr,
		AdminGroups: slices.Clone(d.AdminGroups), DefaultDomain: d.DefaultDomain, Enabled: &enabled,
	}
}

// keepWindowsDomain fills in the stored Windows name when the caller left it
// out. It means nothing without a default domain, so clearing that drops it.
func (b *directoryBody) keepWindowsDomain(d *store.Directory) {
	if b.WindowsDomain == nil && d != nil && strings.TrimSpace(b.DefaultDomain) != "" {
		b.WindowsDomain = &d.WindowsDomain
	}
}

// domainPattern is a DNS-style UPN/email suffix: corp.example.com, or a
// single label for labs. A backslash form never fits: LDAP filters cannot
// match "CORP\name", while name@corp.example.com matches userPrincipalName
// or mail.
var domainPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// normalizeDefaultDomain lowercases and strips a leading "@"; "" is allowed.
func normalizeDefaultDomain(v string) (string, *APIError) {
	d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(v), "@"))
	if d == "" {
		return "", nil
	}
	if len(d) > 253 || !domainPattern.MatchString(d) {
		return "", ErrInvalidRequest(`default_domain must be a domain such as corp.example.com: letters, digits, hyphens and dots, with no @ or \`)
	}
	return d, nil
}

// windowsDomainPattern is a NetBIOS domain name as Windows accepts it in
// DOMAIN\name sign-ins, kept to the plain characters: 1-15 letters, digits,
// hyphens and underscores.
var windowsDomainPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,15}$`)

// normalizeWindowsDomain upper-cases; "" is allowed (derived from the
// default domain at sign-in). It needs a default domain to map onto.
func normalizeWindowsDomain(v, defaultDomain string) (string, *APIError) {
	w := strings.ToUpper(strings.TrimSpace(v))
	if w == "" {
		return "", nil
	}
	if !windowsDomainPattern.MatchString(w) {
		return "", ErrInvalidRequest("windows_domain must be 1 to 15 letters, digits, hyphens or underscores, such as CORP")
	}
	if defaultDomain == "" {
		return "", ErrInvalidRequest(`windows_domain needs a default_domain: CORP\name signs in as name@<default_domain>`)
	}
	return w, nil
}

// qualifyLogin turns a name typed on the sign-in form into the full name in
// the directory's default domain, so "ada" and "CORP\ada" are handled
// exactly like "ada@corp.example.com" from the first check on (lockout,
// local password, directory, audit). A DOMAIN\name this directory does not
// answer for returns auth.ErrLoginDomain; the caller fails it like a wrong
// password.
func (s *Server) qualifyLogin(r *http.Request, login string) (string, error) {
	d, _, ok := s.directoryConfig(r)
	if !ok {
		return login, nil
	}
	return auth.QualifyLogin(login, d.DefaultDomain, d.WindowsDomain)
}

// signInNameHints tells the sign-in form whether directory user names are
// accepted and which domain a short name uses.
func (s *Server) signInNameHints(r *http.Request, body map[string]any) map[string]any {
	d, _, ok := s.directoryConfig(r)
	body["directory_sign_in"] = ok
	if ok && d.DefaultDomain != "" {
		body["default_domain"] = d.DefaultDomain
		body["windows_domain"] = auth.WindowsDomain(d.DefaultDomain, d.WindowsDomain)
	}
	return body
}

func (b directoryBody) validate() (store.Directory, *APIError) {
	u, err := url.Parse(strings.TrimSpace(b.URL))
	if err != nil || (u.Scheme != "ldap" && u.Scheme != "ldaps") || u.Host == "" {
		return store.Directory{}, ErrInvalidRequest("url must be ldap://host:389 or ldaps://host:636")
	}
	if strings.TrimSpace(b.BaseDN) == "" {
		return store.Directory{}, ErrInvalidRequest("base_dn is required")
	}
	if f := strings.TrimSpace(b.UserFilter); f != "" && !strings.Contains(f, "{login}") {
		return store.Directory{}, ErrInvalidRequest("user_filter must contain {login}")
	}
	if b.GroupsAttr == "" && strings.TrimSpace(b.GroupFilter) != "" && !strings.Contains(b.GroupFilter, "{dn}") {
		return store.Directory{}, ErrInvalidRequest("group_filter must contain {dn}")
	}
	if b.SkipVerify && !stigprofile.Allowed(fipsmode.FeatureLDAPSkipVerify) {
		return store.Directory{}, ErrInvalidRequest("skip_verify is not available in the Janus FIPS edition or the STIG profile; trust the directory's CA through JANUS_CA_BUNDLE")
	}
	domain, apiErr := normalizeDefaultDomain(b.DefaultDomain)
	if apiErr != nil {
		return store.Directory{}, apiErr
	}
	windows := ""
	if b.WindowsDomain != nil {
		windows, apiErr = normalizeWindowsDomain(*b.WindowsDomain, domain)
	}
	if apiErr != nil {
		return store.Directory{}, apiErr
	}
	enabled := true
	if b.Enabled != nil {
		enabled = *b.Enabled
	}
	return store.Directory{
		URL: u.String(), StartTLS: b.StartTLS, SkipVerify: b.SkipVerify, BindDN: strings.TrimSpace(b.BindDN), BaseDN: strings.TrimSpace(b.BaseDN),
		UserFilter: strings.TrimSpace(b.UserFilter), EmailAttr: strings.TrimSpace(b.EmailAttr), NameAttr: strings.TrimSpace(b.NameAttr),
		GroupsAttr: strings.TrimSpace(b.GroupsAttr), GroupFilter: strings.TrimSpace(b.GroupFilter), GroupNameAttr: strings.TrimSpace(b.GroupNameAttr),
		AdminGroups: b.AdminGroups, DefaultDomain: domain, WindowsDomain: windows, Enabled: enabled,
	}, nil
}

func directoryView(d *store.Directory) map[string]any {
	return map[string]any{
		"url": d.URL, "start_tls": d.StartTLS, "skip_verify": d.SkipVerify, "bind_dn": d.BindDN, "has_bind_password": d.BindPasswordEnc != "",
		"base_dn": d.BaseDN, "user_filter": d.UserFilter, "email_attr": d.EmailAttr, "name_attr": d.NameAttr,
		"groups_attr": d.GroupsAttr, "group_filter": d.GroupFilter, "group_name_attr": d.GroupNameAttr,
		"admin_groups": d.AdminGroups, "default_domain": d.DefaultDomain, "windows_domain": d.WindowsDomain, "enabled": d.Enabled, "updated_at": d.UpdatedAt,
	}
}

// directoryAudit is the directory in the audit log: every setting, and only
// whether there is a bind password.
func directoryAudit(d *store.Directory) map[string]any {
	v := directoryView(d)
	delete(v, "updated_at")
	return v
}

func (s *Server) handleAdminGetDirectory(w http.ResponseWriter, r *http.Request) {
	licensed := s.requireFeature("ldap") == nil
	d, err := s.Store.Directory(r.Context())
	if errors.Is(err, store.ErrNoDirectory) {
		WriteJSON(w, http.StatusOK, map[string]any{"directory": nil, "licensed": licensed})
		return
	}
	if err != nil {
		WriteError(w, r, ErrInternal())
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"directory": directoryView(d), "licensed": licensed})
}

func (s *Server) handleAdminPutDirectory(w http.ResponseWriter, r *http.Request) {
	prev, err := s.Store.Directory(r.Context())
	if err != nil && !errors.Is(err, store.ErrNoDirectory) {
		WriteError(w, r, ErrInternal())
		return
	}
	body := storedDirectoryBody(prev)
	if apiErr := decodeAuthJSON(w, r, &body); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	body.keepWindowsDomain(prev)
	d, apiErr := body.validate()
	if apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	if prev == nil || (d.Enabled && !prev.Enabled) {
		if err := s.requireFeature("ldap"); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	if body.BindPassword == "" && prev != nil && prev.BindPasswordEnc != "" && !sameDestination(prev.URL, d.URL) {
		WriteError(w, r, errSecretNeedsReentry("bind password", "bind_password"))
		return
	}
	saved, err := s.Store.SaveDirectory(r.Context(), s.Cipher, d, body.BindPassword)
	if err != nil {
		WriteError(w, r, ErrInternal())
		return
	}
	var before any
	if prev != nil {
		before = directoryAudit(prev)
	}
	after := directoryAudit(saved)
	after["bind_password_changed"] = body.BindPassword != ""
	s.reevaluateGroupAdmins(r.Context())
	s.audit(r, "directory.update", "directory", "ldap", before, after)
	WriteJSON(w, http.StatusOK, directoryView(saved))
}

func (s *Server) handleAdminDeleteDirectory(w http.ResponseWriter, r *http.Request) {
	prev, err := s.Store.Directory(r.Context())
	if errors.Is(err, store.ErrNoDirectory) {
		WriteError(w, r, ErrNotFoundf("directory"))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := s.Store.DeleteDirectory(r.Context()); err != nil {
		WriteError(w, r, ErrInternal())
		return
	}
	s.reevaluateGroupAdmins(r.Context())
	s.audit(r, "directory.delete", "directory", "ldap", directoryAudit(prev), nil)
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminTestDirectory binds with the candidate settings and, if a
// login is given, resolves that user (DN, email, groups) — no password
// needed, so the admin can verify filters and group mapping before saving.
// A blank bind_password reuses the stored one, like PUT.
func (s *Server) handleAdminTestDirectory(w http.ResponseWriter, r *http.Request) {
	var body struct {
		directoryBody
		Login string `json:"login"`
	}
	// Starts from the stored settings like PUT, so the test runs what a save
	// of the same body would store.
	prev, err := s.Store.Directory(r.Context())
	if err != nil && !errors.Is(err, store.ErrNoDirectory) {
		WriteError(w, r, ErrInternal())
		return
	}
	body.directoryBody = storedDirectoryBody(prev)
	if apiErr := decodeAuthJSON(w, r, &body); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	body.keepWindowsDomain(prev)
	d, apiErr := body.directoryBody.validate()
	if apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	pw := body.BindPassword
	if pw == "" && prev != nil {
		if prev.BindPasswordEnc != "" && !sameDestination(prev.URL, d.URL) {
			WriteError(w, r, errSecretNeedsReentry("bind password", "bind_password"))
			return
		}
		pw, _ = prev.BindPassword(s.Cipher)
	}
	// A test makes the gateway connect and bind somewhere: on the record.
	s.audit(r, "directory.test", "directory", "ldap", nil, map[string]any{"url": d.URL, "stored_password": body.BindPassword == ""})
	// The login is searched the way the sign-in form would: a short name or
	// DOMAIN\name gets the candidate default domain. The admin may see why a
	// Windows domain is refused; the sign-in form never says.
	login, qerr := auth.QualifyLogin(body.Login, d.DefaultDomain, d.WindowsDomain)
	if qerr != nil {
		msg := "a DOMAIN\\name login needs a default domain"
		if d.DefaultDomain != "" {
			msg = "the domain in " + login + " is not this directory's Windows domain name (" + auth.WindowsDomain(d.DefaultDomain, d.WindowsDomain) + ")"
		}
		WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "login": login, "error": msg})
		return
	}
	u, err := toLDAPConfig(&d, pw).Lookup(r.Context(), login)
	if err != nil {
		msg := err.Error()
		if errors.Is(err, auth.ErrLDAPBadCredentials) {
			msg = "bind succeeded, but no single user matched user_filter for that login"
		}
		WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "error": msg})
		return
	}
	out := map[string]any{"ok": true}
	if login != "" {
		out["login"] = login
		admin := groupsIntersect(u.Groups, d.AdminGroups)
		out["user"] = map[string]any{"dn": u.DN, "email": u.Email, "name": u.Name, "groups": u.Groups, "would_be_admin": admin}
	}
	WriteJSON(w, http.StatusOK, out)
}
