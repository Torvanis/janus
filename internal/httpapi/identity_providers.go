package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

// Additional OIDC providers configured in Admin → Provisioning (Business:
// multi_oidc). The env-configured provider (JANUS_OIDC_*) keeps /auth/start
// and /auth/callback unchanged; these live under /auth/start/<slug> and
// /auth/callback/<slug>. Sign-in semantics are identical: completeSignIn.

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,39}$`)

type publicProvider struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// handleAuthProviders lists the sign-in buttons the login page should show.
// Public: it reveals provider names, which the IdP redirect would anyway.
func (s *Server) handleAuthProviders(w http.ResponseWriter, r *http.Request) {
	redirectTo := safeRedirect(r.URL.Query().Get("redirect_uri"))
	out := []publicProvider{}
	if s.OIDC != nil && !s.Config.DevAuth() {
		out = append(out, publicProvider{Slug: "", Name: "Corporate SSO", URL: "/auth/start?redirect_uri=" + url.QueryEscape(redirectTo)})
	}
	if s.Registry != nil && s.featureRuns("multi_oidc") {
		rows, err := s.Store.ListIdentityProviders(r.Context())
		if err == nil {
			for _, p := range rows {
				if p.Enabled {
					out = append(out, publicProvider{Slug: p.Slug, Name: p.Name, URL: "/auth/start/" + p.Slug + "?redirect_uri=" + url.QueryEscape(redirectTo)})
				}
			}
		}
	}
	if sc := s.Store.SecurityPolicy(r.Context()).SmartCard; sc.Enabled {
		out = append(out, publicProvider{Slug: "smart-card", Name: "Smart card (CAC/PIV)", URL: "/auth/pki?redirect_uri=" + url.QueryEscape(redirectTo)})
	}
	WriteJSON(w, http.StatusOK, map[string]any{"providers": out})
}

func (s *Server) handleProviderLogin(w http.ResponseWriter, r *http.Request) {
	redirectTo := safeRedirect(r.URL.Query().Get("redirect_uri"))
	p, _, err := s.providerFor(r, chi.URLParam(r, "slug"))
	if err != nil {
		s.renderLoginError(w, r, "That sign-in method is not available.")
		return
	}
	if !s.requireConsent(w, r) {
		return
	}
	target, err := p.AuthCodeURL(r.Context(), redirectTo)
	if err != nil {
		s.providerSignInError(w, r, chi.URLParam(r, "slug"), err)
		return
	}
	s.bindLoginToBrowser(w, target)
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleProviderCallback(w http.ResponseWriter, r *http.Request) {
	if e := r.URL.Query().Get("error"); e != "" {
		s.renderLoginError(w, r, "The identity provider reported: "+e)
		return
	}
	code, state := r.URL.Query().Get("code"), r.URL.Query().Get("state")
	if code == "" || state == "" {
		s.renderLoginError(w, r, "The sign-in response was incomplete. Start again from the sign-in page.")
		return
	}
	p, row, err := s.providerFor(r, chi.URLParam(r, "slug"))
	if err != nil {
		s.renderLoginError(w, r, "That sign-in method is not available.")
		return
	}
	if !s.loginStartedHere(w, r, state) {
		s.authAudit(r, "sign_in_failed", nil, "", store.AuditFailure, map[string]any{"reason": "not_started_in_this_browser", "method": "oidc", "provider": row.Slug})
		s.renderLoginError(w, r, loginNotStartedHere)
		return
	}
	identity, redirectTo, err := p.Exchange(r.Context(), code, state)
	if err != nil {
		s.providerSignInError(w, r, row.Slug, err)
		return
	}
	// Subjects are only unique within one issuer; namespace them so two
	// providers can never collide on "sub=1".
	identity.Subject = row.Slug + ":" + identity.Subject
	identity.Provider = row.Slug
	// Per-provider admin groups compose with JANUS_ADMIN_GROUPS (OR) and are
	// re-evaluated on every sign-in like the global ones.
	s.completeSignInWith(w, r, identity, redirectTo, row.AdminGroups)
}

func (s *Server) providerFor(r *http.Request, slug string) (*auth.OIDCProvider, *store.IdentityProvider, error) {
	if s.Registry == nil || !slugRe.MatchString(slug) {
		return nil, nil, store.ErrNotFound
	}
	if !s.featureRuns("multi_oidc") {
		return nil, nil, ErrFeatureNotLicensed("multi_oidc")
	}
	return s.Registry.Provider(r.Context(), slug)
}

// ---- admin ----

type identityProviderBody struct {
	Slug         string   `json:"slug"`
	Name         string   `json:"name"`
	IssuerURL    string   `json:"issuer_url"`
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"`
	Scopes       []string `json:"scopes"`
	EmailClaim   string   `json:"email_claim"`
	NameClaim    string   `json:"name_claim"`
	GroupsClaim  string   `json:"groups_claim"`
	AdminGroups  []string `json:"admin_groups"`
	Enabled      *bool    `json:"enabled"`
	SortOrder    int      `json:"sort_order"`
	// ConfirmSameDirectory: the administrator says that the new issuer is the
	// directory the slug's accounts came from (see sameDirectory).
	ConfirmSameDirectory bool `json:"confirm_same_directory"`
}

// storedProviderBody is what a PUT starts from: an optional field the caller
// leaves out keeps its stored value instead of falling back to the default. An
// explicit "" or [] still means the default. slug, name, issuer_url and
// client_id stay required, and a blank client_secret keeps the stored one.
func storedProviderBody(p *store.IdentityProvider) identityProviderBody {
	enabled := p.Enabled
	return identityProviderBody{
		Scopes: slices.Clone(p.Scopes), EmailClaim: p.EmailClaim, NameClaim: p.NameClaim, GroupsClaim: p.GroupsClaim,
		AdminGroups: slices.Clone(p.AdminGroups), Enabled: &enabled, SortOrder: p.SortOrder,
	}
}

func (b identityProviderBody) validate() (store.IdentityProviderInput, *APIError) {
	b.Slug = strings.ToLower(strings.TrimSpace(b.Slug))
	if !slugRe.MatchString(b.Slug) {
		return store.IdentityProviderInput{}, ErrInvalidRequest("slug must be 2–40 lowercase letters, digits or hyphens; it becomes part of the callback URL")
	}
	if strings.TrimSpace(b.Name) == "" {
		return store.IdentityProviderInput{}, ErrInvalidRequest("name is required")
	}
	u, err := url.Parse(strings.TrimSpace(b.IssuerURL))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return store.IdentityProviderInput{}, ErrInvalidRequest("issuer_url must be an https URL (the OIDC issuer, without /.well-known)")
	}
	if strings.TrimSpace(b.ClientID) == "" {
		return store.IdentityProviderInput{}, ErrInvalidRequest("client_id is required")
	}
	enabled := true
	if b.Enabled != nil {
		enabled = *b.Enabled
	}
	return store.IdentityProviderInput{
		Slug: b.Slug, Name: strings.TrimSpace(b.Name), IssuerURL: strings.TrimRight(u.String(), "/"), ClientID: strings.TrimSpace(b.ClientID),
		ClientSecret: b.ClientSecret, Scopes: b.Scopes, EmailClaim: b.EmailClaim, NameClaim: b.NameClaim, GroupsClaim: b.GroupsClaim,
		AdminGroups: b.AdminGroups, Enabled: enabled, SortOrder: b.SortOrder,
	}, nil
}

func (s *Server) withCallback(p *store.IdentityProvider) map[string]any {
	return map[string]any{
		"id": p.ID, "slug": p.Slug, "name": p.Name, "issuer_url": p.IssuerURL, "client_id": p.ClientID, "has_secret": p.HasSecret,
		"scopes": p.Scopes, "email_claim": p.EmailClaim, "name_claim": p.NameClaim, "groups_claim": p.GroupsClaim, "admin_groups": p.AdminGroups,
		"enabled": p.Enabled, "sort_order": p.SortOrder, "created_at": p.CreatedAt, "updated_at": p.UpdatedAt,
		"callback_url": s.Config.PublicURL + "/auth/callback/" + p.Slug,
	}
}

// providerAudit is a provider in the audit log: every setting an administrator
// can change, without the client secret.
func providerAudit(p *store.IdentityProvider) map[string]any {
	return map[string]any{
		"slug": p.Slug, "name": p.Name, "issuer_url": p.IssuerURL, "client_id": p.ClientID, "scopes": p.Scopes,
		"email_claim": p.EmailClaim, "name_claim": p.NameClaim, "groups_claim": p.GroupsClaim, "admin_groups": p.AdminGroups,
		"enabled": p.Enabled, "sort_order": p.SortOrder,
	}
}

func (s *Server) handleAdminListIdentityProviders(w http.ResponseWriter, r *http.Request) {
	rows, err := s.Store.ListIdentityProviders(r.Context())
	if err != nil {
		WriteError(w, r, ErrInternal())
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, p := range rows {
		used, err := s.providerSlugInUse(r.Context(), p.Slug)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		row := s.withCallback(p)
		row["slug_locked"] = used
		out = append(out, row)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"providers": out, "licensed": s.requireFeature("multi_oidc") == nil})
}

func (s *Server) handleAdminCreateIdentityProvider(w http.ResponseWriter, r *http.Request) {
	var body identityProviderBody
	if apiErr := decodeAuthJSON(w, r, &body); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	in, apiErr := body.validate()
	if apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	if reservedSlugs[in.Slug] {
		WriteError(w, r, errReservedSlug())
		return
	}
	if in.ClientSecret == "" {
		WriteError(w, r, ErrInvalidRequest("client_secret is required when creating a provider"))
		return
	}
	accounts, err := s.sameDirectory(r.Context(), "", in.Slug, body.ConfirmSameDirectory)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	p, err := s.Store.CreateIdentityProvider(r.Context(), s.Cipher, in)
	if errors.Is(err, store.ErrProviderSlugTaken) {
		WriteError(w, r, ErrConflict(err.Error()))
		return
	}
	if err != nil {
		WriteError(w, r, ErrInternal())
		return
	}
	after := providerAudit(p)
	auditSameDirectory(after, accounts)
	s.audit(r, "identity_provider.create", "identity_provider", p.ID, nil, after)
	WriteJSON(w, http.StatusCreated, s.withCallback(p))
}

// reservedSlugs name something else in an account's sign-in id or in the
// directory sync setting.
var reservedSlugs = map[string]bool{store.SCIMProviderMain: true, store.SCIMProviderLDAP: true, "local": true, "scim": true, "purged": true}

func errReservedSlug() *APIError {
	return ErrInvalidRequest("Janus uses this slug itself. Choose another one.").WithParam("slug")
}

// providerSlugInUse reports that accounts, or the directory sync setting, are
// tied to a provider's slug.
func (s *Server) providerSlugInUse(ctx context.Context, slug string) (bool, error) {
	chosen, err := s.Store.SCIMSignInProvider(ctx)
	if err != nil || chosen == slug {
		return err == nil, err
	}
	n, err := s.Store.AccountsFromProvider(ctx, slug)
	return n > 0, err
}

// sameDirectory guards the accounts tied to a slug when another issuer takes
// their place. A subject is unique within one issuer only: behind a different
// directory the same one can be somebody else, who would get the account. Only
// the administrator knows whether it is the same directory, so they have to
// say so. It returns how many accounts that was about. id is the provider being
// changed, "" for a new one.
func (s *Server) sameDirectory(ctx context.Context, id, slug string, confirmed bool) (int, error) {
	if p, err := s.Store.IdentityProviderBySlug(ctx, slug); err == nil && p.ID != id {
		return 0, nil // Another provider has the slug: the save is refused for that.
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return 0, err
	}
	n, err := s.Store.AccountsFromProvider(ctx, slug)
	if err != nil || n == 0 || confirmed {
		return n, err
	}
	accounts, belong := "1 account", "belongs"
	if n > 1 {
		accounts, belong = fmt.Sprintf("%d accounts", n), "belong"
	}
	return n, ErrConflict(accounts + " already " + belong + " to the slug " + slug + ". Confirm that the issuer is the same directory at a new address. " +
		"If it is a different directory, someone could be signed in to another person's account: add it as a new provider with a slug of its own instead.").
		WithParam("confirm_same_directory")
}

// auditSameDirectory adds a confirmation that was needed to an audit value.
func auditSameDirectory(value map[string]any, accounts int) {
	if accounts > 0 {
		value["confirmed_same_directory"], value["accounts_affected"] = true, accounts
	}
}

// sameIssuer reports whether two issuer URLs are one, however they are written.
func sameIssuer(a, b string) bool {
	x, errX := url.Parse(strings.TrimSpace(a))
	y, errY := url.Parse(strings.TrimSpace(b))
	return errX == nil && errY == nil && sameDestination(a, b) && strings.TrimRight(x.Path, "/") == strings.TrimRight(y.Path, "/") && x.RawQuery == y.RawQuery
}

func (s *Server) handleAdminUpdateIdentityProvider(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	before, err := s.Store.IdentityProviderByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, ErrNotFoundf("identity provider"))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	body := storedProviderBody(before)
	if apiErr := decodeAuthJSON(w, r, &body); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	in, apiErr := body.validate()
	if apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	if in.Enabled && !before.Enabled {
		if err := s.requireFeature("multi_oidc"); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	if in.ClientSecret == "" && !sameDestination(before.IssuerURL, in.IssuerURL) {
		WriteError(w, r, errSecretNeedsReentry("client secret", "client_secret"))
		return
	}
	if in.Slug != before.Slug {
		if reservedSlugs[in.Slug] {
			WriteError(w, r, errReservedSlug())
			return
		}
		used, err := s.providerSlugInUse(r.Context(), before.Slug)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		if used {
			WriteError(w, r, ErrConflict("The slug cannot be changed any more: people have signed in with this provider, or directory sync uses it, and their accounts are tied to it.").WithParam("slug"))
			return
		}
	}
	accounts := 0
	if in.Slug != before.Slug || !sameIssuer(before.IssuerURL, in.IssuerURL) {
		// A slug taken over from a deleted provider may still have accounts.
		if accounts, err = s.sameDirectory(r.Context(), id, in.Slug, body.ConfirmSameDirectory); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	p, err := s.Store.UpdateIdentityProvider(r.Context(), s.Cipher, id, in)
	if errors.Is(err, store.ErrProviderSlugTaken) {
		WriteError(w, r, ErrConflict(err.Error()))
		return
	}
	if err != nil {
		WriteError(w, r, ErrInternal())
		return
	}
	if s.Registry != nil {
		s.Registry.Forget(before.Slug)
	}
	s.reevaluateGroupAdmins(r.Context())
	after := providerAudit(p)
	after["client_secret_changed"] = in.ClientSecret != ""
	auditSameDirectory(after, accounts)
	s.audit(r, "identity_provider.update", "identity_provider", p.ID, providerAudit(before), after)
	WriteJSON(w, http.StatusOK, s.withCallback(p))
}

func (s *Server) handleAdminDeleteIdentityProvider(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	before, err := s.Store.IdentityProviderByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, ErrNotFoundf("identity provider"))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	chosen, err := s.Store.SCIMSignInProvider(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if chosen == before.Slug {
		// Synced people who have not signed in yet could not sign in at all.
		WriteError(w, r, ErrConflict("Directory sync uses this provider: the people it adds sign in with it. Choose another one first under Settings → Sign-in & provisioning → Synced people sign in with."))
		return
	}
	if err := s.Store.DeleteIdentityProvider(r.Context(), id); err != nil {
		WriteError(w, r, ErrInternal())
		return
	}
	if s.Registry != nil {
		s.Registry.Forget(before.Slug)
	}
	s.reevaluateGroupAdmins(r.Context())
	s.audit(r, "identity_provider.delete", "identity_provider", id, providerAudit(before), nil)
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminTestIdentityProvider runs discovery against a candidate issuer
// so the admin sees "reachable, issuer X, endpoints Y" before saving.
func (s *Server) handleAdminTestIdentityProvider(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IssuerURL string `json:"issuer_url"`
	}
	if apiErr := decodeAuthJSON(w, r, &body); apiErr != nil || strings.TrimSpace(body.IssuerURL) == "" {
		WriteError(w, r, ErrInvalidRequest("issuer_url is required"))
		return
	}
	if s.Registry == nil {
		WriteError(w, r, ErrInternal())
		return
	}
	meta, err := s.Registry.Probe(r.Context(), strings.TrimRight(strings.TrimSpace(body.IssuerURL), "/"))
	if err != nil {
		WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "issuer": meta.Issuer, "authorization_endpoint": meta.AuthURL, "token_endpoint": meta.TokenURL, "jwks_uri": meta.JWKSURL, "userinfo_endpoint": meta.UserInfoURL})
}
