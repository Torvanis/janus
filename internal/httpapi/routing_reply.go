package httpapi

import (
	"cmp"
	"context"

	"github.com/torvanis/janus/internal/routing"
	"github.com/torvanis/janus/internal/store"
)

// One route for one reply.
//
// A reply in Chat that uses tools is several requests: the question, then the
// question again with what each tool found. The router decides on the first.
// Deciding again on the others would judge the tool's output instead of the
// question (search results read as harder than what was asked) and could move
// the reply to another model in the middle.
//
// This is for Chat only, where Janus makes all the requests of a reply itself
// and knows they belong together. Another client's tool steps carry nothing
// that says so. Their text alone does not prove it: agents shorten and rewrite
// their history between steps, and run several at once that begin the same.
// "Keep the conversation on one route" covers them.

// replyRoute is where the requests of one reply go. They are made one after
// another.
type replyRoute struct {
	routerID string
	decision routing.Decision
	answer   routing.Answer
	// again is set once the first route could not be used any more and
	// another was chosen. That happens once in a reply.
	again bool
}

const ctxReplyRoute ctxKey = "reply_route"

// withReplyRoute makes the requests sent with the context share one route.
func withReplyRoute(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxReplyRoute, &replyRoute{})
}

func replyRouteFrom(ctx context.Context) *replyRoute {
	kept, _ := ctx.Value(ctxReplyRoute).(*replyRoute)
	return kept
}

// routeOfReply settles pr on the route the reply has, and reports false when a
// decision is due: on its first request, and once when its route can no longer
// serve.
func (s *Server) routeOfReply(ctx context.Context, pr *pendingRoute, rc func() routing.Context) bool {
	kept := replyRouteFrom(ctx)
	if kept == nil || kept.routerID != pr.router.ID {
		return false
	}
	pr.answer = kept.answer
	if pr.mode != store.RouterModeLive {
		pr.sameReply = true
		pr.settle(routing.Default(pr.cfg, 0, store.RouteReasonShadow, nil))
		return true
	}
	// What does not answer any more must not be chosen again, either.
	for i, c := range pr.cands {
		if c.Route.ID == kept.decision.RouteID && s.routeDown(ctx, c.Route.ModelID) {
			pr.cands[i].Servable = false
		}
	}
	d, ok := routing.ByRouteID(pr.cfg, pr.cands, kept.decision.RouteID, kept.answer.Difficulty, rc())
	if d.IsDefault() && !kept.again && s.routeDown(ctx, d.ModelID) {
		ok = false
	}
	switch {
	case ok:
		d.Reason = store.RouteReasonSameReply
	case kept.again:
		d = routing.Default(pr.cfg, kept.answer.Difficulty, store.RouteReasonUnavailable, nil)
	default:
		kept.again, pr.answer = true, routing.Answer{}
		return false
	}
	pr.sameReply = true
	pr.settle(d)
	return true
}

// routeDown reports whether nothing answers for a route's model at the moment.
func (s *Server) routeDown(ctx context.Context, modelID string) bool {
	res, err := s.resolveRouteTarget(ctx, modelID)
	return err == nil && res.Model != nil && s.modelsDown(ctx)[cmp.Or(managedID(res), res.Model.ID)]
}

// keepForReply remembers where a request went, for the reply's next ones.
func (pr *pendingRoute) keepForReply(ctx context.Context) {
	if kept := replyRouteFrom(ctx); kept != nil {
		kept.routerID, kept.decision, kept.answer = pr.router.ID, pr.decision, pr.answer
	}
}
