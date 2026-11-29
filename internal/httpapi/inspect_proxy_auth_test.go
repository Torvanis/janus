package httpapi

import (
	"context"
	"testing"
	"time"
)

// The inspecting proxy must accept exactly the keys /v1 accepts: same
// lookup, same revocation and deactivation checks.
func TestAuthenticateProxyCredential(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	p, err := h.server.AuthenticateProxyCredential(ctx, h.token)
	if err != nil || p.UserID != h.user.ID || p.TokenID == "" || p.ServiceTokenID != "" {
		t.Fatalf("user key: %+v, %v", p, err)
	}
	if _, err := h.server.AuthenticateProxyCredential(ctx, "janus_not_a_real_key"); err == nil {
		t.Fatal("unknown key accepted")
	}
	if _, err := h.server.AuthenticateProxyCredential(ctx, ""); err == nil {
		t.Fatal("empty key accepted")
	}
	if err := h.store.RevokeToken(ctx, p.TokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.server.AuthenticateProxyCredential(ctx, h.token); err == nil {
		t.Fatal("revoked key accepted (cache must not keep it alive)")
	}

	svc, plaintext, err := h.store.CreateServiceToken(ctx, "proxy-svc", "", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	p, err = h.server.AuthenticateProxyCredential(ctx, plaintext)
	if err != nil || p.ServiceTokenID != svc.ID || p.UserID != "" {
		t.Fatalf("service key: %+v, %v", p, err)
	}
}
