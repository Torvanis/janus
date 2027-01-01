package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

// auditSystemActor labels audit entries produced by the gateway itself rather
// than a signed-in principal (for example group-driven role changes applied
// during sign-in).
const auditSystemActor = "system"

// auditReasonAdminGroup is the recorded cause for role changes driven by
// JANUS_ADMIN_GROUPS membership evaluation at sign-in.
const auditReasonAdminGroup = "admin_group_membership"

// handleLogin starts the sign-in flow. With an identity provider configured it
// redirects to the provider; in evaluation mode it signs the caller in locally.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	redirectTo := safeRedirect(r.URL.Query().Get("redirect_uri"))

	if s.Config.DevAuth() {
		email := strings.TrimSpace(r.URL.Query().Get("email"))
		if email == "" {
			http.Redirect(w, r, "/auth/signed-out?reason=missing_email", http.StatusFound)
			return
		}
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" {
			name = deriveName(email)
		}
		groups := []string{}
		if g := r.URL.Query().Get("groups"); g != "" {
			groups = strings.Split(g, ",")
		}
		s.completeSignIn(w, withSignInMethod(r, "dev"), auth.DevIdentity(email, name, groups), redirectTo)
		return
	}

	if s.OIDC == nil {
		s.renderLoginError(w, r, "Sign-in is not configured. Set JANUS_OIDC_PROVIDER_URL, JANUS_OIDC_CLIENT_ID, and JANUS_OIDC_CLIENT_SECRET.")
		return
	}
	if !s.requireConsent(w, r) {
		return
	}
	target, err := s.OIDC.AuthCodeURL(r.Context(), redirectTo)
	if err != nil {
		s.providerSignInError(w, r, "", err)
		return
	}
	s.bindLoginToBrowser(w, target)
	http.Redirect(w, r, target, http.StatusFound)
}

// handleCallback completes the OIDC exchange and establishes a session.
func (s *Server) handleCallback(w http.ResponseWriter, r *http.Request) {
	if s.OIDC == nil {
		s.renderLoginError(w, r, "Sign-in is not configured.")
		return
	}
	if errParam := r.URL.Query().Get("error"); errParam != "" {
		detail := r.URL.Query().Get("error_description")
		if detail == "" {
			detail = errParam
		}
		s.renderLoginError(w, r, "Your identity provider refused the sign-in: "+detail)
		return
	}
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	if code == "" || state == "" {
		s.renderLoginError(w, r, "The sign-in response was incomplete. Start again from the sign-in page.")
		return
	}
	if !s.loginStartedHere(w, r, state) {
		s.authAudit(r, "sign_in_failed", nil, "", store.AuditFailure, map[string]any{"reason": "not_started_in_this_browser", "method": "oidc"})
		s.renderLoginError(w, r, loginNotStartedHere)
		return
	}
	identity, redirectTo, err := s.OIDC.Exchange(r.Context(), code, state)
	if err != nil {
		s.providerSignInError(w, r, "", err)
		return
	}
	s.completeSignIn(w, r, identity, redirectTo)
}

// completeSignIn applies the first-login/every-login contract and starts a session.
func (s *Server) completeSignIn(w http.ResponseWriter, r *http.Request, identity *auth.Identity, redirectTo string) {
	s.completeSignInWith(w, r, identity, redirectTo, nil)
}

// completeSignInWith is completeSignIn plus per-provider admin groups (from
// an admin-configured OIDC provider), OR-ed with the global ones.
func (s *Server) completeSignInWith(w http.ResponseWriter, r *http.Request, identity *auth.Identity, redirectTo string, providerAdminGroups []string) {
	ctx := r.Context()
	method := signInMethod(ctx)
	// The notice and consent banner must be acknowledged before any
	// sign-in completes, whatever the method (STIG APSC-DV-000520/530).
	if !s.consentGiven(r) {
		s.authAudit(r, "sign_in_failed", nil, strings.ToLower(identity.Email), store.AuditFailure, map[string]any{"reason": "banner_not_acknowledged", "method": method})
		s.renderLoginError(w, r, "Read and acknowledge the notice on the sign-in page, then sign in again.")
		return
	}
	// Administrator capability composes from three independent sources (OR):
	// the bootstrap email list (sticky role promotion), an explicit grant from
	// the admin UI (sticky role), and IdP admin-group membership (re-evaluated
	// on every sign-in). The dev-auth `groups` query parameter flows through
	// identity.Groups, so evaluation deployments follow the same rules.
	// The list names addresses, so it only holds for an address that is the
	// person's own. When a provider does not say, the main one is trusted.
	bootstrap := s.isBootstrapAdmin(identity.Email) && !identity.EmailRefuted && (identity.EmailVerified || identity.Provider == "")
	groupAdmin := s.isAdminGroupMember(ctx, identity.Groups) || groupsIntersect(identity.Groups, providerAdminGroups)

	// Preserve existing immutable subject bindings. Only a genuinely unknown
	// subject may claim a directory identity before just-in-time provisioning.
	before, err := s.Store.UserByAuthID(ctx, identity.Subject)
	if errors.Is(err, store.ErrNotFound) {
		before, err = s.Store.ClaimSCIMIdentity(ctx, identity.Provider, identity.Subject, identity.Email, identity.EmailVerified, identity.DN)
		if errors.Is(err, store.ErrNotFound) {
			err = nil // No directory match: ordinary first-login provisioning.
		}
	}
	if err != nil {
		s.Logger.ErrorContext(ctx, "link directory identity on sign-in", "error", err.Error())
		s.renderLoginError(w, r, "Your account could not be linked to your directory identity. Contact a Janus administrator to check your directory account and verified email, then try again.")
		return
	}
	if before != nil && !before.IsActive {
		s.renderLoginError(w, r, "Your account has been disabled. Contact a Janus administrator to restore access.")
		return
	}

	// Seat limit (RULING): a NEW user cannot complete first sign-in when the
	// licensed seat count is already used; existing users are never affected.
	// "New" includes an account pre-provisioned by an admin, SCIM or the
	// directory that has never signed in: such rows hold no seat until their
	// first sign-in, so that is where the seat is checked.
	// Administrators take seats like everyone else (owner ruling 2026-12-18):
	// admin-group members and pre-provisioned admins are checked too. Only
	// the bootstrap admin (JANUS_BOOTSTRAP_ADMIN_EMAILS, or the first-run
	// setup administrator) always gets in, so someone can fix the license.
	firstSignIn := before == nil || before.LastLoginAt.IsZero()
	if firstSignIn && !bootstrap && !firstRunSetup(ctx) {
		seatErr := error(nil)
		if before == nil {
			seatErr = s.checkSeatAvailable(ctx)
		} else {
			seatErr = s.checkSeatAvailableFor(ctx, before.ID)
		}
		if err := seatErr; err != nil {
			s.Logger.WarnContext(ctx, "seat limit reached; first sign-in refused", "email", identity.Email)
			s.renderLoginError(w, r, err.Error())
			return
		}
	}

	var user *store.User
	created := false
	if identity.GroupsUnknown && before != nil {
		user, err = s.Store.RecordSignIn(ctx, before.ID, bootstrap)
	} else {
		user, created, err = s.Store.UpsertUserFromIdentity(ctx, identity.Subject, identity.Email, identity.Name, bootstrap, groupAdmin)
	}
	if err != nil {
		s.Logger.ErrorContext(ctx, "provision user on sign-in", "error", err.Error())
		s.renderLoginError(w, r, "Your account could not be prepared. Contact a Janus administrator.")
		return
	}
	if !user.IsActive {
		s.renderLoginError(w, r, "Your account has been disabled. Contact a Janus administrator to restore access.")
		return
	}
	if user.IsAdmin() && method != "smart_card" && method != "dev" && s.Store.SecurityPolicy(ctx).SmartCard.Enabled && s.Store.SecurityPolicy(ctx).SmartCard.RequireForAdmins {
		s.authAudit(r, "sign_in_failed", user, "", store.AuditFailure, map[string]any{"reason": "smart_card_required", "method": method})
		s.renderLoginError(w, r, "Administrators must sign in with a smart card (CAC/PIV).")
		return
	}
	// IdP groups are replaced wholesale on every sign-in that carries them;
	// in-app groups are left untouched so admin-curated membership survives.
	if !identity.GroupsUnknown {
		covered := s.childCoveredNow(ctx)
		if err := s.Store.ReplaceIDPGroupsForUser(ctx, user.ID, identity.Groups); err != nil {
			s.Logger.ErrorContext(ctx, "synchronize identity-provider groups", "error", err.Error())
			s.renderLoginError(w, r, "Your directory groups could not be synchronized. Try signing in again; if this continues, contact a Janus administrator.")
			return
		}
		s.childCoverageLost(ctx, covered, "their sign-in groups from the identity provider changed")
	}
	switch {
	case created:
		// First login: one entry records the account and the capability it
		// arrived with, including a first-login group promotion.
		if err := s.appendAudit(ctx, &store.AuditEntry{
			ActorUserID: user.ID, ActorLabel: user.Email, Action: "user_created",
			ResourceType: "user", ResourceID: user.ID,
			NewValue: encodeAuditValue(map[string]any{
				"email": user.Email, "role": effectiveRole(user), "admin_via_group": user.AdminViaGroup,
			}),
		}); err != nil {
			s.Logger.ErrorContext(ctx, "audit user creation", "error", err.Error())
		}
	case before != nil && before.AdminViaGroup != user.AdminViaGroup && before.IsAdmin() != user.IsAdmin():
		// The group signal flipped AND it changed what the user can actually
		// do (an explicit role=admin grant or a bootstrap promotion absorbs
		// the flip without any capability change — no entry then).
		if err := s.appendAudit(ctx, &store.AuditEntry{
			ActorUserID: auditSystemActor, ActorLabel: auditSystemActor,
			Action: "user_role_changed", ResourceType: "user", ResourceID: user.ID,
			OldValue: encodeAuditValue(map[string]any{"role": effectiveRole(before)}),
			NewValue: encodeAuditValue(map[string]any{"role": effectiveRole(user), "reason": auditReasonAdminGroup}),
		}); err != nil {
			s.Logger.ErrorContext(ctx, "audit group-driven role change", "error", err.Error())
		}
	}
	session, err := s.Sessions.Create(ctx, user.ID)
	if err != nil {
		s.renderLoginError(w, r, "Your session could not be created. Try again.")
		return
	}
	auth.SetSessionCookies(w, session, s.Config.CookieSecure, s.Config.SessionTTL)
	clearConsent(w, s.Config.CookieSecure)
	_ = s.Store.ClearSignInFailures(ctx, user.Email)
	detail := map[string]any{"method": method, "session": sessionRef(session.ID), "user_agent": truncate(r.UserAgent(), 200)}
	for k, v := range cardDetail(ctx) {
		detail[k] = v
	}
	if n, err := s.Sessions.Count(ctx, user.ID); err == nil && n > 1 {
		// STIG APSC-DV-000830: concurrent sign-ins are recorded.
		detail["concurrent_sessions"] = n
	}
	s.authAudit(r, "sign_in", user, "", store.AuditSuccess, detail)
	s.enforceSessionCap(r, user, session.ID)
	http.Redirect(w, r, safeRedirect(redirectTo), http.StatusFound)
}

// sessionRef is a non-secret reference to a session for audit records: the
// first characters of the SHA-256 of its id (the id itself is a credential).
func sessionRef(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:6])
}

// accountIdentity is the identity of someone who proved who they are to Janus
// itself (a password, a smart card) and has an account already. Whether the
// address is really theirs is known for an account made here; for one that came
// from a sign-in provider only the provider can say, and it was not asked.
func accountIdentity(u *store.User) *auth.Identity {
	here := strings.HasPrefix(u.AuthID, store.LocalAuthPrefix) || strings.HasPrefix(u.AuthID, "scim:") || strings.HasPrefix(u.AuthID, cardSubjectPrefix)
	return &auth.Identity{Subject: u.AuthID, Email: u.Email, EmailVerified: here, EmailRefuted: !here, Name: u.Name, GroupsUnknown: true}
}

// breakGlass is what directory sync gets to know the break-glass
// administrators by. An address on the list counts under the sign-in's own
// rule. For an account of a sign-in provider only the provider can say that the
// address is the person's, which it did if the account became an administrator.
func (s *Server) breakGlass() *store.BreakGlass {
	return &store.BreakGlass{Listed: func(u *store.User) bool {
		return s.isBootstrapAdmin(u.Email) && (accountIdentity(u).EmailVerified || u.Role == store.RoleAdmin)
	}}
}

func (s *Server) isBootstrapAdmin(email string) bool {
	target := strings.ToLower(strings.TrimSpace(email))
	for _, candidate := range s.Config.BootstrapAdminEmails {
		if candidate == target {
			return true
		}
	}
	return false
}

// isAdminGroupMember reports whether any of the identity's groups grants admin.
//
// Two sources are unioned: JANUS_ADMIN_GROUPS (environment, the failsafe path
// that survives any database change) and the admin_group table (managed from
// the UI by an administrator, so a group can be added without a redeploy).
// Config.AdminGroups is trimmed and lowercased at load time and stored group
// names are lowercased on write, so the comparison is case-insensitive on both
// sides. Both empty means group-based promotion is inert and sign-in behaves
// exactly as it did before the mechanism existed.
//
// A store failure is treated as "no group match" rather than failing the
// sign-in: losing the ability to read one optional promotion source must not
// lock every user out. The bootstrap list and explicit per-user grants are
// unaffected either way.
func (s *Server) isAdminGroupMember(ctx context.Context, groups []string) bool {
	if len(groups) == 0 {
		return false
	}
	stored, err := s.Store.AdminGroupNames(ctx)
	if err != nil {
		s.Logger.WarnContext(ctx, "read admin groups", "error", err.Error())
		stored = nil
	}
	if len(s.Config.AdminGroups) == 0 && len(stored) == 0 {
		return false
	}
	for _, group := range groups {
		name := strings.ToLower(strings.TrimSpace(group))
		if slices.Contains(s.Config.AdminGroups, name) {
			return true
		}
		if _, ok := stored[name]; ok {
			return true
		}
	}
	return false
}

// effectiveRole is the capability the rest of the gateway enforces: the stored
// role, elevated to admin when the sign-in group signal grants it (see
// store.User.IsAdmin). Audit entries record this effective value so a reviewer
// sees what the user could actually do, not just the sticky role column.
func effectiveRole(u *store.User) string {
	if u.IsAdmin() {
		return store.RoleAdmin
	}
	return u.Role
}

// handleLogout ends the current session.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if session := SessionFrom(r.Context()); session != nil {
		if err := s.Sessions.Delete(r.Context(), session.ID); err != nil {
			// The session still works, so say so and keep the cookie: the
			// person can try again.
			s.Logger.WarnContext(r.Context(), "delete session", "error", err.Error())
			WriteError(w, r, newError(http.StatusServiceUnavailable, "sign_out_failed", "auth_error",
				"You are still signed in: Janus could not end your session. Try again in a few seconds."))
			return
		}
		s.authAudit(r, "sign_out", UserFrom(r.Context()), "", store.AuditSuccess, map[string]any{"session": sessionRef(session.ID)})
	}
	auth.ClearSessionCookies(w, s.Config.CookieSecure)
	WriteJSON(w, http.StatusOK, map[string]any{"signed_out": true})
}

// handleAuthHealth reports identity-provider reachability for the sign-in page
// and readiness probes.
func (s *Server) handleAuthHealth(w http.ResponseWriter, r *http.Request) {
	local := s.localAuthEnabled(r)
	setup := s.needsSetup(r)
	if s.Config.DevAuth() {
		WriteJSON(w, http.StatusOK, s.signInNameHints(r, map[string]any{
			"status": "ok", "provider": "Local evaluation sign-in", "dev_auth": true, "local_auth": local, "needs_setup": false,
		}))
		return
	}
	if s.OIDC == nil {
		if local || setup {
			// No IdP, but local accounts (or first-run setup) work: healthy.
			WriteJSON(w, http.StatusOK, s.signInNameHints(r, map[string]any{"status": "ok", "provider": "Janus accounts", "dev_auth": false, "local_auth": true, "needs_setup": setup}))
			return
		}
		WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "unavailable", "provider": s.Config.OIDCProviderURL,
			// Without a provider local accounts are always offered, unless
			// the database cannot say so.
			"detail": "Janus cannot reach its database. Try again in a minute.",
		})
		return
	}
	if !s.OIDC.Healthy(r.Context()) {
		WriteJSON(w, http.StatusServiceUnavailable, s.signInNameHints(r, map[string]any{
			"status": "unavailable", "provider": s.providerLabel(),
			"detail": "The identity provider is not responding.", "local_auth": local, "needs_setup": false,
		}))
		return
	}
	WriteJSON(w, http.StatusOK, s.signInNameHints(r, map[string]any{"status": "ok", "provider": s.providerLabel(), "dev_auth": false, "local_auth": local, "needs_setup": false}))
}

// providerSignInError sends the browser back to the sign-in page after a
// sign-in through an identity provider failed. The detail, which can name
// hosts or carry database text, goes to the log only.
func (s *Server) providerSignInError(w http.ResponseWriter, r *http.Request, provider string, err error) {
	s.Logger.WarnContext(r.Context(), "identity provider sign-in failed", "provider", provider, "error", err.Error())
	message := "Sign-in could not be completed. Start again from the sign-in page; if this continues, ask a Janus administrator to check the Janus log."
	switch {
	case errors.Is(err, auth.ErrStateNotFound):
		message = "The sign-in request has expired or was already used. Start again from the sign-in page."
	case errors.Is(err, auth.ErrProviderUnavailable):
		message = "The identity provider is not responding. Try again in a few minutes."
	}
	s.renderLoginError(w, r, message)
}

// renderLoginError sends the browser back to the sign-in page carrying a
// human-readable reason. No stack traces or provider internals are exposed.
func (s *Server) renderLoginError(w http.ResponseWriter, r *http.Request, message string) {
	http.Redirect(w, r, "/auth/login?error="+url.QueryEscape(message), http.StatusFound)
}

// safeRedirect keeps post-login redirects inside this origin so the sign-in flow
// cannot be used as an open redirect.
func safeRedirect(target string) string {
	if target == "" || !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") {
		return "/dashboard"
	}
	// Browsers read a backslash as a slash, so "/\\host" leaves the site
	// like "//host" does; control characters are dropped by browsers and
	// can hide either. A path on this site has neither.
	for _, c := range target {
		if c == '\\' || c < 0x20 || c == 0x7f {
			return "/dashboard"
		}
	}
	if u, err := url.Parse(target); err != nil || u.Host != "" || u.Scheme != "" {
		return "/dashboard"
	}
	return target
}

func deriveName(email string) string {
	local := email
	if i := strings.Index(email, "@"); i > 0 {
		local = email[:i]
	}
	local = strings.NewReplacer(".", " ", "_", " ", "-", " ").Replace(local)
	words := strings.Fields(local)
	for i, word := range words {
		if word == "" {
			continue
		}
		words[i] = strings.ToUpper(word[:1]) + word[1:]
	}
	if len(words) == 0 {
		return email
	}
	return strings.Join(words, " ")
}

// loadPrincipalContext reads the caller's group and team ids from the
// database; principalContext wraps it with the outage fallback.
func (s *Server) loadPrincipalContext(ctx context.Context, user *store.User) (groupIDs []string, teamIDs []string, err error) {
	groupIDs, err = s.Store.GroupIDsForUser(ctx, user.ID)
	if err != nil {
		return nil, nil, err
	}
	teamID, err := s.selectedTeamID(ctx, user)
	if err != nil {
		return nil, nil, err
	}
	if teamID != "" {
		if err := s.Store.ValidateTeamMember(ctx, teamID, user.ID); err != nil {
			return nil, nil, teamContextError(err)
		}
		teamIDs = []string{teamID}
	}
	return groupIDs, teamIDs, nil
}

func groupsIntersect(have, want []string) bool {
	for _, g := range have {
		for _, w := range want {
			if strings.EqualFold(strings.TrimSpace(g), strings.TrimSpace(w)) {
				return true
			}
		}
	}
	return false
}
