package httpapi

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
	"github.com/torvanis/janus/internal/voice"
	"github.com/torvanis/janus/internal/voice/chatgpt"
)

// Voice calls on a person's own ChatGPT plan, over a connection OpenAI does
// not document (internal/voice/chatgpt). Beside the rules of every plan call
// (voice_plan.go) it is experimental: off until an administrator turns it on,
// and not for people covered by Child Safety.

// chatgptVoice is the provider of these calls. Its voice models are in no list
// OpenAI gives, so there is nothing for the person to select.
type chatgptVoice interface {
	subscription.Provider
	subscription.LiveVoice
	LiveVoiceURLs() (create, control string)
}

const (
	planVoiceOff   = "Voice calls on a ChatGPT plan are turned off for this organization. They are experimental; an administrator can turn them on under Settings, General, Voice calls."
	planVoiceChild = "Voice calls on a ChatGPT plan are experimental and not available on this account. Pick another voice model."
)

// planVoiceOn reports whether calls on ChatGPT plans are allowed.
func (s *Server) planVoiceOn(ctx context.Context) bool {
	return chatgpt.Supported && s.voiceSetting(ctx).ChatGPTPlan
}

// livePlanModels are the voice models a person can call on a connected ChatGPT
// plan.
func (s *Server) livePlanModels(ctx context.Context, user *store.User, p subscription.Provider) []string {
	live, ok := p.(chatgptVoice)
	if !ok || !s.planVoiceOn(ctx) {
		return nil
	}
	if eng, err := s.secgwEngine(ctx); err != nil || eng.FamilyCovers(user.ID) {
		return nil
	}
	return live.LiveVoiceModels()
}

// chatgptVoiceRoute is the caller's own ChatGPT plan for a voice call, or why
// there is none.
func (s *Server) chatgptVoiceRoute(ctx context.Context, user *store.User, service *store.ServiceToken, name string, p chatgptVoice) (*personalRoute, *APIError) {
	_, native, _ := subscription.ParseModel(name)
	switch {
	case !slices.Contains(p.LiveVoiceModels(), native):
		return nil, ErrInvalidRequest(name + " is not a voice model of your plan. " + subscription.ModelName(p.ID(), p.LiveVoiceModels()[0]) + " is.").WithParam("model")
	case !chatgpt.Supported:
		return nil, ErrForbidden("Voice calls on a ChatGPT plan are not part of the FIPS edition of Janus.")
	case !s.planVoiceOn(ctx):
		return nil, ErrForbidden(planVoiceOff)
	}
	route, apiErr := s.personalRouteTo(ctx, user, service, name, true)
	if apiErr != nil {
		return nil, apiErr
	}
	eng, err := s.secgwEngine(ctx)
	if err != nil {
		return nil, ErrSecurityBlocked("", true)
	}
	if eng.FamilyCovers(user.ID) {
		return nil, ErrForbidden(planVoiceChild)
	}
	return route, nil
}

// matchProtocol gives the call the protocol of the model it named: plans share
// their endpoint with the public API.
func (c *voiceCall) matchProtocol(name string) {
	if _, native, ok := subscription.ParseModel(name); ok && c.codec.Protocol() == voice.OpenAILive {
		if p, ok := voice.ForModel(native); ok && p == voice.ChatGPTLive {
			c.codec = voice.New(p)
		}
	}
}

// openChatGPT is openPlan for a ChatGPT plan.
func (c *voiceCall) openChatGPT(ctx context.Context, p chatgptVoice, token string) (link voice.Link, status int, refused *APIError, err error) {
	create, control := p.LiveVoiceURLs()
	header := http.Header{}
	for k, v := range adapter.CodexHeaders(token) {
		header.Set(k, v)
	}
	link, err = chatgpt.Dial(ctx, chatgpt.Config{Client: c.s.ownPersonalClient(ctx, p), Header: header, CreateURL: create, ControlURL: control, Start: c.opening})
	if err == nil {
		return link, http.StatusOK, nil, nil
	}
	var why *chatgpt.Error
	if !errors.As(err, &why) {
		why = &chatgpt.Error{}
	}
	c.s.Logger.WarnContext(ctx, "voice: the ChatGPT plan call could not be opened", "step", why.Step, "status", why.Status, "code", why.Code, "request_id", c.event.RequestID)
	return nil, why.Status, errChatGPTDial(why), err
}

// errChatGPTDial says why a plan did not take the call. No other account is ever
// tried instead: it would cost the organization money.
func errChatGPTDial(why *chatgpt.Error) *APIError {
	const instead = " Janus did not use another account instead."
	switch {
	case why.Status == http.StatusTooManyRequests:
		return newError(http.StatusTooManyRequests, CodeUpstreamLimit, "rate_limit_error",
			"Your ChatGPT plan is limiting requests, or its usage is used up. Try again later, or pick another voice model."+instead)
	case why.Status == http.StatusUnauthorized:
		return newError(http.StatusForbidden, CodeSubscriptionReauth, "permission_error",
			"Your ChatGPT plan needs to be reconnected. Open the Subscriptions page in Janus and connect it again.")
	case why.Status == http.StatusForbidden, why.Status == http.StatusPaymentRequired:
		return newError(http.StatusForbidden, CodeUpstreamLimit, "permission_error",
			"OpenAI did not allow a voice call on your ChatGPT plan. The plan may not include it."+instead)
	case why.Step == "media":
		return newError(http.StatusBadGateway, CodeUpstreamDown, "server_error",
			"OpenAI took the call, but Janus could not connect its sound. The network Janus runs in has to allow outgoing connections to OpenAI's media servers on TCP 443 or UDP 3478."+instead)
	case why.Status == 0 && why.Step == "create", why.Status >= http.StatusInternalServerError:
		return newError(http.StatusBadGateway, CodeUpstreamDown, "server_error",
			"OpenAI could not be reached for a voice call on your ChatGPT plan. Try again shortly, or pick another voice model."+instead)
	}
	return newError(http.StatusBadGateway, CodeUpstreamDown, "server_error",
		"OpenAI did not answer a voice call on your ChatGPT plan the way Janus knows. This experimental connection may have changed or ended. Pick another voice model."+instead)
}
