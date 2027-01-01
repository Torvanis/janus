package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pquerna/otp"
	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

// Local accounts (email + password, optional TOTP).
//
// Why: trials and small deployments should not need an IdP on day one, and
// JANUS_DEV_AUTH (anyone types any email) was never acceptable outside a
// laptop. Local auth is a real identity source: passwords PBKDF2-HMAC-SHA-512-hashed,
// lockout after repeated failures, TOTP with recovery codes, every event
// audited. It composes with OIDC — an admin with a password is the
// break-glass when the IdP is down.
//
// Flow: POST /auth/local/login {email,password} → session, or 401 with
// `totp_required` + a short-lived pending token → POST /auth/local/totp
// {pending, code} → session. Both feed completeSignIn so seats, roles and
// group rules apply exactly as for SSO.

// clientIP honors X-Forwarded-For only from trusted proxies (same rule as
// the proxy path).
func (s *Server) clientIP(r *http.Request) string { return ClientIP(r, s.Config.TrustedProxies) }

func unescapeQuery(v string) string {
	u, err := url.QueryUnescape(v)
	if err != nil {
		return v
	}
	return u
}

const (
	pendingTTL      = 5 * time.Minute
	totpIssuer      = "Janus Edge"
	loginRatePerMin = 20 // per client IP; the account lockout is the real defense
	// totpRatePerMin bounds second-step guesses against one account from
	// every address together, on this replica. The lockout counter (shared,
	// in the database) is what stops a patient guesser; this slows a fast one.
	totpRatePerMin = 10
)

// pendingLogin remembers a password-verified user awaiting their TOTP code.
// localAuthEnabled: local sign-in is offered when any local account exists
// or when there is no other way in (no IdP, no dev auth) — first-run setup.
func (s *Server) localAuthEnabled(r *http.Request) bool {
	on, _ := s.localAuthState(r)
	return on
}

// localAuthState is localAuthEnabled with the database error, for callers
// that must not take an outage for "off".
func (s *Server) localAuthState(r *http.Request) (bool, error) {
	has, err := s.Store.HasLocalCredentials(r.Context())
	if err != nil {
		return false, err
	}
	if has || (s.OIDC == nil && !s.Config.DevAuth()) {
		return true, nil
	}
	// A configured, enabled, licensed directory also uses the password form.
	_, _, dir := s.directoryConfig(r)
	return dir, nil
}

// signInUnavailable answers 503 when the database could not be read during a
// sign-in: that says nothing about the password or code.
func (s *Server) signInUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	s.Logger.ErrorContext(r.Context(), "sign-in could not be checked", "error", err.Error())
	WriteError(w, r, ErrAuthUnavailable())
}

// needsSetup is true on a fresh install with no way to sign in at all: the
// login page then offers "Create the first administrator".
func (s *Server) needsSetup(r *http.Request) bool {
	if s.OIDC != nil || s.Config.DevAuth() {
		return false
	}
	has, err := s.Store.HasLocalCredentials(r.Context())
	return err == nil && !has
}

func (s *Server) mountLocalAuthRoutes(r chi.Router) {
	r.Get("/auth/local/status", s.handleLocalStatus)
	r.Post("/auth/local/setup", s.handleLocalSetup)
	r.Post("/auth/local/login", s.handleLocalLogin)
	r.Post("/auth/local/totp", s.handleLocalTOTP)
}

func (s *Server) handleLocalStatus(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]any{
		"enabled":         s.localAuthEnabled(r),
		"needs_setup":     s.needsSetup(r),
		"password_policy": s.Store.SecurityPolicy(r.Context()).Passwords,
	})
}

// handleLocalSetup creates the first administrator. Only possible while no
// local account exists and no IdP/dev auth is configured — after that the
// endpoint is a 404 so it can never be used to add an admin later.
func (s *Server) handleLocalSetup(w http.ResponseWriter, r *http.Request) {
	if _, err := s.Store.HasLocalCredentials(r.Context()); err != nil {
		s.signInUnavailable(w, r, err)
		return
	}
	// Stay a 404 (the route must not look usable once an account exists) but
	// say what happened instead of "... was not found."
	complete := newError(http.StatusNotFound, CodeNotFound, "invalid_request_error", "Setup is already complete. Reload the page and sign in.")
	if !s.needsSetup(r) {
		WriteError(w, r, complete)
		return
	}
	var in struct {
		Email    string `json:"email"`
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if apiErr := decodeAuthJSON(w, r, &in); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	u, err := s.Store.CreateFirstAdmin(r.Context(), in.Email, in.Name, in.Password)
	switch {
	case errors.Is(err, store.ErrSetupComplete):
		WriteError(w, r, complete)
		return
	case err != nil && store.IsUnavailableError(err):
		s.signInUnavailable(w, r, err)
		return
	case err != nil:
		WriteError(w, r, ErrInvalidRequest(err.Error()))
		return
	}
	s.Logger.InfoContext(r.Context(), "first administrator created", "email", u.Email)
	_ = s.appendAudit(r.Context(), &store.AuditEntry{ActorUserID: u.ID, ActorLabel: u.Email, Action: "user_created", ResourceType: "user", ResourceID: u.ID,
		NewValue: encodeAuditValue(map[string]any{"email": u.Email, "role": store.RoleAdmin, "source": "local_setup"})})
	// The first-run administrator is a bootstrap admin: it always gets a
	// seat, so the person setting the gateway up can install the license.
	s.finishLocalLogin(w, r.WithContext(context.WithValue(r.Context(), firstRunSetupKey{}, true)), u, "/dashboard")
}

// firstRunSetupKey marks the sign-in that completes first-run setup.
type firstRunSetupKey struct{}

// firstRunSetup reports whether ctx is the first-run setup sign-in.
func firstRunSetup(ctx context.Context) bool {
	v, _ := ctx.Value(firstRunSetupKey{}).(bool)
	return v
}

func (s *Server) handleLocalLogin(w http.ResponseWriter, r *http.Request) {
	if on, err := s.localAuthState(r); err != nil {
		s.signInUnavailable(w, r, err)
		return
	} else if !on {
		WriteError(w, r, newError(http.StatusNotFound, CodeNotFound, "invalid_request_error", "Password sign-in is not enabled."))
		return
	}
	if ok, _ := s.RateLimits.Allow("login:"+s.clientIP(r), loginRatePerMin, time.Now()); !ok {
		WriteError(w, r, newError(http.StatusTooManyRequests, "rate_limited", "auth_error", "Too many sign-in attempts from this address. Wait a minute and try again."))
		return
	}
	var in struct {
		Email      string `json:"email"`
		Password   string `json:"password"`
		RedirectTo string `json:"redirect_to"`
	}
	if apiErr := decodeAuthJSON(w, r, &in); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	r = withSignInMethod(r, "local")
	// A short name ("ada") or Windows name ("CORP\ada") becomes the full name
	// in the directory's default domain before anything else looks at it, so
	// lockout, the local check, the directory search and the audit all see
	// one identity. A Windows name for another domain runs the same checks
	// as typed (no local account has a backslash), skips the directory and
	// fails like a wrong password; only the log and audit say why.
	var qerr error
	in.Email, qerr = s.qualifyLogin(r, in.Email)
	if !s.consentGiven(r) {
		WriteError(w, r, newError(http.StatusForbidden, "banner_required", "auth_error", "Read and acknowledge the notice before signing in."))
		return
	}
	if s.refuseIfLocked(w, r, in.Email) {
		return
	}
	u, _, err := s.Store.CheckPassword(r.Context(), in.Email, in.Password)
	switch {
	case errors.Is(err, store.ErrTOTPRequired):
		tok, perr := auth.NewRandomToken()
		if perr == nil {
			perr = s.Store.PutPendingLogin(r.Context(), tok, u.ID, time.Now().Add(pendingTTL))
		}
		if perr != nil {
			WriteError(w, r, ErrInternal())
			return
		}
		// 200, not 401: no session is issued, and the SPA's error path only
		// understands the error envelope. The body says what happens next.
		WriteJSON(w, http.StatusOK, map[string]any{"signed_in": false, "totp_required": true, "pending": tok})
		return
	case errors.Is(err, store.ErrLocked):
		s.refuseIfLocked(w, r, in.Email)
		return
	case err != nil && !errors.Is(err, store.ErrBadCredentials):
		s.signInUnavailable(w, r, err)
		return
	case err != nil:
		// Not a local account (or wrong password): try the directory if one
		// is configured. A miss there counts one failure for the attempt.
		if qerr != nil {
			s.Logger.InfoContext(r.Context(), "sign-in refused: Windows domain is not this directory's", "login", strings.ToLower(in.Email))
			s.signInFailed(w, withSignInMethod(r, "directory"), in.Email, "unknown_windows_domain")
			return
		}
		if s.tryDirectoryLogin(w, withSignInMethod(r, "directory"), in.Email, in.Password, in.RedirectTo) {
			return
		}
		s.signInFailed(w, r, in.Email, "bad_credentials")
		return
	}
	s.finishLocalLogin(w, r, u, in.RedirectTo)
}

func (s *Server) handleLocalTOTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Pending    string `json:"pending"`
		Code       string `json:"code"`
		RedirectTo string `json:"redirect_to"`
	}
	if apiErr := decodeAuthJSON(w, r, &in); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	code := strings.ReplaceAll(strings.TrimSpace(in.Code), " ", "")
	if ok, _ := s.RateLimits.Allow("login-code:"+s.clientIP(r), loginRatePerMin, time.Now()); !ok {
		WriteError(w, r, newError(http.StatusTooManyRequests, "rate_limited", "auth_error", "Too many sign-in attempts from this address. Wait a minute and try again."))
		return
	}
	userID, ok, terr := s.Store.TakePendingLogin(r.Context(), in.Pending, false)
	if terr != nil {
		s.signInUnavailable(w, r, terr)
		return
	}
	if !ok {
		WriteError(w, r, newError(http.StatusUnauthorized, "pending_expired", "auth_error", "Sign in again to get a new code prompt."))
		return
	}
	// The code step answers to the same lock as the password step: wrong
	// codes count toward it, and a locked account gets no further guesses
	// from a prompt that was issued before the lock.
	pendingUser, perr := s.Store.UserByID(r.Context(), userID)
	if perr != nil && !errors.Is(perr, store.ErrNotFound) {
		s.signInUnavailable(w, r, perr)
		return
	}
	if perr != nil {
		WriteError(w, r, newError(http.StatusUnauthorized, "pending_expired", "auth_error", "Sign in again to get a new code prompt."))
		return
	}
	if s.refuseIfLocked(w, withSignInMethod(r, "local"), pendingUser.Email) {
		return
	}
	if ok, _ := s.RateLimits.Allow("totp:"+userID, totpRatePerMin, time.Now()); !ok {
		WriteError(w, r, newError(http.StatusTooManyRequests, "rate_limited", "auth_error", "Too many codes tried for this account. Wait a minute and try again."))
		return
	}
	valid := false
	unusable := false
	refusal := "That code is not valid."
	secret, alg, err := s.Store.TOTPSecret(r.Context(), s.Cipher, userID)
	if err != nil && store.IsUnavailableError(err) {
		s.signInUnavailable(w, r, err)
		return
	}
	if err == nil && secret != "" {
		unusable = !totpUsable(alg)
		var step int64
		if step, valid = validateTOTP(code, secret, alg); valid {
			// A code signs in once: somebody who saw it typed cannot use it.
			if valid, err = s.Store.UseTOTPStep(r.Context(), userID, step); err != nil {
				s.signInUnavailable(w, r, err)
				return
			}
			if !valid {
				refusal = "That code was already used. Wait for the next one."
			}
		}
	}
	if !valid && len(code) >= 8 {
		// Recovery code path (8 chars, lower-case).
		valid, err = s.Store.UseRecoveryCode(r.Context(), s.Cipher, userID, code)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.signInUnavailable(w, r, err)
			return
		}
		if valid {
			s.Logger.WarnContext(r.Context(), "recovery code used", "user_id", userID)
			_ = s.appendAudit(r.Context(), &store.AuditEntry{ActorUserID: userID, ActorLabel: userID, Action: "user_recovery_code_used", ResourceType: "user", ResourceID: userID})
		}
	}
	if !valid && unusable {
		// FIPS edition, legacy HMAC-SHA-1 enrollment: no authenticator code
		// can pass, so say so instead of "not valid" forever.
		WriteError(w, r, newError(http.StatusUnauthorized, "totp_unsupported", "auth_error", "This account's authenticator uses HMAC-SHA-1, which this Janus installation does not accept (FIPS edition or STIG profile). Sign in with a recovery code and set up two-factor again, or ask an administrator to reset two-factor."))
		return
	}
	if !valid {
		r = withSignInMethod(r, "local")
		if u, err := s.Store.UserByID(r.Context(), userID); err == nil {
			pol := s.Store.SecurityPolicy(r.Context()).Lockout
			if locked, _ := s.Store.RecordSignInFailure(r.Context(), u.Email, pol); locked {
				s.authAudit(r, "account_locked", u, "", store.AuditFailure, map[string]any{"failures": pol.MaxFailures})
			}
			s.authAudit(r, "sign_in_failed", u, "", store.AuditFailure, map[string]any{"reason": "bad_code", "method": "local"})
		}
		WriteError(w, r, newError(http.StatusUnauthorized, "bad_code", "auth_error", refusal))
		return
	}
	_, _, _ = s.Store.TakePendingLogin(r.Context(), in.Pending, true)
	u, err := s.Store.UserByID(r.Context(), userID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// Both steps passed: only now does the failure count start over.
	_ = s.Store.ClearSignInFailures(r.Context(), u.Email)
	s.finishLocalLogin(w, withSignInMethod(r, "local"), u, in.RedirectTo)
}

// finishLocalLogin runs the shared sign-in contract (seats, bootstrap admin,
// audit, session) and answers JSON with where to go next. must_change makes
// the SPA route to the password page first.
func (s *Server) finishLocalLogin(w http.ResponseWriter, r *http.Request, u *store.User, redirectTo string) {
	identity := accountIdentity(u)
	cred, err := s.Store.LocalCredential(r.Context(), u.ID)
	if err != nil {
		s.Logger.ErrorContext(r.Context(), "read credential on sign-in", "error", err.Error())
		WriteError(w, r, ErrAuthUnavailable())
		return
	}
	if cred.MustChange {
		// The session is only good for choosing a new password (see
		// allowedBeforePasswordChange).
		r = r.WithContext(auth.WithPasswordChangeRequired(r.Context()))
	}
	// completeSignIn redirects; for the JSON API we want the outcome instead,
	// so we run it against a recorder and translate.
	rec := &redirectRecorder{header: http.Header{}}
	s.completeSignIn(rec, r, identity, safeRedirect(redirectTo))
	for _, c := range rec.cookies {
		http.SetCookie(w, c)
	}
	if loc := rec.header.Get("Location"); strings.HasPrefix(loc, "/auth/login?error=") {
		msg := loc[len("/auth/login?error="):]
		WriteError(w, r, newError(http.StatusForbidden, "sign_in_refused", "auth_error", unescapeQuery(msg)))
		return
	}
	next := safeRedirect(redirectTo)
	if cred.MustChange {
		next = "/settings?password=change"
		if cred.Expired {
			s.authAudit(r, "password_expired", u, "", store.AuditSuccess, map[string]any{"changed_at": cred.PasswordChangedAt})
		}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"signed_in": true, "redirect_to": next})
}

// allowedBeforePasswordChange lists what a session opened with a temporary or
// expired password may call: what the change-password page needs, and signing
// out (under /auth). Everything else of the API waits for the new password.
func allowedBeforePasswordChange(r *http.Request) bool {
	path := r.URL.Path
	if !strings.HasPrefix(path, "/api/") && !strings.HasPrefix(path, "/v1") {
		return true // the app's own files, the documentation, /auth
	}
	switch r.Method + " " + path {
	case "GET /api/v1/config", "GET /api/v1/me", "GET /api/v1/me/local", "PUT /api/v1/me/local/password":
		return true
	}
	return false
}

func errPasswordChangeRequired() *APIError {
	return newError(http.StatusForbidden, "password_change_required", "auth_error",
		"Your password is temporary or has expired. Choose a new one in Janus before you continue.")
}

// redirectRecorder captures the cookies and Location completeSignIn sets so
// the JSON endpoints can reuse it verbatim.
type redirectRecorder struct {
	header  http.Header
	cookies []*http.Cookie
	status  int
}

func (r *redirectRecorder) Header() http.Header { return r.header }
func (r *redirectRecorder) Write(b []byte) (int, error) {
	return len(b), nil
}
func (r *redirectRecorder) WriteHeader(code int) {
	r.status = code
	// Set-Cookie headers were written into r.header by http.SetCookie.
	resp := http.Response{Header: r.header}
	r.cookies = resp.Cookies()
}

// --- signed-in user: password + TOTP management -----------------------------

func (s *Server) mountLocalAccountRoutes(pr chi.Router) {
	pr.Get("/me/local", s.handleMeLocal)
	pr.Put("/me/local/password", s.browserSessionOnly(s.handleMeSetPassword))
	pr.Post("/me/local/totp/start", s.browserSessionOnly(s.handleMeTOTPStart))
	pr.Post("/me/local/totp/confirm", s.browserSessionOnly(s.handleMeTOTPConfirm))
	pr.Post("/me/local/totp/disable", s.browserSessionOnly(s.handleMeTOTPDisable))
	pr.Get("/me/local/totp/qr.png", s.browserSessionOnly(s.handleMeTOTPQR))
}

// browserSessionOnly refuses a caller that authenticated with an API token.
// A token is a credential for calling models; it must not be able to change
// how its owner signs in (password, second factor), or a leaked token becomes
// a takeover of the account behind it.
func (s *Server) browserSessionOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if SessionFrom(r.Context()) == nil {
			// The refusal is audited as access_denied by the API middleware.
			WriteError(w, r, ErrForbidden("Sign-in settings can only be changed from a signed-in browser session, not with an API token."))
			return
		}
		next(w, r)
	}
}

// handleMeTOTPQR renders the staged (unconfirmed) secret as a QR PNG. The
// secret never appears in a URL: the image is built server-side from the
// caller's own staged enrollment.
func (s *Server) handleMeTOTPQR(w http.ResponseWriter, r *http.Request) {
	u := UserFrom(r.Context())
	cred, err := s.Store.LocalCredential(r.Context(), u.ID)
	if err != nil || cred.TOTPEnabled {
		WriteError(w, r, ErrNotFoundf("pending enrollment"))
		return
	}
	secret, alg, err := s.Store.TOTPSecret(r.Context(), s.Cipher, u.ID)
	if err != nil || secret == "" {
		WriteError(w, r, ErrNotFoundf("pending enrollment"))
		return
	}
	key, err := otp.NewKeyFromURL(totpKeyURL(u.Email, secret, alg))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	img, err := key.Image(200, 200)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_ = png.Encode(w, img)
}

func (s *Server) handleMeLocal(w http.ResponseWriter, r *http.Request) {
	u := UserFrom(r.Context())
	cred, err := s.Store.LocalCredential(r.Context(), u.ID)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSON(w, http.StatusOK, map[string]any{"has_password": false, "totp_enabled": false, "must_change": false, "recovery_codes_left": 0})
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	alg := ""
	if cred.TOTPEnabled {
		_, alg, _ = s.Store.TOTPSecret(r.Context(), s.Cipher, u.ID)
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"has_password": true, "totp_enabled": cred.TOTPEnabled, "must_change": cred.MustChange,
		"recovery_codes_left": cred.RecoveryCodesLeft(),
		// totp_reenroll: the enrollment's algorithm is not usable in this
		// edition (HMAC-SHA-1 on the FIPS edition); the UI asks the user to
		// set two-factor up again.
		"totp_algorithm": alg, "totp_reenroll": cred.TOTPEnabled && !totpUsable(alg),
	})
}

// handleMeSetPassword changes (or adds) the caller's password. The current
// password is required when one exists, unless must_change is set (the admin
// gave a temporary one and the user is being forced through this screen).
func (s *Server) handleMeSetPassword(w http.ResponseWriter, r *http.Request) {
	u := UserFrom(r.Context())
	var in struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if apiErr := decodeAuthJSON(w, r, &in); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	cred, err := s.Store.LocalCredential(r.Context(), u.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, err)
		return
	}
	if cred == nil {
		// An account that signs in through an identity provider gets its
		// first password from an administrator (People, Reset password),
		// never from itself: adding a second way in is an administrative act.
		WriteError(w, r, ErrForbidden("This account has no password. An administrator can add one from People."))
		return
	}
	if !cred.MustChange {
		if !s.confirmPassword(w, r, u, in.Current, "Current password is incorrect.") {
			return
		}
	}
	current := in.Current
	if cred.MustChange {
		current = ""
	}
	if err := s.Store.ChangeOwnPassword(r.Context(), u.ID, current, in.New); err != nil {
		WriteError(w, r, ErrInvalidRequest(err.Error()))
		return
	}
	s.audit(r, "user_password_changed", "user", u.ID, nil, nil)
	// Other sessions are revoked: a password change is the standard response
	// to a suspected compromise.
	_ = s.Sessions.DeleteForUser(r.Context(), u.ID)
	if session, err := s.Sessions.Create(r.Context(), u.ID); err == nil {
		auth.SetSessionCookies(w, session, s.Config.CookieSecure, s.Config.SessionTTL)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"changed": true})
}

// confirmPassword checks the password a signed-in person types to change how
// they sign in, and answers when it does not pass. A wrong one counts toward
// the same lock as the sign-in form and is audited, so an open session is no
// way to guess the password.
func (s *Server) confirmPassword(w http.ResponseWriter, r *http.Request, u *store.User, password, refusal string) bool {
	r = withSignInMethod(r, "local")
	if s.refuseIfLocked(w, r, u.Email) {
		return false
	}
	if password == "" {
		WriteError(w, r, newError(http.StatusForbidden, "bad_credentials", "auth_error", refusal))
		return false
	}
	if ok, _ := s.RateLimits.Allow("password:"+u.ID, totpRatePerMin, time.Now()); !ok {
		WriteError(w, r, newError(http.StatusTooManyRequests, "rate_limited", "auth_error", "Too many passwords tried for this account. Wait a minute and try again."))
		return false
	}
	err := s.Store.CheckOwnPassword(r.Context(), u.ID, password)
	if err == nil {
		return true
	}
	if !errors.Is(err, store.ErrBadCredentials) {
		s.signInUnavailable(w, r, err)
		return false
	}
	if !s.countSignInFailure(r, u.Email, u, "wrong_password_in_session") {
		WriteError(w, r, newError(http.StatusForbidden, "bad_credentials", "auth_error", refusal))
		return false
	}
	_, until := s.Store.SignInLocked(r.Context(), u.Email)
	WriteError(w, r, newError(http.StatusLocked, "locked", "auth_error", store.LockedMessage(until)))
	return false
}

// handleMeTOTPStart stages a new authenticator secret. Staging replaces the
// stored secret, so on an account whose second factor is already on it is the
// same act as turning it off and is held to the same bar: the password, and an
// audit record. Without that, anyone holding a session could drop the second
// factor silently by "starting" enrollment again.
func (s *Server) handleMeTOTPStart(w http.ResponseWriter, r *http.Request) {
	u := UserFrom(r.Context())
	cred, err := s.Store.LocalCredential(r.Context(), u.ID)
	if err != nil {
		WriteError(w, r, ErrInvalidRequest("set a password before enabling two-factor authentication"))
		return
	}
	if cred.TOTPEnabled {
		var in struct {
			Password string `json:"password"`
		}
		// The body is optional for a first enrollment, so a missing or
		// empty one is not an error here; it simply carries no password.
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in)
		if !s.confirmPassword(w, r, u, in.Password, "Two-factor authentication is already on. Enter your password to set it up again.") {
			return
		}
		s.audit(r, "user_totp_disabled", "user", u.ID, nil, map[string]any{"reason": "set up again"})
	}
	key, alg, err := generateTOTPKey(u.Email)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := s.Store.StageTOTP(r.Context(), s.Cipher, u.ID, key.Secret(), alg); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"secret": key.Secret(), "otpauth_url": key.URL(), "issuer": totpIssuer, "account": u.Email, "algorithm": alg})
}

func (s *Server) handleMeTOTPConfirm(w http.ResponseWriter, r *http.Request) {
	u := UserFrom(r.Context())
	var in struct {
		Code string `json:"code"`
	}
	if apiErr := decodeAuthJSON(w, r, &in); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	secret, alg, err := s.Store.TOTPSecret(r.Context(), s.Cipher, u.ID)
	if err != nil || secret == "" {
		WriteError(w, r, ErrInvalidRequest("start enrollment first"))
		return
	}
	if !totpUsable(alg) {
		WriteError(w, r, ErrInvalidRequest("this enrollment uses HMAC-SHA-1, which this Janus installation does not accept (FIPS edition or STIG profile); start enrollment again"))
		return
	}
	if _, ok := validateTOTP(strings.ReplaceAll(strings.TrimSpace(in.Code), " ", ""), secret, alg); !ok {
		WriteError(w, r, newError(http.StatusBadRequest, "bad_code", "auth_error", "That code is not valid. Check the time on your device and try the next code."))
		return
	}
	codes, err := s.Store.ConfirmTOTP(r.Context(), s.Cipher, u.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	s.audit(r, "user_totp_enabled", "user", u.ID, nil, nil)
	WriteJSON(w, http.StatusOK, map[string]any{"enabled": true, "recovery_codes": codes})
}

func (s *Server) handleMeTOTPDisable(w http.ResponseWriter, r *http.Request) {
	u := UserFrom(r.Context())
	var in struct {
		Password string `json:"password"`
	}
	if apiErr := decodeAuthJSON(w, r, &in); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	if !s.confirmPassword(w, r, u, in.Password, "Password is incorrect.") {
		return
	}
	err := s.Store.DisableTOTP(r.Context(), u.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, err)
		return
	}
	if err == nil { // there was one to remove
		s.audit(r, "user_totp_disabled", "user", u.ID, nil, nil)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"enabled": false})
}

// --- admin: create local users, reset passwords ------------------------------

func (s *Server) mountAdminLocalAuthRoutes(ar chi.Router) {
	ar.Post("/admin/users/local", s.gateCreate("user", s.handleAdminCreateLocalUser))
	ar.Post("/admin/users/{id}/password", s.handleAdminResetPassword)
	ar.Delete("/admin/users/{id}/totp", s.handleAdminResetTOTP)

	// Admin-configured OIDC providers. Listing is always allowed (the card
	// shows the upsell); creating and testing need multi_oidc, and so does
	// turning a provider on. Other edits (a new client secret, turning it off)
	// and deleting are never gated, so what runs can be kept running or removed
	// after a downgrade or an expiry.
	ar.Get("/admin/identity-providers", s.handleAdminListIdentityProviders)
	ar.Post("/admin/identity-providers", s.gateFeature("multi_oidc", s.handleAdminCreateIdentityProvider))
	ar.Post("/admin/identity-providers/test", s.gateFeature("multi_oidc", s.handleAdminTestIdentityProvider))
	ar.Put("/admin/identity-providers/{id}", s.handleAdminUpdateIdentityProvider)
	ar.Delete("/admin/identity-providers/{id}", s.handleAdminDeleteIdentityProvider)

	// LDAP directory (Business: ldap). GET always answers so the card can upsell;
	// PUT needs ldap only to connect or turn on a directory; DELETE is never
	// gated, so the directory can be removed after a downgrade.
	ar.Get("/admin/directory", s.handleAdminGetDirectory)
	ar.Put("/admin/directory", s.handleAdminPutDirectory)
	ar.Delete("/admin/directory", s.handleAdminDeleteDirectory)
	ar.Post("/admin/directory/test", s.gateFeature("ldap", s.handleAdminTestDirectory))
}

func (s *Server) handleAdminCreateLocalUser(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email    string `json:"email"`
		Name     string `json:"name"`
		Password string `json:"password"`
		Admin    bool   `json:"admin"`
	}
	if apiErr := decodeAuthJSON(w, r, &in); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	if err := s.checkSeatAvailable(r.Context()); err != nil {
		WriteError(w, r, newError(http.StatusPaymentRequired, "license.seats_exhausted", "license_error", err.Error()))
		return
	}
	u, err := s.Store.CreateLocalUser(r.Context(), in.Email, in.Name, in.Password, in.Admin)
	if err != nil {
		WriteError(w, r, ErrInvalidRequest(err.Error()))
		return
	}
	// A password typed by an admin is temporary by definition.
	_ = s.Store.SetPassword(r.Context(), u.ID, in.Password, true)
	s.audit(r, "user_created", "user", u.ID, nil, map[string]any{"email": u.Email, "role": u.Role, "source": "local_admin"})
	WriteJSON(w, http.StatusCreated, u)
}

func (s *Server) handleAdminResetPassword(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var in struct {
		Password string `json:"password"`
	}
	if apiErr := decodeAuthJSON(w, r, &in); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	if _, err := s.Store.UserByID(r.Context(), id); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := s.Store.SetPassword(r.Context(), id, in.Password, true); err != nil {
		WriteError(w, r, ErrInvalidRequest(err.Error()))
		return
	}
	_ = s.Sessions.DeleteForUser(r.Context(), id)
	s.audit(r, "user_password_reset", "user", id, nil, nil)
	WriteJSON(w, http.StatusOK, map[string]any{"reset": true, "must_change": true})
}

func (s *Server) handleAdminResetTOTP(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := s.Store.UserByID(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, ErrNotFoundf("That person"))
		return
	} else if err != nil {
		WriteError(w, r, err)
		return
	}
	err := s.Store.DisableTOTP(r.Context(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, err)
		return
	}
	if err == nil { // there was one to remove
		s.audit(r, "user_totp_disabled", "user", id, nil, map[string]any{"by": "admin"})
	}
	WriteJSON(w, http.StatusOK, map[string]any{"enabled": false})
}
