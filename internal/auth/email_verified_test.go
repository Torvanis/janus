package auth

import "testing"

func TestEmailVerifiedClaim(t *testing.T) {
	p := &OIDCProvider{cfg: OIDCConfig{Claims: ClaimMapping{Email: "email"}}}
	for _, c := range []struct {
		claim             any
		verified, refuted bool
	}{{true, true, false}, {"true", false, false}, {false, false, true}, {"False", false, true}, {nil, false, false}, {1, false, false}} {
		claims := map[string]any{"sub": "s", "email": "a@example.com"}
		if c.claim != nil {
			claims["email_verified"] = c.claim
		}
		if id := p.mapClaims(claims); id.EmailVerified != c.verified || id.EmailRefuted != c.refuted {
			t.Errorf("email_verified %v: verified %v, refuted %v", c.claim, id.EmailVerified, id.EmailRefuted)
		}
	}
}
