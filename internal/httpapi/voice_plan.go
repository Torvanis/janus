package httpapi

import (
	"context"
	"net/http"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
	"github.com/torvanis/janus/internal/voice"
)

// Voice calls on a person's own plan (my/<provider>/<model>). The rules are
// those of every personal plan request (subscriptions.go): the caller's own
// connection and nobody else's, zero cost for the organization, all of its
// checks and limits, and no way to a paid key when the plan refuses.

// planVoice returns the plan's provider as one that offers live voice, or why
// it does not.
func planVoice(name string) (subscription.Provider, *APIError) {
	id, native, ok := subscription.ParseModel(name)
	provider, known := subscription.Get(id)
	if !ok || !known {
		return nil, nil // resolvePersonalRoute says what is wrong
	}
	if _, ok := provider.(subscription.LiveVoice); !ok {
		return nil, ErrInvalidRequest("Your " + provider.DisplayName() + " plan does not offer live voice here. Call one of your organization's voice models instead.").WithParam("model")
	}
	if _, ok := voice.ForModel(native); !ok {
		return nil, ErrInvalidRequest(name + " is not a voice model.").WithParam("model")
	}
	return provider, nil
}

// planVoiceRoute is the caller's own plan for a voice call, or why there is
// none.
func (s *Server) planVoiceRoute(ctx context.Context, user *store.User, service *store.ServiceToken, name string) (*personalRoute, *APIError) {
	provider, apiErr := planVoice(name)
	if apiErr != nil {
		return nil, apiErr
	}
	if p, ok := provider.(chatgptVoice); ok {
		return s.chatgptVoiceRoute(ctx, user, service, name, p)
	}
	return s.resolvePersonalRoute(ctx, user, service, name)
}

// resolvePlan makes the caller's own plan serve the call.
func (c *voiceCall) resolvePlan(ctx context.Context) *APIError {
	who := c.who.Load()
	route, apiErr := c.s.planVoiceRoute(ctx, who.user, who.service, c.modelName)
	if apiErr != nil {
		return apiErr
	}
	c.personal, c.model, c.resolved.Model = route, route.model, route.model
	e := c.event
	e.SubscriptionID, e.ModelProvider, e.ModelHosting, e.ModelFamily = route.conn.ID, route.provider.ID(), "external", route.model.Name
	e.ModelID, e.UpstreamID, e.ModelName = route.model.ID, route.model.UpstreamID, route.model.PublicName()
	return c.speaks(route.model)
}

// planStillServes asks again what let the call begin on the plan: the
// administrator's switches, the connection and the person's choice of models.
func (c *voiceCall) planStillServes(ctx context.Context, who *voicePrincipal) *APIError {
	route, apiErr := c.s.planVoiceRoute(ctx, who.user, who.service, c.modelName)
	if apiErr != nil {
		return apiErr
	}
	if route.conn.ID != c.event.SubscriptionID {
		return ErrForbidden("Your " + route.provider.DisplayName() + " plan was connected again during this call. Start a new one.")
	}
	return nil
}

// dialPlan connects to the provider with the person's own sign-in. A sign-in
// that died early is renewed once.
func (c *voiceCall) dialPlan(ctx context.Context) *APIError {
	s, route := c.s, c.personal
	name := route.provider.DisplayName()
	for renewed := false; ; renewed = true {
		token, apiErr := s.subscriptionAccessToken(ctx, route)
		if apiErr != nil {
			return apiErr
		}
		link, status, refused, err := c.openPlan(ctx, token)
		s.notePersonalResponse(ctx, route, status)
		if err == nil {
			c.provider, c.providerKey = link, token
			return nil
		}
		s.Logger.WarnContext(ctx, "voice: plan connection failed", "provider", route.provider.ID(), "status", status, "request_id", c.event.RequestID)
		if status == http.StatusUnauthorized && !renewed {
			if fresh, err := s.Store.SubscriptionByID(ctx, route.conn.ID); err == nil {
				again := *route // what notes the refusal still reads the first
				again.conn = fresh
				route, c.personal = &again, &again
				continue
			}
		}
		if !clientGone(ctx, err) {
			s.Metrics.UpstreamErrors.WithLabelValues(name, voiceDialError(status)).Inc()
		}
		return refused
	}
}

// openPlan opens the call with a sign-in. status is the provider's (0 when it
// was not reached), and refused what to tell the person when it failed.
func (c *voiceCall) openPlan(ctx context.Context, token string) (link voice.Link, status int, refused *APIError, err error) {
	s, route := c.s, c.personal
	wait, cancel := context.WithTimeout(ctx, c.timing.dial)
	defer cancel()
	if p, ok := route.provider.(chatgptVoice); ok {
		return c.openChatGPT(wait, p, token)
	}
	conn, resp, err := voice.Dial(wait, s.ownPersonalClient(ctx, route.provider), adapter.JoinURL(route.baseURL(), c.codec.Path(route.model.Name)),
		http.Header{"User-Agent": {"janus-gateway"}, "Authorization": {"Bearer " + token}})
	if err != nil {
		if resp != nil {
			status = resp.StatusCode
		}
		return nil, status, errPlanDial(route.provider.DisplayName(), status), err
	}
	return conn, http.StatusSwitchingProtocols, nil, nil
}

func errPlanDial(name string, status int) *APIError {
	switch {
	case status == http.StatusTooManyRequests:
		return newError(http.StatusTooManyRequests, CodeUpstreamLimit, "rate_limit_error",
			"Your "+name+" plan is limiting requests, or its usage is used up. Try again later, or call one of your organization's voice models.")
	case status == http.StatusUnauthorized:
		return newError(http.StatusForbidden, CodeSubscriptionReauth, "permission_error",
			"Your "+name+" subscription needs to be reconnected. Open the Subscriptions page in Janus and connect it again.")
	case status != 0 && status < http.StatusInternalServerError:
		return newError(http.StatusForbidden, CodeUpstreamLimit, "permission_error",
			"Your "+name+" plan did not allow a voice call. It may not include live voice, or its usage is used up. Janus did not use another account instead.")
	}
	return ErrUpstreamUnavailable(name)
}
