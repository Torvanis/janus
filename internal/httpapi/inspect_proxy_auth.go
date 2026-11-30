package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/torvanis/janus/internal/inspectproxy"
	"github.com/torvanis/janus/internal/store"
)

// AuthenticateProxyCredential validates a Janus API key presented to the
// inspecting forward proxy (Proxy-Authorization password). It is the same
// lookup the /v1 surface runs on a bearer token — digest, cache, immediate
// revocation and user deactivation checks — so a key that would be refused
// on /v1 is refused here too. Service tokens are accepted the same way.
func (s *Server) AuthenticateProxyCredential(ctx context.Context, presented string) (inspectproxy.Principal, error) {
	presented = strings.TrimSpace(presented)
	if strings.HasPrefix(presented, store.ServiceTokenPrefix) {
		svc, err := s.resolveServiceToken(ctx, presented)
		if err != nil {
			return inspectproxy.Principal{}, proxyAuthError(err)
		}
		return inspectproxy.Principal{ServiceTokenID: svc.ID}, nil
	}
	token, user, err := s.resolveToken(ctx, presented)
	if err != nil {
		return inspectproxy.Principal{}, proxyAuthError(err)
	}
	return inspectproxy.Principal{UserID: user.ID, TokenID: token.ID}, nil
}

// proxyAuthError marks a credential check that failed on the database (not
// on the key) with inspectproxy.ErrAuthUnavailable, so the forward proxy
// answers 503 rather than 407.
func proxyAuthError(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status() == http.StatusServiceUnavailable {
		return fmt.Errorf("%w: %w", inspectproxy.ErrAuthUnavailable, err)
	}
	return err
}
